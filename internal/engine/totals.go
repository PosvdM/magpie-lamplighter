package engine

import (
	"cmp"
	"context"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// totalAbsentGrace is how long an account Magpie no longer lists still
// counts as missing from its totals, as the accounts of a Magpie plugin that
// is being reloaded are. After it the account counts as removed. An account
// Magpie lists as off is removed at once.
const totalAbsentGrace = 30 * time.Minute

// quotaTotal is one window of a quota group, by provider, source label and
// window ID as in list_quotas and the chart, with the accounts that have it.
type quotaTotal struct {
	provider, label, window, raw string
	// rawKeys are the quota group keys without the provider and the pin.
	rawKeys map[string]bool
	pins    map[string]bool
	members []notify.TotalMember
	// missing is set while an account that has the window, or may have it,
	// shows none; stale while the reading of one that shows it does not
	// hold.
	missing, stale bool
}

// totalKey is the key of a total in store.State Totals.
func totalKey(provider, label, window string) string {
	return config.GroupID(provider, label) + "|" + window
}

// processTotals runs the alerts on the total of every window that several
// accounts of a provider have (notify.Alerts ProcessTotal). It runs on the
// loop, after the readings of a pass.
//
// A total is processed only while every account of it has a reading that
// holds. Otherwise its baseline stays as it is, and the total is compared
// with it once the last reading is back. The baseline of a window that only
// one account has, or none, is dropped.
func (e *Engine) processTotals(ctx context.Context, cfg config.Config, now time.Time) {
	if e.alerts == nil || e.state == nil || ctx.Err() != nil {
		return
	}
	e.mu.Lock()
	if !e.credsListed {
		e.mu.Unlock()
		return
	}
	totals := e.quotaTotalsLocked(cfg, now, "")
	pools, next := e.poolsLocked(cfg, totals, now)
	e.mu.Unlock()
	for raw, p := range pools {
		p.Begin(e.state.Availability[raw], now)
	}
	for raw, p := range pools {
		if main := providers.LimitingGroup(p.Provider, raw); main != "" {
			p.SuppressMirror(pools[main], raw, main, e.state.Availability[raw], e.state.Availability[main])
		}
	}
	e.alerts.PrepareBark(e.state, pools)
	others := otherTotals(totals)
	sent := false
	keys := make([]string, 0, len(totals))
	for key := range totals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		t := totals[key]
		stored := e.state.Totals[key]
		if !t.missing && len(t.pins) < 2 {
			if _, ok := e.state.Totals[key]; ok {
				delete(e.state.Totals, key)
				e.dirty = true
			}
			continue
		}
		hidden := cfg.GroupHidden(t.provider, t.label)
		if t.missing || t.stale {
			if stored != nil && hidden && !stored.Hidden {
				stored.Hidden = true
				e.dirty = true
			}
			continue
		}
		before := stored.Clone()
		tried := e.alerts.ProcessTotal(ctx, e.state, notify.Total{
			Pool: pools[t.raw], Key: key, Provider: t.provider, Group: t.label, WindowID: t.window, Hidden: hidden, Members: t.members, Others: others[key],
		}, now)
		if !reflect.DeepEqual(before, e.state.Totals[key]) {
			e.dirty = true
		}
		sent = sent || tried
	}
	for _, raw := range slices.Sorted(maps.Keys(pools)) {
		if e.alerts.FinishPool(ctx, pools[raw], now) {
			sent = true
		}
	}
	if e.alerts.FlushBark(ctx, e.state, pools) {
		sent = true
		e.dirty = true
	}
	if len(next)+len(e.state.Availability) > 0 && !reflect.DeepEqual(e.state.Availability, next) {
		e.state.Availability = next
		e.dirty = true
	}
	// Save the pass together: a restart must see the carrier and the
	// account it covered at the same point in their delivery.
	if sent {
		e.saveState()
	}
}

// otherTotals returns, by the key of each total, the totals of the other
// windows of its quota groups, 5-hour window first. Only those of the same
// accounts count, each with a reading that holds: another set of accounts
// would pass for the same scope, and one account alone would show its quota.
func otherTotals(totals map[string]*quotaTotal) map[string][]notify.Total {
	same := func(x, y notify.TotalMember) bool { return x.Key == y.Key }
	out := map[string][]notify.Total{}
	for key, t := range totals {
		for otherKey, other := range totals {
			if otherKey != key && !other.missing && !other.stale && len(other.members) > 0 && slices.EqualFunc(t.members, other.members, same) {
				out[key] = append(out[key], notify.Total{Key: otherKey, WindowID: other.window, Members: other.members})
			}
		}
		slices.SortFunc(out[key], func(x, y notify.Total) int {
			return cmp.Or(cmp.Compare(windowOrder(x.Members[0].Window), windowOrder(y.Members[0].Window)), cmp.Compare(x.Key, y.Key))
		})
	}
	return out
}

// limitsLocked returns the windows that apply together with the window id of
// g, a group of cred, for its recovery estimate: the other windows of the
// group and those of the group that limits it (providers.LimitingGroup). Any
// other group is quota of its own. The caller holds mu and runs on the loop,
// which owns e.state.
func (e *Engine) limitsLocked(cfg config.Config, cred *Cred, g *GroupView, id string, now time.Time) []notify.Limit {
	limits := e.groupLimitsLocked(cfg, cred, g.Key, g, id, now)
	prefix := g.Provider + ":" + g.AuthIndex + ":"
	if main := providers.LimitingGroup(g.Provider, strings.TrimPrefix(g.Key, prefix)); main != "" {
		main = prefix + main
		for _, l := range e.groupLimitsLocked(cfg, cred, main, e.groups[main], "", now) {
			l.Apart = true
			limits = append(limits, l)
		}
	}
	return limits
}

// groupLimitsLocked returns the windows of g, the group key of cred or nil,
// other than except, and the ones it should have but does not show.
func (e *Engine) groupLimitsLocked(cfg config.Config, cred *Cred, key string, g *GroupView, except string, now time.Time) []notify.Limit {
	var out []notify.Limit
	shown := map[string]bool{except: true}
	if g != nil {
		for _, w := range g.Windows {
			if shown[w.ID] {
				continue
			}
			shown[w.ID] = true
			window := g.ownWindow(w)
			out = append(out, notify.Limit{Window: window, Unread: !e.readingHoldsLocked(cfg, cred, g, w, window, now)})
		}
	}
	if e.state == nil || e.state.Groups[key] == nil {
		return out
	}
	rawKeys := map[string]bool{strings.TrimPrefix(key, cred.Provider+":"+cred.AuthIndex+":"): true}
	for _, id := range slices.Sorted(maps.Keys(e.state.Groups[key].Windows)) {
		if shown[id] || !e.windowMissingLocked(cred, rawKeys, id) {
			continue
		}
		window := quota.Window{ID: id, Remaining: 100}
		switch providers.WindowKind(id) {
		case quota.KindFiveHour:
			window.Period = quota.FiveHours
		case quota.KindSevenDay:
			window.Period = quota.SevenDays
		}
		out = append(out, notify.Limit{Window: window, Unread: true})
	}
	return out
}

// ownWindow is w, a window of g, without a reset that is not its own
// (GroupView placeholder).
func (g *GroupView) ownWindow(w WindowView) quota.Window {
	window := w.Window
	if g.placeholder && quota.IsFiveHour(window) {
		window.Reset = time.Time{}
	}
	return window
}

// singleQuotaWindow reports whether the quota group groupKey is of the only
// account that has its window windowID, so that the account is the total.
// It is false while another account that has the window, or may have it,
// shows none. It runs on the loop, without mu.
func (e *Engine) singleQuotaWindow(groupKey, windowID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.groups[groupKey]
	if g == nil || e.state == nil || !e.credsListed {
		return false
	}
	key := totalKey(g.Provider, g.SourceLabel, windowID)
	t := e.quotaTotalsLocked(e.cfg, e.now(), key)[key]
	return t != nil && !t.missing && len(t.pins) == 1 && t.pins[g.AuthIndex]
}

// quotaTotalsLocked returns the totals of the accounts cfg monitors and of
// the stored baselines by key, only the one of key only when it is not
// empty. The caller holds mu and runs on the loop, which owns e.state.
func (e *Engine) quotaTotalsLocked(cfg config.Config, now time.Time, only string) map[string]*quotaTotal {
	creds := make([]*Cred, 0, len(e.creds))
	for _, cred := range e.creds {
		if cfg.Provider(cred.Provider).Monitor && !cred.usageWithheld() {
			creds = append(creds, cred)
		}
	}
	totals := map[string]*quotaTotal{}
	groups := make([]*GroupView, 0, len(e.groups))
	for _, g := range e.groups {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	for _, g := range groups {
		cred := e.creds[g.AuthIndex]
		if cred == nil || !slices.Contains(creds, cred) {
			continue
		}
		for _, w := range g.Windows {
			key := totalKey(g.Provider, g.SourceLabel, w.ID)
			if only != "" && key != only {
				continue
			}
			t := totals[key]
			if t == nil {
				t = &quotaTotal{provider: g.Provider, label: g.SourceLabel, window: w.ID, rawKeys: map[string]bool{}, pins: map[string]bool{}}
				totals[key] = t
			}
			t.rawKeys[strings.TrimPrefix(g.Key, g.Provider+":"+g.AuthIndex+":")] = true
			t.pins[g.AuthIndex] = true
			window := g.ownWindow(w)
			t.stale = t.stale || !e.readingHoldsLocked(cfg, cred, g, w, window, now)
			plan := providers.PlanOf(cred.Provider, e.plans[cred.AuthIndex])
			weight := cfg.AccountWeights[cred.Name]
			if !(weight > 0) {
				weight = plan.Weight
			}
			if !(weight > 0) {
				weight = 1
			}
			member := notify.TotalMember{Key: g.Key, Weight: weight, Plan: plan.Name, Window: window}
			if window.Remaining <= notify.ExhaustedRemaining {
				member.Limits = e.limitsLocked(cfg, cred, g, w.ID, now)
			}
			t.members = append(t.members, member)
		}
	}
	for key, stored := range e.state.Totals {
		if only != "" && key != only {
			continue
		}
		t := totals[key]
		if t == nil {
			provider, rest, _ := strings.Cut(key, "|")
			cut := max(strings.LastIndex(rest, "|"), 0)
			t = &quotaTotal{provider: provider, label: rest[:cut], window: strings.TrimPrefix(rest[cut:], "|"), rawKeys: map[string]bool{}, pins: map[string]bool{}}
			totals[key] = t
		}
		if stored == nil {
			continue
		}
		for member := range stored.Members {
			pin := groupPin(member)
			t.rawKeys[strings.TrimPrefix(member, t.provider+":"+pin+":")] = true
			if since, absent := e.state.AbsentSince[pin]; absent && e.creds[pin] == nil && now.Sub(time.Unix(since, 0)) < totalAbsentGrace {
				t.missing = true
			}
		}
	}
	for _, t := range totals {
		for _, cred := range creds {
			if cred.Provider == t.provider && !t.pins[cred.AuthIndex] && len(t.rawKeys) > 0 && e.windowMissingLocked(cred, t.rawKeys, t.window) {
				t.missing = true
			}
		}
	}
	return totals
}

// readingHoldsLocked reports whether the reading w of a window of cred still
// tells its quota; window is w without a reset that is not its own. It does
// not once its reset has passed, while it is one of a cycle that ended
// (notify.Bounced), or while the window's own baseline is to start over. The
// reading of an account whose quota comes only from Magpie holds, however
// old, while Magpie reads the account without trouble, as its quota is
// unused meanwhile; any other holds for three polls, at least 15 minutes, as
// for the forecasts (fitStart), and for half a poll once the last query of
// the account failed, as a passive reading may have come since.
func (e *Engine) readingHoldsLocked(cfg config.Config, cred *Cred, g *GroupView, w WindowView, window quota.Window, now time.Time) bool {
	if math.IsNaN(window.Remaining) || math.IsInf(window.Remaining, 0) || !window.Reset.IsZero() && !now.Before(window.Reset) {
		return false
	}
	if stored := e.state.Groups[g.Key]; stored != nil {
		if ws := stored.Windows[w.ID]; ws != nil && (ws.Rebase || notify.Bounced(ws, window)) {
			return false
		}
	}
	if cred.keptOnly() {
		return e.keptTrouble[cred.AuthIndex] == ""
	}
	age := now.Sub(w.ReadAt)
	if e.pollErrs[cred.AuthIndex] != "" {
		return age < cfg.PollInterval()/2
	}
	return age <= max(15*time.Minute, 3*cfg.PollInterval())
}

// windowMissingLocked reports whether cred, which shows no window id in the
// quota groups rawKeys, has the window all the same or may have it: its last
// reading had it and none came since the start or since Magpie could not
// read the account, or the account was never read.
func (e *Engine) windowMissingLocked(cred *Cred, rawKeys map[string]bool, id string) bool {
	pin := cred.AuthIndex
	if cred.keptOnly() {
		// A good card lists every window of the account, except one
		// withoutUnknownResets left out (keptHeld).
		_, unread := e.keptUnread[pin]
		if !unread && !e.keptAt[pin].IsZero() && e.keptHeld[pin].IsZero() {
			return false
		}
	}
	read := false
	for key, g := range e.state.Groups {
		if g == nil || groupPin(key) != pin {
			continue
		}
		read = read || len(g.Windows) > 0 || g.ActiveWindows != nil
		if !rawKeys[strings.TrimPrefix(key, cred.Provider+":"+pin+":")] {
			continue
		}
		if g.ActiveWindows != nil {
			if slices.Contains(g.ActiveWindows, id) {
				return true
			}
		} else if g.Windows[id] != nil {
			return true
		}
	}
	return !read
}
