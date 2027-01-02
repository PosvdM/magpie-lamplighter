package notify

import (
	"context"
	"slices"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The input to a pass is immutable. In particular, completing the first
// total must not erase the account association of later windows.
type barkRetry struct {
	group   string
	waiting bool
	totals  []store.BarkRef
}

func (p *Pool) waits(ref store.BarkRef) bool {
	return p != nil && p.retries[ref] != nil && p.retries[ref].waiting
}

// A handoff changes the window, not the event. Retain both the current
// retry group and any batch saved while waiting for a fresh account read.
func (p *Pool) moveRetry(key string, at int64) {
	next := store.BarkRef{Window: AvailabilityWindow, At: at}
	for ref, retry := range p.retries {
		if ref.Key == key && ref.At == at {
			delete(p.retries, ref)
			p.retries[next] = retry
		}
	}
	for _, batch := range p.State.Batches {
		for j, t := range batch.Totals {
			if t.Key == key && t.At == at {
				batch.Totals[j] = next
			}
		}
	}
}

func pendingTotal(st *store.State, p *Pool, kind string, ref store.BarkRef) bool {
	if ref.Key == "" {
		n := p.State.Pending
		recovery := p.State.Available > 0
		return n != nil && n.At == ref.At && !n.Delivery.Pushed && recovery == (kind == KindRecovery)
	}
	t := st.Totals[ref.Key]
	if kind == SeverityExhausted {
		return t != nil && t.Severity == SeverityExhausted && t.NotifiedSeverity != SeverityExhausted && (t.Undelivered.Pushed == nil || !t.Undelivered.Pushed.Exhausted)
	}
	return t != nil && t.PendingRecovery != nil && t.PendingRecovery.At == ref.At && !t.PendingRecovery.Delivery.Pushed
}

func (b *BarkBatch) findHeld(group, kind, window string) *heldItem {
	for _, h := range b.held {
		if h.msg.Group != group {
			continue
		}
		for _, i := range h.items {
			if i.Type == kind && i.Window == window {
				return i
			}
		}
	}
	return nil
}

// Match the tolerance used by cycleEnded, including providers that
// round resets to minutes. Two absent reset times were equal already.
func sameAlertCycle(left, right string) bool {
	return left == right || resetsWithin(left, right, alertResetTolerance)
}

// A webhook that already delivered this item leaves nothing for Bark
// on a later pass. On the pass of its success the held attempt is still
// owed, so the two channels get their ordinary first try.
func (a *Alerts) pendingAccount(g *store.GroupState, group, kind string, ref store.BarkRef) (*heldItem, bool) {
	w := g.Windows[ref.Window]
	if w == nil || w.Rebase || !sameAlertCycle(w.Reset, ref.Reset) {
		return nil, false
	}
	b := a.batch()
	i := b.findHeld(group, kind, ref.Window)
	if i == nil && b.Valid != nil && !b.Valid(group, Item{Window: ref.Window}) {
		return nil, false
	}
	if kind == KindRecovery {
		n := w.PendingRecovery
		return i, n != nil && n.At == ref.At && (!n.Delivery.Pushed || i != nil) && a.recoveryCurrent(ref.Window, w)
	}
	return i, w.Severity == SeverityExhausted && w.NotifiedSeverity != SeverityExhausted && (!thresholdDelivery(w, SeverityExhausted).Pushed || i != nil)
}

// Keep only the original events that still need a push and are still
// selected. The account might not be read on this pass. Its totals wait
// with it, but a different account's batch remains independent.
func (a *Alerts) restoreBatches(st *store.State, p *Pool, filter *config.NotificationChannel) {
	b := a.batch()
	now := b.Now()
	for _, saved := range p.previous {
		if now.Sub(time.Unix(saved.RetryAt, 0)) > pendingRecoveryAge {
			continue
		}
		_, totals := route(filter, Item{Scope: config.ScopeTotal, Type: saved.Kind})
		live := store.BarkBatch{Group: saved.Group, Kind: saved.Kind, RetryAt: saved.RetryAt}
		for _, t := range saved.Totals {
			if pendingTotal(st, p, saved.Kind, t) {
				live.Totals = append(live.Totals, t)
			}
		}
		wait := time.Unix(saved.RetryAt, 0).Sub(now)
		retry := &barkRetry{waiting: wait > 0 && wait <= totalRetryGap, totals: live.Totals}
		var active []*heldItem
		g := st.Groups[saved.Group]
		if _, ok := route(filter, Item{Scope: config.ScopeAccount, Type: saved.Kind}); ok && g != nil {
			for _, ref := range saved.Account {
				i, pending := a.pendingAccount(g, saved.Group, saved.Kind, ref)
				if !pending {
					continue
				}
				live.Account = append(live.Account, ref)
				if i == nil {
					retry.waiting = true
				} else {
					active = append(active, i)
				}
			}
		}
		if len(live.Account) > 0 {
			retry.group = live.Group
		} else {
			live.Group = ""
		}
		// Even when no total is left, scope changes must not cause an
		// early account push. Release it on the original due date.
		if !totals || len(live.Totals) == 0 {
			if wait > 0 && wait <= totalRetryGap && len(live.Account) > 0 {
				for _, i := range active {
					i.matched = true
				}
				p.State.Batches = append(p.State.Batches, live)
			}
			continue
		}
		if len(live.Totals)+len(live.Account) < 2 {
			continue
		}
		if p.retries == nil {
			p.retries = make(map[store.BarkRef]*barkRetry)
		}
		for _, t := range live.Totals {
			p.retries[t] = retry
		}
		if retry.waiting {
			for _, i := range active {
				i.matched = true
			}
			if saved.Kind == SeverityExhausted {
				for _, ref := range live.Account {
					if i := b.findHeld(live.Group, KindReminder, ref.Window); i != nil {
						i.matched = true
					}
				}
				// A prior partial-window batch cannot hold a new pool event.
				if slices.ContainsFunc(live.Totals, func(ref store.BarkRef) bool { return ref.Key == "" }) {
					p.waitForAccount = true
				}
			}
			p.State.Batches = append(p.State.Batches, live)
		}
	}
}

type barkMatch struct {
	group string
	items []*heldItem
}

// Account progress is independent of whether a webhook accepted one of
// the totals. Persist identities only, never percentages or a sender.
func (m *barkMatch) complete(saved *store.BarkBatch, sent bool) {
	if m == nil {
		return
	}
	for _, i := range m.items {
		i.pushed = i.pushed || sent
		if i.pushed {
			continue
		}
		saved.Group = m.group
		saved.Account = append(saved.Account, i.ref)
	}
}

func (p *Pool) keepBatch(saved store.BarkBatch) {
	if len(saved.Totals) > 0 && len(saved.Account)+len(saved.Totals) > 1 {
		p.State.Batches = append(p.State.Batches, saved)
	}
}

func (d *barkDispatch) finishOutage(p *Pool, retry time.Time) {
	saved := store.BarkBatch{Kind: SeverityExhausted, Totals: d.failed, RetryAt: retry.Unix()}
	d.msg.merged.complete(&saved, d.send() == nil)
	p.keepBatch(saved)
}

// All selected recoveries are known now. The grouping key is the pool
// transition, the matching account, or the surviving total-only batch.
// Unrelated totals remain separate even if their timestamps coincide.
type recoveryKey struct {
	pool    *Pool
	account *heldBark
	retry   *barkRetry
	single  *heldBark
}

func (b *BarkBatch) recoveryKey(h *heldBark) recoveryKey {
	m := h.msg
	p := m.pool
	retry := p.retries[m.ref]
	if retry != nil {
		for _, a := range b.held {
			if a.msg.Group == retry.group && a.msg.Kind == KindRecovery {
				return recoveryKey{pool: p, account: a}
			}
		}
		return recoveryKey{pool: p, retry: retry}
	}
	// A transition and a weighted rise on the same account use the same
	// key, even if only one of its restored windows had actually run out.
	// Select the account by its stable key, independent of reading order.
	transition := m.back || m.Items[0].Window == AvailabilityWindow
	var account *heldBark
	for _, a := range b.held {
		if a.msg.Kind != KindRecovery || account != nil && a.msg.Group >= account.msg.Group {
			continue
		}
		if slices.ContainsFunc(a.items, func(i *heldItem) bool {
			if !i.canMerge() {
				return false
			}
			if transition {
				return slices.Contains(p.changed[a.msg.Group], i.Window)
			}
			return i.Window == m.Items[0].Window && slices.Contains(m.rising, a.msg.Group)
		}) {
			account = a
		}
	}
	if transition || account != nil {
		return recoveryKey{pool: p, account: account}
	}
	return recoveryKey{pool: p, single: h}
}

func (i *heldItem) canMerge() bool { return !i.matched && !i.elapsed && barkWindow(i.Window) != "" }

func (b *BarkBatch) recoveryMessage(ctx context.Context, key recoveryKey, totals []*heldBark) Message {
	if h := key.account; h != nil {
		m := h.msg
		m.Items = nil
		m.Windows = nil
		m.merged = &barkMatch{group: h.msg.Group}
		for _, i := range h.items {
			if !i.canMerge() {
				continue
			}
			i.matched = true
			m.Items = append(m.Items, i.Item)
			m.Windows = append(m.Windows, i.Window)
			m.merged.items = append(m.merged.items, i)
		}
		if len(m.Items) > 0 {
			return b.format(ctx, m, key.pool)
		}
	}
	primary := totals[0].msg
	primary.Items = nil
	for _, t := range totals {
		primary.Items = append(primary.Items, t.msg.Items...)
		primary.back = primary.back || t.msg.back || t.msg.Items[0].Window == AvailabilityWindow
	}
	return b.format(ctx, primary, nil)
}

func (a *Alerts) flushRecoveries(ctx context.Context, st *store.State, b *BarkBatch) {
	batches := map[recoveryKey][]*heldBark{}
	var keys []recoveryKey
	for _, h := range b.totals {
		key := b.recoveryKey(h)
		if batches[key] == nil {
			keys = append(keys, key)
		}
		batches[key] = append(batches[key], h)
	}
	b.totals = nil
	for _, key := range keys {
		group := batches[key]
		msg := b.recoveryMessage(ctx, key, group)
		err := sendHeld(ctx, group[0].channel, msg)
		saved := store.BarkBatch{Kind: KindRecovery, RetryAt: b.Now().Add(totalRetryGap).Unix()}
		// A webhook may have accepted all totals but not the account.
		log := msg.merged != nil && slices.ContainsFunc(msg.merged.items, func(i *heldItem) bool { return !i.pushed })
		msg.merged.complete(&saved, err == nil)
		for _, h := range group {
			i := h.items[0]
			log = log || !i.pushed
			i.pushed = i.pushed || err == nil
			if !i.pushed {
				saved.Totals = append(saved.Totals, h.msg.ref)
			}
			h.finishRecovery(st, saved.RetryAt)
		}
		for _, h := range group {
			h.finishSharedReturn(st, &saved, err == nil)
		}
		key.pool.keepBatch(saved)
		if err != nil && a.OnError != nil {
			a.OnError(msg, err)
		} else if err == nil && log && a.OnSent != nil {
			a.OnSent(msg)
		}
	}
}

// A peer may be unread when the pool retries a return. Its weighted
// windows then have no message this pass. The actual Bark result still
// covers their share of the same return, never their inbox deliveries.
func (h *heldBark) finishSharedReturn(st *store.State, saved *store.BarkBatch, sent bool) {
	m := h.msg
	if !m.back && m.ref.Window != AvailabilityWindow {
		return
	}
	retry := m.pool.retries[m.ref]
	if retry == nil {
		return
	}
	for _, ref := range retry.totals {
		if ref.Key == "" || ref.At != m.ref.At || slices.Contains(saved.Totals, ref) {
			continue
		}
		t := st.Totals[ref.Key]
		if t == nil || t.PendingRecovery == nil {
			continue
		}
		r := t.PendingRecovery
		if !r.Back || r.At != ref.At || r.Delivery.Pushed {
			continue
		}
		if !sent {
			t.RetryAt = saved.RetryAt
			saved.Totals = append(saved.Totals, ref)
			continue
		}
		r.Delivery.Pushed = true
		if r.Delivery.Queued {
			t.PendingRecovery = nil
		}
	}
}

func (h *heldBark) finishRecovery(st *store.State, retry int64) {
	i := h.items[0]
	ref := h.msg.ref
	if ref.Key == "" {
		p := &h.msg.pool.State
		if n := p.Pending; n != nil && n.At == ref.At {
			if i.pushed && !i.inboxFailed {
				p.Pending = nil
			} else {
				n.Delivery.Pushed = i.pushed
				n.RetryAt = retry
			}
		}
		return
	}
	t := st.Totals[ref.Key]
	if t == nil || t.PendingRecovery == nil || t.PendingRecovery.At != ref.At {
		return
	}
	delivery := t.PendingRecovery.Delivery
	delivery.Pushed = i.pushed
	h.msg.pool.carryReturn(ref.Key, delivery, i.pushed && !i.inboxFailed, retry)
	if i.pushed && !i.inboxFailed {
		t.PendingRecovery = nil
	} else {
		t.PendingRecovery.Delivery.Pushed = i.pushed
		t.RetryAt = retry
	}
}
