package engine

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
)

// codexPauseEngine is a test engine whose Codex account 1 reports a
// 5-hour window resetting at *reset and answers every ignition with a 429.
// requests counts the ignitions of account 1.
func codexPauseEngine(t *testing.T, c *clock, reset *time.Time) (*Engine, func() int) {
	h := standardHost(c)
	base := h.http
	h.http = func(req httpRequest) httpResponse {
		if req.URL != providers.CodexUsageURL || req.Headers.Get("Authorization") != "Bearer t1" {
			return base(req)
		}
		body := `{"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":18000,"reset_at":` +
			strconv.FormatInt(reset.Unix(), 10) + `},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`
		return httpResponse{StatusCode: 200, Body: []byte(body)}
	}
	h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
		if req.Account == "1" {
			return host.ModelResponse{StatusCode: 429}, &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
		}
		return host.ModelResponse{StatusCode: 200}, nil
	}
	e, _ := newTestEngine(t, h, c)
	return e, func() int {
		n := 0
		for _, req := range h.executed {
			if req.Account == "1" {
				n++
			}
		}
		return n
	}
}

// A 429 at 12:00:03 pauses the Codex target until the next slot, and no
// reading ends the pause early: the reset 12:09:05 read again at 12:08:35,
// then the first placeholder of the idle window after it, 17:09:35, at
// 12:09:35, which the new-window rule took for a new window and ignited
// again within the slot. At 17:00 the pause is over and the target is
// tried again.
func TestNoReadingEndsThePauseOfA429(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	reset := round3At(12, 9, 5, 0)
	e, requests := codexPauseEngine(t, c, &reset)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 3
	e.Configure(cfg, nil)
	cfg = e.config()
	key := "codex:1:codex:main"
	e.poll(ctx, cfg, c.t, "", false)
	c.t = round3At(12, 0, 3, 0)
	e.performDue(ctx, cfg)
	if requests() != 1 {
		t.Fatalf("not ignited at the slot: %d", requests())
	}
	for _, step := range []struct {
		now, reset time.Time
	}{
		{round3At(12, 8, 35, 0), reset},
		{round3At(12, 9, 35, 0), round3At(17, 9, 35, 0)},
		{round3At(12, 9, 40, 0), round3At(17, 9, 40, 0)},
	} {
		c.t, reset = step.now, step.reset
		e.poll(ctx, cfg, c.t, "", false)
		e.performDue(ctx, cfg)
	}
	if requests() != 1 {
		t.Fatalf("sent again within the pause: %d requests", requests())
	}
	ts := e.state.Target(key)
	if until := epochTime(ts.CircuitOpenUntilEpoch); !until.Equal(round3At(17, 0, 0, 0)) || ts.ConsecutiveFailures != 1 {
		t.Fatalf("pause %v, target %+v", until.In(shanghai), ts)
	}
	c.t = round3At(17, 0, 3, 0)
	reset = round3At(22, 0, 0, 0)
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if requests() != 2 {
		t.Fatalf("not tried again at the next slot: %d requests", requests())
	}
}

// The first transient failure at 12:04:30 retries at 12:09:30, after
// 12:09, so the 12:00 slot is given up for the target: a wake at 12:09:31,
// with the retry over and the tolerance still running, sends nothing, and
// the target waits for 17:00.
func TestGivenUpSlotSendsNothingAfterTheRetry(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{}, errors.New("connection reset")
	}
	c.t = round3At(12, 4, 30, 0)
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 1 {
		t.Fatalf("not ignited at 12:04:30: %+v", h.executed)
	}
	c.t = round3At(12, 9, 31, 0)
	e.refreshTargets(cfg)
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 1 {
		t.Fatalf("sent within the slot given up: %+v", h.executed)
	}
	if due := claudeNextDue(t, e); !due.Equal(round3At(17, 0, 0, 0)) {
		t.Fatalf("next due %v, want 17:00", due.In(shanghai))
	}
}
