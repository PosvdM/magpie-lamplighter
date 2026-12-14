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
