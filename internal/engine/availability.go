package engine

import (
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// poolsLocked uses raw group keys: Claude, Opus and Sonnet all have the
// label Claude. Each account contributes once, even when some plans have
// no 5-hour window. An unread pool keeps its last comparable observation.
func (e *Engine) poolsLocked(cfg config.Config, totals map[string]*quotaTotal, now time.Time) (map[string]*notify.Pool, map[string]*store.AvailabilityState) {
	pools := map[string]*notify.Pool{}
	held := map[string]bool{}
	hidden := map[string]bool{}
	for _, t := range totals {
		if cfg.GroupHidden(t.provider, t.label) {
			for raw := range t.rawKeys {
				hidden[raw] = true
			}
			continue
		}
		for raw := range t.rawKeys {
			held[raw] = held[raw] || t.missing || t.stale
		}
		for _, m := range t.members {
			g := e.groups[m.Key]
			raw := strings.TrimPrefix(g.Key, g.Provider+":"+g.AuthIndex+":")
			t.raw = raw
			p := pools[raw]
			if p == nil {
				p = &notify.Pool{Provider: g.Provider, Label: g.SourceLabel}
				if raw == "claude:seven-day-opus" {
					p.Label = "Claude Opus"
				}
				if raw == "claude:seven-day-sonnet" {
					p.Label = "Claude Sonnet"
				}
				p.State.Members = map[string]store.PoolMember{}
				pools[raw] = p
			}
			if _, seen := p.State.Members[g.Key]; seen {
				continue
			}
			cred := e.creds[g.AuthIndex]
			if e.credProblems[g.AuthIndex].blocked || e.pollErrs[""] != "" || !e.keptHeld[g.AuthIndex].IsZero() || g.placeholder && !g.unstarted {
				held[raw] = true
			}
			// The main pool limits a model, never the other way round.
			if main := providers.LimitingGroup(g.Provider, raw); main != "" {
				base := e.groups[g.Provider+":"+g.AuthIndex+":"+main]
				if base == nil || len(base.Windows) == 0 || cfg.GroupHidden(g.Provider, base.SourceLabel) {
					held[raw] = true
				}
			}
			member := store.PoolMember{Plan: m.Plan}
			limits := e.limitsLocked(cfg, cred, g, "", now)
			elapsed := false
			for _, l := range limits {
				w := l.Window
				elapsed = elapsed || !w.Elapsed.IsZero()
				if l.Unread {
					held[raw] = true
				}
				member.Windows = append(member.Windows, w.ID)
				if w.Remaining <= notify.ExhaustedRemaining {
					if len(member.Blocked) == 0 {
						p.Blockers = append(p.Blockers, notify.TotalMember{Key: g.Key, Window: w, Limits: limits})
					}
					member.Blocked = append(member.Blocked, w.ID)
				}
			}
			if len(member.Blocked) == 0 {
				if elapsed {
					held[raw] = true
				}
				p.State.Available++
			}
			slices.Sort(member.Windows)
			slices.Sort(member.Blocked)
			p.State.Members[g.Key] = member
		}
	}
	old := e.state.Availability
	next := map[string]*store.AvailabilityState{}
	for raw, s := range old {
		if s == nil || hidden[raw] {
			continue
		}
		for key := range s.Members {
			pin := groupPin(key)
			if since, ok := e.state.AbsentSince[pin]; ok && e.creds[pin] == nil && now.Sub(time.Unix(since, 0)) < totalAbsentGrace {
				held[raw] = true
			}
			if c := e.creds[pin]; c != nil && cfg.Provider(c.Provider).Monitor && !c.usageWithheld() {
				if e.keptTrouble[pin] != "" || c.keptOnly() && e.keptAt[pin].IsZero() {
					held[raw] = true
				}
			}
		}
		if held[raw] {
			next[raw] = s
		}
	}
	for raw, p := range pools {
		if held[raw] {
			delete(pools, raw)
			continue
		}
		if len(p.State.Members) >= 2 {
			next[raw] = &p.State
		}
	}
	return pools, next
}
