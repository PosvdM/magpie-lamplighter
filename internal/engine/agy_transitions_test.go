package engine

import (
	"context"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

func resetEvents(e *Engine) []Event {
	var out []Event
	for _, ev := range e.Status().Events {
		if ev.Kind == "reset" {
			out = append(out, ev)
		}
	}
	return out
}

// agy shows a 5-hour window that has not started as a full one that
// resets 5 hours after the reading. Two such readings more than 5 hours
// apart are no reset.
func TestAgyPlaceholdersRecordNoReset(t *testing.T) {
	first := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	c := &clock{t: first}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyFiveHour(first, 100, first.Add(quota.FiveHours)))
	e.pollKept(ctx)
	second := first.Add(6 * time.Hour)
	c.t = second
	setKept(h, agyFiveHour(second, 100, second.Add(quota.FiveHours)))
	e.pollKept(ctx)
	if events := resetEvents(e); len(events) != 0 {
		t.Fatalf("reset events %+v", events)
	}
}

// A used window that comes back full and not started is a reset, without
// the made-up reset time of the placeholder. A window that starts after a
// placeholder is no reset.
func TestAgyResetToPlaceholderHasNoResetTime(t *testing.T) {
	first := time.Date(2026, 12, 16, 8, 0, 0, 0, time.UTC)
	c := &clock{t: first}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyFiveHour(first, 60, first.Add(2*time.Hour)))
	e.pollKept(ctx)
	second := first.Add(3 * time.Hour)
	c.t = second
	setKept(h, agyFiveHour(second, 100, second.Add(quota.FiveHours)))
	e.pollKept(ctx)
	events := resetEvents(e)
	if len(events) != 1 || events[0].Params["reset"] != "" {
		t.Fatalf("reset events %+v", events)
	}
	third := second.Add(time.Hour)
	c.t = third
	setKept(h, agyFiveHour(third, 95, third.Add(4*time.Hour)))
	e.pollKept(ctx)
	if events := resetEvents(e); len(events) != 1 {
		t.Fatalf("reset events after the window started %+v", events)
	}
}
