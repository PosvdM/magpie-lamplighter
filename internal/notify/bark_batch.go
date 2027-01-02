package notify

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// BarkBatch lives on the loop. Only the Bark leg of account exhaustion
// and recovery waits for the totals. Until FlushBark the account remains
// undelivered, including when the loop saves state between readings.
type BarkBatch struct {
	Depletes func(context.Context, []string, string, time.Time) time.Time
	Now      func() time.Time
	Language func() string
	Location *time.Location
	held     []*heldBark
}

type heldBark struct {
	msg                 Message
	channel             Channel
	inboxFailed, pushed []bool
	matched             int // index sent with the pool, -1 if none
}

func (b *BarkBatch) hold(h *heldBark) {
	for i, old := range b.held {
		if old.msg.Group == h.msg.Group && old.msg.Kind == h.msg.Kind {
			b.held[i] = h
			return
		}
	}
	b.held = append(b.held, h)
}

func (b *BarkBatch) format(ctx context.Context, msg Message, accountPool *Pool) Message {
	first := msg.Items[0]
	s := BarkSummary{Now: b.Now(), Location: b.Location, English: NormalizeLang(b.Language()) == LangEN, Label: msg.Label, Items: msg.Items}
	if first.Scope == config.ScopeTotal {
		s.Label = first.Group
		if msg.nextReset.After(s.Now) {
			s.Items[0].ResetAt = formatReset(msg.nextReset)
		}
	}
	if b.Depletes != nil && len(msg.Items) == 1 && msg.Kind == KindQuota && first.Type != SeverityExhausted {
		keys := msg.memberKeys
		if msg.Group != "" {
			keys = []string{msg.Group}
		}
		s.Depletes = b.Depletes(ctx, keys, first.Window, s.Now)
	}
	if accountPool != nil {
		v := accountPool.summary
		s.Availability = &v
	}
	if p := msg.pool; p != nil {
		v := p.summary
		v.AllDown = first.Type == SeverityExhausted && v.Available == 0 && p.State.Pending != nil
		v.Back = first.Type == KindRecovery && v.Available > 0 && (msg.back || first.Window == AvailabilityWindow)
		s.Availability = &v
		if v.AllDown || v.Back {
			s.Label = p.Label
			// Only the matching change is part of the pool message. Other
			// items in that batch keep their own delivery and retry progress.
			for _, h := range slices.Backward(b.held) {
				if h.matched >= 0 {
					continue
				}
				j := slices.IndexFunc(h.msg.Items, func(i Item) bool {
					return barkWindow(i.Window) != "" && i.Type == first.Type && slices.Contains(p.changed[h.msg.Group], i.Window)
				})
				if j < 0 {
					continue
				}
				h.matched = j
				msg.merged = h
				i := h.msg.Items[j]
				if i.Scope == config.ScopeAccount {
					if v.Back {
						s.Label, s.Items = h.msg.Label, h.msg.Items[j:j+1]
						v.Back = false
					} else {
						v.Account, v.Window = h.msg.Label, i.Window
					}
				}
				break
			}
		}
	}
	if title, body := CompactBark(s); title != "" {
		msg.Title, msg.Body = title, body
	}
	return msg
}

func sendHeld(ctx context.Context, c Channel, m Message) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("Bark：内部错误：%v", r)
		}
	}()
	return c.Sender.Send(ctx, m)
}

// FlushBark completes the delayed part of ProcessGroup. Only an actual
// Bark delivery or a successful push of this same account item counts.
// A successful webhook for the total alone cannot cover the account.
func (a *Alerts) FlushBark(ctx context.Context, st *store.State, pools map[string]*Pool) bool {
	f, ok := a.Sender.(*Fanout)
	if !ok || f.Batch == nil || len(f.Batch.held) == 0 {
		return false
	}
	b := f.Batch
	held := b.held
	b.held = nil
	for _, h := range held {
		g := st.Groups[h.msg.Group]
		if g == nil {
			continue
		}
		var pool *Pool
		for _, p := range pools {
			if _, ok := p.State.Members[h.msg.Group]; ok {
				pool = p
				break
			}
		}
		valid := true
		for _, i := range h.msg.Items {
			w := g.Windows[i.Window]
			if w == nil || w.Rebase || i.Type == KindRecovery && w.PendingRecovery == nil || i.Type != KindRecovery && i.Type != w.Severity {
				valid = false
			}
		}
		if !valid {
			continue
		}
		if h.matched < 0 && pool != nil && len(h.msg.Items) == 1 {
			if pair := pool.State.Pair; pair != nil && pair.Group == h.msg.Group && pair.Window == h.msg.Items[0].Window && (h.channel.Filter == nil || slices.Contains(h.channel.Filter.Scopes, config.ScopeTotal)) {
				if wait := time.Unix(pair.RetryAt, 0).Sub(b.Now()); wait > 0 && wait <= totalRetryGap {
					continue
				}
				pool.State.Pair = nil
			}
		}
		part := h.msg
		if h.matched >= 0 {
			part.Items = slices.Delete(slices.Clone(part.Items), h.matched, h.matched+1)
		}
		sent := false
		if len(part.Items) > 0 {
			msg := b.format(ctx, part, pool)
			if err := sendHeld(ctx, h.channel, msg); err != nil {
				if a.OnError != nil {
					a.OnError(msg, err)
				}
			} else {
				sent = true
				if !slices.Contains(h.pushed, true) && a.OnSent != nil {
					a.OnSent(msg)
				}
			}
		}
		for j, i := range h.msg.Items {
			if !h.pushed[j] && (!sent || j == h.matched) {
				continue
			}
			w := g.Windows[i.Window]
			if i.Type == KindRecovery {
				if h.inboxFailed[j] {
					w.PendingRecovery.Delivery.Pushed = true
				} else {
					w.PendingRecovery = nil
				}
			} else if h.inboxFailed[j] {
				d := w.Undelivered[i.Type]
				d.Pushed = true
				setUndelivered(w, i.Type, d)
			} else {
				w.NotifiedSeverity = i.Type
				w.Undelivered = nil
			}
		}
	}
	return true
}
