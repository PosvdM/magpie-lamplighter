package notify

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// BarkBatch holds the account items that can share a Bark push with
// a total in the same pass. Until FlushBark the account remains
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

// A lower threshold or reminder may reach Fanout before the outage it
// describes. All selected items covered by the outage share one attempt,
// including its error. Each still keeps its own webhook and inbox result.
type barkDispatch struct {
	msg    Message
	causes map[string][]string
	send   func() error
}

func (d *barkDispatch) Send(context.Context, Message) error { return d.send() }

func (p *Pool) covers(msg Message) bool {
	item := msg.Items[0]
	if p == nil || p.State.Available != 0 || !p.due {
		return false
	}
	n := p.State.Pending
	if n == nil || n.Delivery.Pushed {
		return false
	}
	switch item.Type {
	case SeverityExhausted:
		return true
	case KindReminder:
		// An unrelated account's pending reminder is not about the outage.
		return len(msg.reminding) > 0 && !slices.ContainsFunc(msg.reminding, func(key string) bool {
			return !slices.Contains(n.Causes[key], item.Window) || !slices.Contains(p.State.Members[key].Blocked, item.Window)
		})
	case SeverityNotice, SeverityLow, SeverityCritical:
		for key, ids := range n.Causes {
			if slices.Contains(ids, item.Window) && slices.Contains(p.State.Members[key].Blocked, item.Window) {
				return true
			}
		}
	}
	return false
}

func (b *BarkBatch) prepare(ctx context.Context, c *Channel, msg Message) Message {
	p := msg.pool
	first := msg.Items[0]
	if _, ok := route(c.Filter, Item{Scope: config.ScopeTotal, Type: SeverityExhausted}); !ok || !p.covers(msg) {
		return b.format(ctx, msg, nil)
	}
	if p.outage == nil {
		primary := Message{Kind: KindQuota, Level: LevelTimeSensitive, Label: p.Label, pool: p,
			Items: []Item{{Scope: config.ScopeTotal, Type: SeverityExhausted, Provider: p.Provider, Group: p.Label, Window: AvailabilityWindow}}}
		primary = b.format(ctx, primary, nil)
		channel := *c
		p.outage = &barkDispatch{msg: primary, causes: p.State.Pending.Causes, send: sync.OnceValue(func() error { return sendHeld(ctx, channel, primary) })}
	}
	c.Sender = p.outage
	if first.Type == SeverityExhausted {
		msg.merged = p.outage.msg.merged
	}
	msg.Title, msg.Body, msg.Level = p.outage.msg.Title, p.outage.msg.Body, p.outage.msg.Level
	return msg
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
		}
		if v.AllDown || v.Back || first.Type == KindRecovery && len(msg.rising) > 0 {
			// Only the matching change is part of the pool message. Other
			// items in that batch keep their own delivery and retry progress.
			for _, h := range slices.Backward(b.held) {
				if h.matched >= 0 {
					continue
				}
				j := slices.IndexFunc(h.msg.Items, func(i Item) bool {
					if barkWindow(i.Window) == "" || i.Type != first.Type || i.elapsed {
						return false
					}
					if v.Back && first.Window != AvailabilityWindow && first.Window != i.Window {
						return false
					}
					if v.AllDown || v.Back {
						return slices.Contains(p.changed[h.msg.Group], i.Window)
					}
					return first.Window == i.Window && slices.Contains(msg.rising, h.msg.Group)
				})
				if j < 0 {
					continue
				}
				h.matched = j
				msg.merged = h
				i := h.msg.Items[j]
				if i.Scope == config.ScopeAccount {
					if first.Type == KindRecovery {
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
		valid := !slices.ContainsFunc(h.msg.Items, func(i Item) bool {
			w := g.Windows[i.Window]
			if w == nil || w.Rebase {
				return true
			}
			switch i.Type {
			case KindRecovery:
				return w.PendingRecovery == nil
			case KindReminder:
				return i.due == nil || !resetsWithin(w.Reset, i.due.reset, alertResetTolerance)
			default:
				return i.Type != w.Severity
			}
		})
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
		part.Items = nil
		var included []int
		for j, i := range h.msg.Items {
			if j == h.matched {
				continue
			}
			if pool != nil && i.Type == KindReminder && pool.outage != nil && slices.Contains(pool.outage.causes[h.msg.Group], i.Window) {
				h.pushed[j] = h.pushed[j] || pool.outage.send() == nil
				continue
			}
			included = append(included, j)
			part.Items = append(part.Items, i)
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
			if !h.pushed[j] && (!sent || !slices.Contains(included, j)) {
				continue
			}
			w := g.Windows[i.Window]
			if i.Type == KindReminder {
				if h.inboxFailed[j] {
					noteReminder(w, *i.due, store.Delivery{Pushed: true})
				} else {
					recordReminders(w, *i.due)
				}
			} else if i.Type == KindRecovery {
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
