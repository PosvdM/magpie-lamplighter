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
	missing := map[string]bool{}
	hidden := map[string]bool{}
	for _, t := range totals {
		if cfg.GroupHidden(t.provider, t.label) {
			for raw := range t.rawKeys {
				hidden[raw] = true
			}
			continue
		}
		for raw := range t.rawKeys {
			missing[raw] = missing[raw] || t.missing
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
			if !e.keptHeld[g.AuthIndex].IsZero() || g.placeholder && !g.unstarted {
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
			// A failed list or credential check is not a reading. A fresh
			// empty window still proves the account is blocked, but an
			// elapsed window alone cannot prove a recovery.
			unknown := e.credProblems[g.AuthIndex].blocked || e.pollErrs[""] != ""
			for _, l := range limits {
				w := l.Window
				member.Windows = append(member.Windows, w.ID)
				source := g.Key
				if l.Apart {
					source = g.Provider + ":" + g.AuthIndex + ":" + providers.LimitingGroup(g.Provider, raw)
				}
				long := w.Reset.Sub(now) > 24*time.Hour
				if group := e.state.Groups[source]; group != nil && group.Windows[w.ID] != nil {
					long = long || group.Windows[w.ID].Long
				}
				if notify.SevenDayClass(w, &store.WindowState{Long: long}) {
					member.Long = append(member.Long, w.ID)
				}
				if l.Unread || !w.Elapsed.IsZero() {
					unknown = true
					continue
				}
				if w.Remaining <= notify.ExhaustedRemaining {
					if len(member.Blocked) == 0 {
						p.Blockers = append(p.Blockers, notify.TotalMember{Key: g.Key, Window: w, Limits: limits})
					}
					member.Blocked = append(member.Blocked, w.ID)
				}
			}
			if len(member.Blocked) == 0 {
				member.Unknown = unknown
				if unknown {
					p.Unconfirmed = true
				} else {
					p.State.Available++
				}
			}
			slices.Sort(member.Long)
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
					// A known account can be absent from the window totals on a
					// failed read. Keep its identity, never its last quota, when a
					// peer has a confirmed return.
					p := pools[raw]
					if p == nil || p.State.Available == 0 {
						held[raw] = true
						continue
					}
					if _, ok := p.State.Members[key]; !ok {
						m := s.Members[key]
						m.Unknown = true
						m.Blocked = nil
						p.State.Members[key] = m
						p.Unconfirmed = true
					}
				}
			}
		}
		if held[raw] || missing[raw] {
			next[raw] = s
		}
	}
	for raw, p := range pools {
		if missing[raw] && (!p.Unconfirmed || old[raw] == nil || len(p.State.Members) != len(old[raw].Members)) {
			held[raw] = true
		}
		if p.Unconfirmed && p.State.Available == 0 {
			held[raw] = true
			if old[raw] != nil {
				next[raw] = old[raw]
			}
		}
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
