package engine

import (
	"context"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// barkDepletion reuses list_quotas' forecast. A window total runs out
// with the last account, and only if none has reset in the meantime.
// This is optional text: bound the local history scan and omit an
// estimate rather than hold up delivery when history is unavailable.
func (e *Engine) barkDepletion(ctx context.Context, keys []string, id string, now time.Time) time.Time {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	windows := map[string]WindowStatus{}
	e.mu.Lock()
	poll := e.cfg.PollInterval()
	for _, key := range keys {
		g := e.groups[key]
		if g == nil || e.pollErrs[g.AuthIndex] != "" || e.keptTrouble[g.AuthIndex] != "" {
			continue
		}
		for _, w := range g.Windows {
			if w.ID != id || !w.Reset.After(now) || quota.IsFiveHour(w.Window) && (g.rolling || g.placeholder || !g.startKnown) {
				continue
			}
			windows[key] = WindowStatus{ID: id, Kind: quota.Kind(w.Window), Remaining: w.Remaining, Reset: w.Reset, ObservedAt: w.ObservedAt, ReadAt: w.ReadAt}
		}
	}
	e.mu.Unlock()
	if len(windows) != len(keys) || len(keys) == 0 {
		return time.Time{}
	}
	points := map[string][][3]float64{}
	if windows[keys[0]].Kind == quota.KindFiveHour {
		if e.history == nil {
			return time.Time{}
		}
		start := now.Add(-quota.FiveHours)
		rows, err := e.history.QuerySampled(ctx, start, start, now, 60, func(r store.Record) bool {
			w, ok := windows[r.Group]
			return ok && r.Window == id && r.Time <= w.ObservedAt.Unix() && notify.SameResetCycle(time.Unix(r.Reset, 0).UTC().Format(time.RFC3339), w.Reset.UTC().Format(time.RFC3339))
		})
		if err != nil {
			return time.Time{}
		}
		for _, r := range rows {
			points[r.Group] = append(points[r.Group], [3]float64{float64(r.Time), r.Remaining, 0})
		}
	}
	var last, reset time.Time
	for key, w := range windows {
		if reset.IsZero() || w.Reset.Before(reset) {
			reset = w.Reset
		}
		if w.Remaining <= notify.ExhaustedRemaining {
			continue
		}
		samples := points[key]
		if w.Kind == quota.KindFiveHour && (len(samples) < 3 || samples[len(samples)-1][1] != w.Remaining || samples[len(samples)-1][0]-samples[0][0] < 300) {
			return time.Time{}
		}
		dto, err := forecastWindowContext(ctx, w, TargetView{}, samples, now, poll)
		if err != nil || dto.Exhaustion == nil {
			return time.Time{}
		}
		at := quota.ParseTime(dto.Exhaustion.ISO)
		if !at.After(now) {
			return time.Time{}
		}
		if at.After(last) {
			last = at
		}
	}
	if last.Before(reset) {
		return last
	}
	return time.Time{}
}

// validBarkItem checks the latest account reading before a delayed item
// can be combined or sent, including after a runtime configuration change.
func (e *Engine) validBarkItem(key string, item notify.Item) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.groups[key]
	if g == nil || !e.cfg.Provider(g.Provider).Monitor || e.cfg.GroupHidden(g.Provider, g.SourceLabel) {
		return false
	}
	cred := e.creds[g.AuthIndex]
	if cred == nil || cred.usageWithheld() {
		return false
	}
	for _, w := range g.Windows {
		if w.ID == item.Window {
			return e.readingHoldsLocked(e.cfg, cred, g, w, g.ownWindow(w), e.now())
		}
	}
	return false
}
