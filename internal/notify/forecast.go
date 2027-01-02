package notify

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// Limit is another window of an account that holds up the same requests as
// the window of a notification: while either is used up, neither can be used.
type Limit struct {
	Window quota.Window
	// Unread is set when no reading that still holds tells the window, or
	// when the account should have it and shows none; Window then has
	// Remaining 100.
	Unread bool
	// Apart marks a window of another quota group, such as the account-wide
	// windows next to the weekly window of one model.
	Apart bool
}

// forecastSteps is how many steps of an estimate a push shows. The item has
// them all.
const forecastSteps = 4

// recoversAt returns when w, a used-up window, can be used again without any
// new use: at the latest reset of w and the used-up ones of limits. ok is
// false when that is not known.
//
// A used-up window without a reset still to come, or with a reading that no
// longer holds, tells nothing, also when its reset has just passed: only a
// reading shows that the quota is back. A window that was not read as used
// up, but may be by now, is free one period from now at the latest, so it
// matters only for an earlier recovery.
func recoversAt(w quota.Window, limits []Limit, now time.Time) (at time.Time, ok bool) {
	var unread time.Time
	for _, l := range append([]Limit{{Window: w}}, limits...) {
		reset := l.Window.Reset
		switch {
		case l.Window.Remaining <= ExhaustedRemaining:
			if l.Unread || !reset.After(now) {
				return time.Time{}, false
			}
			if reset.After(at) {
				at = reset
			}
		case l.Unread || !l.Window.Elapsed.IsZero():
			period := windowPeriod(l.Window)
			if period <= 0 {
				return time.Time{}, false
			}
			if free := now.Add(period); free.After(unread) {
				unread = free
			}
		}
	}
	return at, !at.Before(unread)
}

// windowPeriod is the length of w, zero when it is not known.
func windowPeriod(w quota.Window) time.Duration {
	switch {
	case w.Period > 0:
		return w.Period
	case quota.IsFiveHour(w):
		return quota.FiveHours
	case quota.IsSevenDay(w):
		return quota.SevenDays
	}
	return 0
}

// recoveryEstimate estimates when the window that members, all used up, have
// in common recovers. Each account brings back its share of the weight of all
// of them, also of those whose time is not known.
func (a *Alerts) recoveryEstimate(members []TotalMember, now time.Time) *store.RecoveryEstimate {
	type share struct {
		at     time.Time
		weight float64
	}
	largest, all := 0.0, 0.0
	for _, m := range members {
		largest = math.Max(largest, m.Weight)
	}
	out := &store.RecoveryEstimate{Steps: []store.RecoveryStep{}}
	var shares []share
	for _, m := range members {
		weight := m.Weight / largest
		all += weight
		if at, ok := recoversAt(m.Window, m.Limits, now); ok {
			shares = append(shares, share{at.Truncate(time.Second), weight})
		} else {
			out.Incomplete = true
		}
	}
	slices.SortStableFunc(shares, func(x, y share) int { return x.at.Compare(y.at) })
	back := 0.0
	for i, s := range shares {
		back += s.weight
		if i+1 < len(shares) && shares[i+1].at.Equal(s.at) {
			continue
		}
		// Rounding neither hides an account with little weight nor makes up
		// for one that is missing.
		percent := math.Max(math.Round(back/all*1e4)/100, 0.01)
		if i+1 == len(shares) && !out.Incomplete {
			percent = 100
		} else {
			percent = math.Min(percent, 99.99)
		}
		out.Steps = append(out.Steps, store.RecoveryStep{At: s.at.In(a.Cfg.Location()).Format(time.RFC3339), RemainingPercent: percent})
	}
	return out
}

// groupEstimate is recoveryEstimate for the used-up window w of g. total is
// the one for the total, nil unless w is the total too (Group Single): it
// tells only the other windows that are as well, since of any other the
// account has just a part.
func (a *Alerts) groupEstimate(g Group, w quota.Window, now time.Time) (account, total *store.RecoveryEstimate) {
	limits := g.Limits[w.ID]
	members := []TotalMember{{Weight: 1, Window: w, Limits: limits}}
	account = a.recoveryEstimate(members, now)
	if g.Single[w.ID] {
		total = a.recoveryEstimate(members, now)
	}
	for _, l := range limits {
		if l.Apart || l.Unread || !l.Window.Elapsed.IsZero() {
			continue
		}
		other := windowRemaining(l.Window, l.Window.Remaining, l.Window.Remaining <= ExhaustedRemaining)
		account.OtherWindows = append(account.OtherWindows, other)
		if total != nil && g.Single[l.Window.ID] {
			total.OtherWindows = append(total.OtherWindows, other)
		}
	}
	return account, total
}

// totalEstimate is recoveryEstimate for t, all of whose members are used up.
func (a *Alerts) totalEstimate(t Total, now time.Time) *store.RecoveryEstimate {
	out := a.recoveryEstimate(t.Members, now)
	for _, other := range t.Others {
		if len(other.Members) == 0 || slices.ContainsFunc(other.Members, func(m TotalMember) bool { return !m.Window.Elapsed.IsZero() }) {
			continue
		}
		remaining, exhausted := other.weighted(func(m TotalMember) float64 { return m.Window.Remaining })
		out.OtherWindows = append(out.OtherWindows, windowRemaining(other.Members[0].Window, remaining, exhausted))
	}
	return out
}

func windowRemaining(w quota.Window, remaining float64, exhausted bool) store.WindowRemaining {
	name := quota.Kind(w)
	if name == "" {
		name = quota.ShortLabel(w.Label)
	}
	return store.WindowRemaining{Window: name, RemainingPercent: itemPercent(remaining, exhausted)}
}

// itemPercent rounds remaining to two decimals. Quota that is not used up
// does not round to 0.
func itemPercent(remaining float64, exhausted bool) float64 {
	value := math.Round(remaining*100) / 100
	if value == 0 && !exhausted && remaining > 0 {
		value = 0.01
	}
	return value
}

// stepLines returns a line for each of the first forecastSteps steps of r,
// and one that says how many are left out. Steps of the same minute, which
// read the same, make one line.
func (a *Alerts) stepLines(r *store.RecoveryEstimate, now time.Time) []string {
	var times, lines []string
	for _, step := range r.Steps {
		at, err := time.Parse(time.RFC3339, step.At)
		if err != nil {
			continue
		}
		when := FormatTime(at, a.Cfg.Location(), a.Lang)
		line := T(a.Lang, "forecast_step", when, waitText(at.Sub(now), a.Lang), forecastPercent(step.RemainingPercent))
		if n := len(times); n > 0 && times[n-1] == when {
			lines[n-1] = line
			continue
		}
		times, lines = append(times, when), append(lines, line)
	}
	if more := len(lines) - forecastSteps; more > 0 {
		lines = append(lines[:forecastSteps], T(a.Lang, "forecast_more", more))
	}
	return lines
}

// forecastPercent formats a percentage of a step: only a full window is
// 100%.
func forecastPercent(value float64) string {
	switch n := roundPercent(value); {
	case n == 0:
		return "<1%"
	case n == 100 && value < 100:
		return ">99%"
	default:
		return fmt.Sprintf("%d%%", n)
	}
}

// groupForecast is the line about r, the estimate of the window label of an
// account.
func (a *Alerts) groupForecast(label string, r *store.RecoveryEstimate, now time.Time) string {
	lines := a.stepLines(r, now)
	if len(lines) == 0 {
		return T(a.Lang, "forecast_one_unknown", label)
	}
	return T(a.Lang, "forecast_one", label, strings.Join(lines, "\n"))
}

// totalForecast returns the lines about r, the estimate of a total. They
// name no account.
func (a *Alerts) totalForecast(r *store.RecoveryEstimate, now time.Time) []string {
	lines := a.stepLines(r, now)
	if len(lines) == 0 {
		lines = []string{T(a.Lang, "forecast_unknown")}
	} else {
		lines = append([]string{T(a.Lang, "forecast")}, lines...)
		if r.Incomplete {
			lines = append(lines, T(a.Lang, "forecast_part"))
		}
	}
	if len(r.OtherWindows) > 0 {
		var parts []string
		for _, w := range r.OtherWindows {
			parts = append(parts, w.Window+" "+totalPercent(w.RemainingPercent, w.RemainingPercent == 0))
		}
		lines = append(lines, T(a.Lang, "forecast_others", strings.Join(parts, " / ")))
	}
	return lines
}

// waitText is how long d is, in its two largest units and rounded up to the
// minute, or to the hour from a day on.
func waitText(d time.Duration, lang string) string {
	unit := time.Minute
	if d > 24*time.Hour-time.Minute {
		unit = time.Hour
	}
	// Divided first: d can be the longest Duration, which adding overflows.
	n := int(d / unit)
	if d%unit > 0 {
		n++
	}
	n = max(1, n)
	big, small, names := n/60, n%60, [2]string{"hours", "minutes"}
	if unit == time.Hour {
		big, small, names = n/24, n%24, [2]string{"days", "hours"}
	}
	var parts []string
	if big > 0 {
		parts = append(parts, T(lang, "wait_"+names[0], big))
	}
	if small > 0 {
		parts = append(parts, T(lang, "wait_"+names[1], small))
	}
	return T(lang, "wait", strings.Join(parts, " "))
}
