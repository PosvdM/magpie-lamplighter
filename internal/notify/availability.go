package notify

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

const AvailabilityWindow = "availability"

// Pool is a pass over a complete set of accounts. A real window's total
// can carry the transition; FinishPool sends only what it did not cover.
type Pool struct {
	initial         bool
	Provider, Label string
	State           store.AvailabilityState
	// One exhausted window per blocked account, with its other limits.
	Blockers         []TotalMember
	changed          map[string][]string
	down, back       bool
	carrier          *Message
	summary          BarkAvailability
	outage, restored *barkDispatch
	Unconfirmed      bool
	returning        bool
	common           []string
	waitForAccount   bool
	due              bool
}

func (p *Pool) Begin(old *store.AvailabilityState, now time.Time) {
	s := &p.State
	p.due = true
	p.initial = true
	p.summary = BarkAvailability{Available: s.Available, Total: len(s.Members), Unconfirmed: p.Unconfirmed}
	if len(p.Blockers) > 0 {
		var times []time.Time
		for _, m := range p.Blockers {
			at, ok := recoversAt(m.Window, m.Limits, now)
			if !ok {
				p.summary.Incomplete = true
				continue
			}
			times = append(times, at.Truncate(time.Second))
		}
		slices.SortFunc(times, time.Time.Compare)
		for i, at := range times {
			if i+1 == len(times) || !times[i+1].Equal(at) {
				p.summary.Steps = append(p.summary.Steps, BarkStep{At: at, Available: s.Available + i + 1})
			}
		}
	}
	if len(s.Members) < 2 || old == nil || len(old.Members) != len(s.Members) {
		return
	}
	for key, m := range s.Members {
		was, ok := old.Members[key]
		if !ok || !slices.Equal(was.Windows, m.Windows) || was.Plan != "" && m.Plan != "" && !providers.SamePlan(p.Provider, was.Plan, m.Plan) {
			return
		}
		if m.Plan == "" {
			m.Plan = was.Plan
			s.Members[key] = m
		}
	}
	p.initial = false
	if old.Available == 0 {
		p.common = sharedBlockers(old)
		if old.Cross || old.Owner == AvailabilityWindow || old.Owner != "" && !slices.Contains(p.common, old.Owner) {
			p.common = nil
		}
	}
	if (old.Available == 0) == (s.Available == 0) {
		s.Owner = old.Owner

		if s.Available == 0 {
			current := sharedBlockers(s)
			s.Cross = !slices.ContainsFunc(p.common, func(id string) bool { return slices.Contains(current, id) })
		}
		if pair := old.Pair; pair != nil && now.Sub(time.Unix(pair.RetryAt, 0)) <= pendingRecoveryAge {
			s.Pair = pair
			p.changed = map[string][]string{pair.Group: append([]string{pair.Window}, pair.Windows...)}
		}
		if old.Pending != nil {
			n := *old.Pending
			s.Pending = &n
			if len(n.Causes) > 0 {
				p.changed = n.Causes
			}
			if s.Available > 0 {
				p.returning = true
			}
			wait := time.Unix(n.RetryAt, 0).Sub(now)
			p.due = wait <= 0 || wait > totalRetryGap
		}
		return
	}
	p.down, p.back = s.Available == 0, s.Available > 0
	p.changed = map[string][]string{}
	n := &store.AvailabilityNotice{At: now.Unix()}
	for key, m := range s.Members {
		before, after := old.Members[key].Blocked, m.Blocked
		switch {
		case p.down && len(before) == 0:
			p.changed[key] = after
		case p.back && len(before) > 0 && len(after) == 0 && !m.Unknown:
			p.changed[key] = before
			for _, id := range before {
				seven := slices.Contains(old.Members[key].Long, id) || slices.Contains(m.Long, id) || id == quota.WindowSevenDay || providers.WindowKind(id) == quota.KindSevenDay
				if !slices.Contains(n.Classes, seven) {
					n.Classes = append(n.Classes, seven)
				}
			}
		}
	}
	n.Causes = p.changed
	if p.back {
		p.returning = true
	} else {
		s.Cross = len(sharedBlockers(s)) == 0
	}
	s.Pending = n
}

func sharedBlockers(s *store.AvailabilityState) []string {
	var ids []string
	first := true
	for _, m := range s.Members {
		if first {
			ids = slices.Clone(m.Blocked)
			first = false
			continue
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(m.Blocked, id) })
	}
	return ids
}

// SuppressMirror drops a model's transition only if the main pool
// reports it for exactly the same accounts and blockers.
func (p *Pool) SuppressMirror(main *Pool, raw, base string, old, parent *store.AvailabilityState) {
	if main == nil || (!p.down && !p.back) || p.down != main.down || p.back != main.back {
		return
	}
	equal := func(child, parent *store.AvailabilityState) bool {
		if child == nil || parent == nil || len(child.Members) != len(parent.Members) {
			return false
		}
		for key, m := range child.Members {
			other, ok := parent.Members[strings.TrimSuffix(key, raw)+base]
			if !ok || m.Unknown != other.Unknown || !slices.Equal(m.Blocked, other.Blocked) {
				return false
			}
		}
		return true
	}
	if equal(&p.State, &main.State) && equal(old, parent) {
		p.State.Pending = nil
		p.returning = false
		p.down, p.back = false, false
	}
}

func (p *Pool) returns(id string) bool {
	if p == nil || !p.returning {
		return false
	}
	for _, ids := range p.changed {
		if slices.Contains(ids, id) {
			return true
		}
	}
	return false
}

// attach gives the first exhausted window spanning this entire pool the
// outage. A change of the blocking windows is not a second outage.
func (p *Pool) attach(msg *Message, t Total, progress store.Delivery, now time.Time) bool {
	// A partial total is still about this pool but cannot carry the
	// entire outage or its end.
	if len(t.Members) != len(p.State.Members) {
		if msg.Items[0].Type != SeverityExhausted {
			msg.pool = p
			if msg.Kind == KindRecovery && p.returns(t.WindowID) {
				msg.back = true
			}
		}
		return true
	}
	msg.pool = p
	switch msg.Items[0].Type {
	case SeverityExhausted:
		if !p.down && p.State.Owner == "" && p.State.Available == 0 && p.State.Pending == nil {
			if !p.initial {
				return false
			}
			// A window total may have a baseline from before the pool was
			// introduced or before its membership changed.
			p.down = true
			p.changed = map[string][]string{}
			for key, m := range p.State.Members {
				p.changed[key] = m.Blocked
			}
			p.State.Pending = &store.AvailabilityNotice{Causes: p.changed, Delivery: progress, At: now.Unix()}
		}
		if p.down && p.State.Owner == "" {
			p.State.Owner = t.WindowID
		}
		if p.State.Owner == t.WindowID && p.down {
			p.carrier = msg
		}
		if p.State.Owner != "" {
			return false
		}
	case KindRecovery:
		if pair := p.State.Pair; pair != nil && (pair.Window == t.WindowID || slices.Contains(pair.Windows, t.WindowID)) {
			msg.rising = append(msg.rising, pair.Group)
		}
		if p.returns(t.WindowID) {
			msg.back = true
			// A weighted recovery cannot stand for the end of a cross-window
			// outage. In that case both records go to webhook and MCP.
			if p.back && slices.Contains(p.common, t.WindowID) {
				p.State.Pending = nil
			}
		}
	}
	return true
}

func (a *Alerts) FinishPool(ctx context.Context, p *Pool, now time.Time) bool {
	s := &p.State
	n := s.Pending
	if n == nil {
		return false
	}
	if s.Available == 0 {
		if p.carrier == nil {
			s.Owner = AvailabilityWindow
		}
	} else if now.Sub(time.Unix(n.At, 0)) > pendingRecoveryAge || !slices.ContainsFunc(n.Classes, func(seven bool) bool { return a.Cfg.RecoveryNotify.For(seven) != config.RecoveryOff }) {
		s.Pending = nil
		return false
	}
	if !p.due || p.waitForAccount {
		return false
	}
	msg := p.carrier
	if msg == nil {
		m := a.availabilityMessage(p, now)
		msg = &m
	}
	out := a.deliver(ctx, Group{}, *msg, []store.Delivery{n.Delivery})
	if out.Done[0] {
		s.Pending = nil
	} else {
		n.Delivery = out.Progress[0]
		n.RetryAt = now.Add(totalRetryGap).Unix()
	}
	return true
}

func (a *Alerts) availabilityMessage(p *Pool, now time.Time) Message {
	group := redact.Text(p.Label)
	v := p.summary
	pct := func(n int) float64 { return math.Round(10000*float64(n)/float64(v.Total)) / 100 }
	i := Item{Scope: config.ScopeTotal, Group: group, Provider: p.Provider, Window: AvailabilityWindow, AvailableAccounts: new(v.Available), TotalAccounts: v.Total, RemainingPercent: new(pct(v.Available))}
	m := Message{Label: a.totalText("label", group), pool: p, Level: LevelActive, Kind: KindRecovery}
	en := NormalizeLang(a.Lang) == LangEN
	title, line := "有账号恢复可用", "当前可用账号：%d/%d"
	if en {
		title, line = "Quota available again", "Accounts with quota: %d/%d"
	}
	if p.Unconfirmed {
		line = "已确认可用账号：%d/%d"
		if en {
			line = "Confirmed available accounts: %d/%d"
		}
	}
	m.Body = fmt.Sprintf(line, v.Available, v.Total)
	if v.Available > 0 {
		i.Type = KindRecovery
		m.Title = "✅ " + m.Label + " · " + title
	} else {
		title = "全部账号不可用"
		if en {
			title = "No accounts with quota"
		}
		m.Title = "🔴 " + m.Label + " · " + title
		m.Kind, m.Level = KindQuota, LevelTimeSensitive
		i.Type = SeverityExhausted
		i.Recovery = &store.RecoveryEstimate{Steps: []store.RecoveryStep{}, Incomplete: v.Incomplete}
		for _, step := range v.Steps {
			i.Recovery.Steps = append(i.Recovery.Steps, store.RecoveryStep{At: step.At.In(a.Cfg.Location()).Format(time.RFC3339), RemainingPercent: pct(step.Available)})
		}
		heading := "预计可用账号占比"
		if en {
			heading = "Estimated share of accounts with quota"
		}
		m.Body += "\n" + heading + "\n" + strings.Join(a.totalForecast(i.Recovery, now), "\n")
	}
	m.Items = []Item{i}
	return m
}

// On a retry, retain the weighted item if the same window still blocks
// every member. Otherwise the remaining channels need an availability
// item: it would be false to report that window as exhausted again.
func (a *Alerts) retryCarrier(t Total, remaining float64, exhausted bool, now time.Time) {
	p := t.Pool
	if p != nil && exhausted && p.State.Pending != nil && p.State.Owner == t.WindowID && len(t.Members) == len(p.State.Members) {
		m := a.totalChangeMessage(t, SeverityExhausted, remaining, now)
		m.pool = p
		p.carrier = &m
	}
}
