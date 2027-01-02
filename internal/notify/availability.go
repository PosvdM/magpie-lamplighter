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
	Provider, Label string
	State           store.AvailabilityState
	// One exhausted window per blocked account, with its other limits.
	Blockers   []TotalMember
	changed    map[string][]string
	down, back bool
	carrier    *Message
	summary    BarkAvailability
	outage     *barkDispatch
	due        bool
}

func (p *Pool) Begin(old *store.AvailabilityState, now time.Time) {
	s := &p.State
	p.due = true
	p.summary = BarkAvailability{Available: s.Available, Total: len(s.Members)}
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
	if (old.Available == 0) == (s.Available == 0) {
		s.Owner = old.Owner
		// A baseline taken during an outage has no carrier. A later change
		// of blockers during that same outage is not a new transition.
		if s.Available == 0 && s.Owner == "" {
			s.Owner = AvailabilityWindow
		}
		if pair := old.Pair; pair != nil && now.Sub(time.Unix(pair.RetryAt, 0)) <= pendingRecoveryAge {
			s.Pair = pair
			p.changed = map[string][]string{pair.Group: {pair.Window}}
		}
		if old.Pending != nil {
			n := *old.Pending
			s.Pending = &n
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
		case p.back && len(before) > 0 && len(after) == 0:
			p.changed[key] = before
			for _, id := range before {
				seven := id == quota.WindowSevenDay || providers.WindowKind(id) == quota.KindSevenDay
				if !slices.Contains(n.Classes, seven) {
					n.Classes = append(n.Classes, seven)
				}
			}
		}
	}
	if p.down {
		n.Causes = p.changed
	}
	s.Pending = n
}

// attach gives the first exhausted window spanning this entire pool the
// outage. A change of the blocking windows is not a second outage.
func (p *Pool) attach(msg *Message, t Total) bool {
	// A partial total is still about this pool but cannot carry the
	// entire outage or its end.
	if len(t.Members) != len(p.State.Members) {
		if msg.Items[0].Type != SeverityExhausted {
			msg.pool = p
		}
		return true
	}
	msg.pool = p
	switch msg.Items[0].Type {
	case SeverityExhausted:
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
		if pair := p.State.Pair; pair != nil && pair.Total == t.WindowID && pair.Window == t.WindowID {
			msg.rising = append(msg.rising, pair.Group)
		}
		if p.back && p.State.Pending != nil {
			for _, ids := range p.changed {
				if slices.Contains(ids, t.WindowID) {
					p.State.Pending = nil
					msg.back = true
					break
				}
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
	if !p.due {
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
