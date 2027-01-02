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

// BarkBatch holds the account items that can share a Bark push with
// a total in the same pass. Until FlushBark the account remains
// undelivered, including when the loop saves state between readings.
type BarkBatch struct {
	Depletes func(context.Context, []string, string, time.Time) time.Time
	Now      func() time.Time
	Language func() string
	Location *time.Location
	Valid    func(string, Item) bool
	held     []*heldBark
}

type heldBark struct {
	msg      Message
	channel  Channel
	items    []*heldItem
	recovery *barkDispatch
}

type heldItem struct {
	Item
	inboxFailed, pushed, matched bool
}

// Keep the latest item for each window. A second reading need not
// offer a window already pushed by webhook to Bark again, but must
// not displace its outstanding attempt.
func (b *BarkBatch) hold(h *heldBark) {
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

func (a *Alerts) currentItem(h *heldBark, i Item, g *store.GroupState) bool {
	b := a.batch()
	if _, ok := route(h.channel.Filter, i); !ok || g == nil || b.Valid != nil && !b.Valid(h.msg.Group, i) {
		return false
	}
	w := g.Windows[i.Window]
	if w == nil || w.Rebase || w.Reset != i.ResetAt || i.RemainingPercent != nil && *i.RemainingPercent != w.Remaining {
		return false
	}
	kind := providers.WindowKind(i.Window)
	seven := kind == quota.KindSevenDay || kind == "" && SevenDayClass(quota.Window{ID: i.Window}, w)
	switch i.Type {
	case KindRecovery:
		mode := a.Cfg.RecoveryNotify.For(seven)
		if w.PendingRecovery == nil || mode == config.RecoveryOff || mode == config.RecoveryAfterCritical && !a.criticalCycle(w.PendingRecovery) {
			return false
		}
		return b.Now().Sub(time.Unix(w.PendingRecovery.At, 0)) <= pendingRecoveryAge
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
// between readings waits for its account instead of splitting the pair.
func (a *Alerts) PrepareBark(st *store.State, pools map[string]*Pool) {
	b := a.batch()
	if b == nil {
		return
	}
	for _, h := range b.held {
		g := st.Groups[h.msg.Group]
		h.items = slices.DeleteFunc(h.items, func(i *heldItem) bool { return !a.currentItem(h, i.Item, g) })
	}
	b.held = slices.DeleteFunc(b.held, func(h *heldBark) bool { return len(h.items) == 0 })
	for _, p := range pools {
		pair := p.State.Pair
		if pair == nil {
			continue
		}
		g := st.Groups[pair.Group]
		if g == nil {
			continue
		}
		w := g.Windows[pair.Window]
		if w == nil || w.Rebase {
			continue
		}
		kind := KindRecovery
		if w.PendingRecovery == nil {
			if w.Severity != SeverityExhausted || w.NotifiedSeverity == SeverityExhausted {
				continue
			}
			kind = SeverityExhausted
		}
		for _, c := range a.Sender.(*Fanout).Channels {
			if c.Name != "Bark" {
				continue
			}
			if _, ok := route(c.Filter, Item{Type: kind, Scope: config.ScopeAccount}); !ok {
				continue
			}
			p.waitForAccount = !slices.ContainsFunc(b.held, func(h *heldBark) bool {
				return h.msg.Group == pair.Group && slices.ContainsFunc(h.items, func(i *heldItem) bool { return i.Window == pair.Window && i.Type == kind })
			})
		}
	}
}

type barkMatch struct {
	group string
	items []*heldItem
}

func (m *barkMatch) record(p *Pool, total string, sent, pushed bool, retry time.Time) {
	var windows []string
	for _, i := range m.items {
		i.pushed = i.pushed || sent
		if !i.pushed {
			windows = append(windows, i.Window)
		}
	}
	p.State.Pair = nil
	if !pushed && len(windows) > 0 {
		p.State.Pair = &store.BarkMatch{Group: m.group, Window: windows[0], Windows: windows[1:], Total: total, RetryAt: retry.Unix()}
	}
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

// Windows restored together on one account already form one account
// alert. Their weighted totals can share it even when another account
// kept the pool usable throughout the pass.
func (b *BarkBatch) recoveryFor(msg Message) *heldBark {
	if msg.Kind != KindRecovery {
		return nil
	}
	for _, h := range slices.Backward(b.held) {
		if h.msg.Kind == KindRecovery && slices.Contains(msg.rising, h.msg.Group) && slices.ContainsFunc(h.items, func(i *heldItem) bool { return !i.elapsed && i.Window == msg.Items[0].Window }) {
			return h
		}
	}
	return nil
}

func (b *BarkBatch) prepare(ctx context.Context, c *Channel, msg Message) Message {
	p := msg.pool
	first := msg.Items[0]
	if p == nil {
		return b.format(ctx, msg, nil)
	}
	var shared **barkDispatch
	var causes map[string][]string
	switch {
	case first.Type == KindRecovery && (msg.back || first.Window == AvailabilityWindow):
		shared = &p.restored
		causes = p.changed
	case p.covers(msg):
		if _, ok := route(c.Filter, Item{Scope: config.ScopeTotal, Type: SeverityExhausted}); !ok {
			return b.format(ctx, msg, nil)
		}
		shared = &p.outage
		causes = p.State.Pending.Causes
	default:
		h := b.recoveryFor(msg)
		if h == nil {
			return b.format(ctx, msg, nil)
		}
		shared = &h.recovery
	}
	if *shared == nil {
		primary := msg
		if first.Type != KindRecovery {
			primary = Message{Kind: KindQuota, Level: LevelTimeSensitive, Label: p.Label, pool: p, Items: []Item{{Scope: config.ScopeTotal, Type: SeverityExhausted, Provider: p.Provider, Group: p.Label, Window: AvailabilityWindow}}}
		}
		primary = b.format(ctx, primary, nil)
		channel := *c
		*shared = &barkDispatch{msg: primary, causes: causes, send: sync.OnceValue(func() error { return sendHeld(ctx, channel, primary) })}
	} else {
		msg.folded = true
	}
	d := *shared
	c.Sender = d
	if first.Type == SeverityExhausted || first.Type == KindRecovery && !msg.folded {
		msg.merged = d.msg.merged
	}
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
		if v.AllDown || v.Back || first.Type == KindRecovery && len(msg.rising) > 0 {
			// Only the matching change is part of the pool message. Other
			// items in that batch keep their own delivery and retry progress.
			account := b.recoveryFor(msg)
			for _, h := range slices.Backward(b.held) {
				var selected []Item
				match := &barkMatch{group: h.msg.Group}
				for _, i := range h.items {
					if i.matched || barkWindow(i.Window) == "" || i.Type != first.Type || i.elapsed {
						continue
					}
					related := h == account
					if v.AllDown || v.Back {
						related = slices.Contains(p.changed[h.msg.Group], i.Window)
					}
					if !related {
						continue
					}
					match.items = append(match.items, i)
					selected = append(selected, i.Item)
					i.matched = true
					if v.AllDown {
						break
					}
				}
				if len(selected) == 0 {
					continue
				}
				msg.merged = match
				if selected[0].Scope == config.ScopeAccount {
					if first.Type == KindRecovery {
						s.Label, s.Items = h.msg.Label, selected
						v.Back = false
					} else {
						v.Account, v.Window = h.msg.Label, selected[0].Window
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
		if pool != nil && pool.State.Pair != nil && pool.State.Pair.Group == h.msg.Group {
			pair := pool.State.Pair
			if wait := time.Unix(pair.RetryAt, 0).Sub(b.Now()); wait > 0 && wait <= totalRetryGap && (h.channel.Filter == nil || slices.Contains(h.channel.Filter.Scopes, config.ScopeTotal)) {
				for _, i := range h.items {
					if pair.Window == i.Window || slices.Contains(pair.Windows, i.Window) {
						i.matched = true
					}
				}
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
