package notify

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// BarkBatch holds account items and related recovery totals until all
// selected items are known. Saving state between readings must not
// count a held item as delivered.
type BarkBatch struct {
	Depletes func(context.Context, []string, string, time.Time) time.Time
	Now      func() time.Time
	Language func() string
	Location *time.Location
	Valid    func(string, Item) bool
	held     []*heldBark
	totals   []*heldBark
}

func (m Message) waitsForBarkBatch() bool {
	if m.Kind == KindRecovery {
		return m.Group != "" || m.pool != nil
	}
	return m.Group != "" && slices.ContainsFunc(m.Items, func(i Item) bool {
		return i.Type == SeverityExhausted || i.Type == KindReminder && i.RemainingPercent != nil && *i.RemainingPercent <= ExhaustedRemaining
	})
}

type heldBark struct {
	msg     Message
	channel Channel
	items   []*heldItem
}

type heldItem struct {
	Item
	inboxFailed, pushed, matched bool
	ref                          store.BarkRef
}

// Keep the latest item for each window. A second reading need not
// offer a window already pushed by webhook to Bark again, but must
// not displace its outstanding attempt.
func (b *BarkBatch) hold(h *heldBark) {
	if h.msg.pool != nil {
		b.totals = append(b.totals, h)
		return
	}
	for _, old := range b.held {
		if old.msg.Group != h.msg.Group || old.msg.Kind != h.msg.Kind {
			continue
		}
		for _, item := range h.items {
			j := slices.IndexFunc(old.items, func(o *heldItem) bool { return o.Window == item.Window })
			if j < 0 {
				old.items = append(old.items, item)
			} else {
				old.items[j] = item
			}
		}
		return
	}
	b.held = append(b.held, h)
}

func (b *BarkBatch) pending(msg Message, item Item, inboxFailed bool) bool {
	for _, h := range b.held {
		if h.msg.Group != msg.Group || h.msg.Kind != msg.Kind {
			continue
		}
		for _, i := range h.items {
			if i.Type == item.Type && i.Window == item.Window && i.pushed {
				i.inboxFailed = inboxFailed
				i.ResetAt, i.RemainingPercent, i.elapsed = item.ResetAt, item.RemainingPercent, item.elapsed
				return true
			}
		}
	}
	return false
}

func (a *Alerts) batch() *BarkBatch {
	if a != nil {
		if f, ok := a.Sender.(*Fanout); ok {
			return f.Batch
		}
	}
	return nil
}
func (a *Alerts) HasPendingBark() bool {
	b := a.batch()
	return b != nil && len(b.held) > 0
}

// TakePendingBark transfers items, never the old endpoint. Recheck the
// scopes after a reload: a per-account item cannot be relabeled a total.
func (a *Alerts) TakePendingBark(previous *Alerts) {
	if !previous.HasPendingBark() || a.batch() == nil {
		return
	}
	old := previous.batch()
	held := old.held
	old.held = nil
	for _, c := range a.Sender.(*Fanout).Channels {
		if c.Name != "Bark" {
			continue
		}
		for _, h := range held {
			h.channel = c
			a.batch().hold(h)
		}
	}
}

func sevenDayItem(id string, w *store.WindowState) bool {
	kind := providers.WindowKind(id)
	return kind == quota.KindSevenDay || kind == "" && SevenDayClass(quota.Window{ID: id}, w)
}

func (a *Alerts) recoveryCurrent(id string, w *store.WindowState) bool {
	mode := a.Cfg.RecoveryNotify.For(sevenDayItem(id, w))
	if w.PendingRecovery == nil || mode == config.RecoveryOff || mode == config.RecoveryAfterCritical && !a.criticalCycle(w.PendingRecovery) {
		return false
	}
	return a.batch().Now().Sub(time.Unix(w.PendingRecovery.At, 0)) <= pendingRecoveryAge
}

func (a *Alerts) currentItem(h *heldBark, i Item, g *store.GroupState) bool {
	b := a.batch()
	if _, ok := route(h.channel.Filter, i); !ok || g == nil || b.Valid != nil && !b.Valid(h.msg.Group, i) {
		return false
	}
	w := g.Windows[i.Window]
	if w == nil || w.Rebase || !sameAlertCycle(w.Reset, i.ResetAt) || i.RemainingPercent != nil && *i.RemainingPercent != w.Remaining {
		return false
	}
	seven := sevenDayItem(i.Window, w)
	switch i.Type {
	case KindRecovery:
		return a.recoveryCurrent(i.Window, w)
	case KindReminder:
		mode := a.Cfg.ResetReminder.For(seven)
		if i.due == nil || mode == config.ReminderOff || mode != config.ReminderAll && w.Remaining <= a.criticalRemaining() {
			return false
		}
		due := dueReminders(w, a.Cfg.ResetReminderHours.For(seven), i.ResetAt, parseReset(i.ResetAt).Sub(b.Now()))
		return slices.ContainsFunc(i.due.keys, func(key string) bool { return slices.Contains(due, key) })
	default:
		return i.Type == w.Severity && a.Severity(w.Remaining) == i.Type
	}
}

// PrepareBark runs before totals can claim a delayed item. A retry in
// between readings waits for its account instead of splitting the batch.
func (a *Alerts) PrepareBark(st *store.State, pools map[string]*Pool) {
	// Capture the previous carrier before processing totals. A missing
	// reading skips ProcessTotal entirely, including for inbox-only retries.
	for _, p := range pools {
		if n := p.State.Pending; n != nil && n.Carrier != "" {
			p.returnTotal = st.Totals[n.Carrier]
		}
	}
	b := a.batch()
	if b == nil {
		return
	}
	for _, h := range b.held {
		g := st.Groups[h.msg.Group]
		h.items = slices.DeleteFunc(h.items, func(i *heldItem) bool { return !a.currentItem(h, i.Item, g) })
		for _, i := range h.items {
			i.ref = store.BarkRef{Window: i.Window, Reset: i.ResetAt}
			if i.Type == KindRecovery {
				i.ref.At = g.Windows[i.Window].PendingRecovery.At
			}
		}
	}
	b.held = slices.DeleteFunc(b.held, func(h *heldBark) bool { return len(h.items) == 0 })
	for _, c := range a.Sender.(*Fanout).Channels {
		if c.Name == "Bark" {
			for _, p := range pools {
				a.restoreBatches(st, p, c.Filter)
			}
		}
	}
}

// A lower threshold or reminder may reach Fanout before the outage it
// describes. All selected items covered by the outage share one attempt,
// including its error. Each still keeps its own webhook and inbox result.
type barkDispatch struct {
	msg    Message
	causes map[string][]string
	send   func() error
	failed []store.BarkRef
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
		if item.Window == AvailabilityWindow || item.Window == p.State.Owner {
			return true
		}
		fallthrough
	case SeverityNotice, SeverityLow, SeverityCritical:
		for key, ids := range n.Causes {
			if slices.Contains(ids, item.Window) && slices.Contains(p.State.Members[key].Blocked, item.Window) {
				return true
			}
		}
	case KindReminder:
		// An unrelated account's pending reminder is not about the outage.
		return len(msg.reminding) > 0 && !slices.ContainsFunc(msg.reminding, func(key string) bool {
			return !slices.Contains(n.Causes[key], item.Window) || !slices.Contains(p.State.Members[key].Blocked, item.Window)
		})
	}
	return false
}

func (b *BarkBatch) prepare(ctx context.Context, c *Channel, msg Message) Message {
	p := msg.pool
	if p == nil {
		return b.format(ctx, msg, nil)
	}
	if _, ok := route(c.Filter, Item{Scope: config.ScopeTotal, Type: SeverityExhausted}); !ok || !p.covers(msg) {
		return b.format(ctx, msg, nil)
	}
	if p.outage == nil {
		primary := Message{Kind: KindQuota, Level: LevelTimeSensitive, Label: p.Label, pool: p, Items: []Item{{Scope: config.ScopeTotal, Type: SeverityExhausted, Provider: p.Provider, Group: p.Label, Window: AvailabilityWindow}}}
		primary = b.format(ctx, primary, nil)
		channel := *c
		p.outage = &barkDispatch{msg: primary, causes: p.State.Pending.Causes, send: sync.OnceValue(func() error { return sendHeld(ctx, channel, primary) })}
	} else {
		msg.folded = true
	}
	d := p.outage
	c.Sender = d

	msg.Title, msg.Body, msg.Level = d.msg.Title, d.msg.Body, d.msg.Level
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
		if v.AllDown {
			for _, h := range slices.Backward(b.held) {
				j := slices.IndexFunc(h.items, func(i *heldItem) bool {
					return i.canMerge() && i.Type == SeverityExhausted && slices.Contains(p.changed[h.msg.Group], i.Window)
				})
				if j < 0 {
					continue
				}
				i := h.items[j]
				i.matched = true
				msg.merged = &barkMatch{group: h.msg.Group, items: []*heldItem{i}}
				if i.Scope == config.ScopeAccount {
					v.Account, v.Window = h.msg.Label, i.Window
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

// FlushBark completes the delayed account and total deliveries. Only an
// actual Bark delivery or a successful push of the same item counts.
// A successful webhook for the total alone cannot cover the account.
func (a *Alerts) FlushBark(ctx context.Context, st *store.State, pools map[string]*Pool) bool {
	f, ok := a.Sender.(*Fanout)
	if !ok || f.Batch == nil {
		return false
	}
	b := f.Batch
	for _, p := range pools {
		if p.outage != nil {
			p.outage.finishOutage(p, b.Now().Add(totalRetryGap))
		}
	}
	if len(b.held)+len(b.totals) == 0 {
		return false
	}
	a.flushRecoveries(ctx, st, b)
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
		part := h.msg
		part.Items = nil
		part.Windows = nil
		part.Level = LevelActive
		var included []*heldItem
		for _, i := range h.items {
			if i.matched {
				continue
			}
			if pool != nil && i.Type == KindReminder && pool.outage != nil && slices.Contains(pool.outage.causes[h.msg.Group], i.Window) {
				i.pushed = i.pushed || pool.outage.send() == nil
				continue
			}
			included = append(included, i)
			part.Items = append(part.Items, i.Item)
			if i.Type == KindRecovery {
				part.Windows = append(part.Windows, i.Window)
			}
			if i.Type == SeverityExhausted || i.Type == SeverityCritical {
				part.Level = LevelTimeSensitive
			}
		}
		if len(part.Items) > 0 {
			msg := b.format(ctx, part, pool)
			if err := sendHeld(ctx, h.channel, msg); err != nil {
				if a.OnError != nil {
					a.OnError(msg, err)
				}
			} else {
				if a.OnSent != nil && slices.ContainsFunc(included, func(i *heldItem) bool { return !i.pushed }) {
					a.OnSent(msg)
				}
				for _, i := range included {
					i.pushed = true
				}
			}
		}
		for _, i := range h.items {
			if !i.pushed {
				continue
			}
			w := g.Windows[i.Window]
			if w == nil {
				continue
			}
			if i.Type == KindReminder {
				if i.inboxFailed {
					noteReminder(w, *i.due, store.Delivery{Pushed: true})
				} else {
					recordReminders(w, *i.due)
				}
			} else if i.Type == KindRecovery {
				if w.PendingRecovery == nil {
					continue
				}
				if i.inboxFailed {
					w.PendingRecovery.Delivery.Pushed = true
				} else {
					w.PendingRecovery = nil
				}
			} else if i.inboxFailed {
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
