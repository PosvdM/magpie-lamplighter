package engine

import (
	"context"
	"testing"
	"time"
)

// A window that is not running between slots, as after a restart or once
// Magpie reads the account again, is ignited at the next slot: the slot
// that passed is not made up for. next_due names that slot.
func TestIgnitionWaitsForTheNextSlot(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 13, 25, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited between slots: %+v", h.executed)
	}
	slot := time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)
	e.refreshTargets(cfg)
	found := false
	for _, target := range e.Status().Targets {
		if target.AuthIndex == "3" {
			found = true
			if !target.NextDue.Equal(slot.UTC()) {
				t.Fatalf("next due %v", target.NextDue)
			}
		}
	}
	if !found {
		t.Fatal("missing the Claude target")
	}
	if wake := e.nextDue(cfg); !wake.Equal(slot.UTC()) {
		t.Fatalf("wake %v", wake)
	}
	c.t = slot
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("at the slot: %+v", h.executed)
	}
}

// The daily hours that admit an automatic request run from start_hour to
// the end of the last slot's tolerance, end_hour plus 10 minutes. Manual
// ignition is not bound to them.
func TestDailyHoursAdmitTheLastSlotsTolerance(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 22, 5, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	chosen := claudeTarget(t, e)
	for _, tc := range []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 1, 6, 59, 59, 0, shanghai), false},
		{time.Date(2026, 12, 1, 7, 0, 0, 0, shanghai), true},
		{time.Date(2026, 12, 1, 15, 30, 0, 0, shanghai), true},
		{time.Date(2026, 12, 1, 22, 0, 0, 0, shanghai), true},
		{time.Date(2026, 12, 1, 22, 10, 0, 0, shanghai), true},
		{time.Date(2026, 12, 1, 22, 10, 1, 0, shanghai), false},
		{time.Date(2026, 12, 2, 3, 0, 0, 0, shanghai), false},
	} {
		c.t = tc.at
		if got := e.mayIgnite(chosen); got != tc.want {
			t.Errorf("%v: admitted %v, want %v", tc.at, got, tc.want)
		}
	}

	// Within the last slot's tolerance the window is ignited.
	c.t = time.Date(2026, 12, 1, 22, 5, 0, 0, shanghai)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("at 22:05: %+v", h.executed)
	}

	// A manual ignition after the daily hours is sent and ends as one
	// within them does. (The fake host's card does not show the new window,
	// so both end unconfirmed.)
	manual := func(at time.Time) (int, int, string) {
		c := &clock{t: at}
		e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
		cfg := e.config()
		e.poll(ctx, cfg, c.t, "", false)
		e.performDue(ctx, cfg)
		automatic := len(h.executed)
		err := e.igniteTarget(ctx, cfg, claudeTarget(t, e), true)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		return automatic, len(h.executed) - automatic, msg
	}
	nightAuto, night, nightErr := manual(time.Date(2026, 12, 1, 23, 30, 0, 0, shanghai))
	_, day, dayErr := manual(time.Date(2026, 12, 1, 15, 30, 0, 0, shanghai))
	if nightAuto != 0 || night != 1 || day != 1 || nightErr != dayErr {
		t.Fatalf("automatic at 23:30 %d; manual at 23:30 %d (%q), at 15:30 %d (%q)", nightAuto, night, nightErr, day, dayErr)
	}
}
