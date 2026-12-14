package engine

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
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

// An automatic request is admitted only from a slot to the end of its
// tolerance, 10 minutes after it, not between slots: the last slot keeps
// its tolerance after end_hour. Manual ignition is not bound to them.
func TestRequestsAreAdmittedOnlyWithinASlot(t *testing.T) {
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
		{time.Date(2026, 12, 1, 11, 59, 59, 800000000, shanghai), false},
		{time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai), true},
		{time.Date(2026, 12, 1, 12, 10, 1, 0, shanghai), false},
		{time.Date(2026, 12, 1, 15, 30, 0, 0, shanghai), false},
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

// An automatic request goes out only within the tolerance of a slot, read
// right before it is sent: a model list that takes the ignition past
// 12:10 sends nothing, records no failure and leaves the target for the
// next slot; so does a refused candidate, whose next one would go out
// after 12:10.
func TestRequestAfterTheToleranceIsNotSent(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 1, 12, 9, 59, 0, shanghai)

	c := &clock{t: start}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	h.listModels = func() ([]string, error) {
		c.add(3 * time.Second)
		return []string{"claude-haiku-4-5-20251001", "claude-3-5-haiku-20241022"}, nil
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("sent at 12:10:02: %+v", h.executed)
	}
	ts := e.state.Target("claude:3:claude:main")
	if ts.ConsecutiveFailures != 0 || ts.RetryAtEpoch != 0 {
		t.Fatalf("a request not sent is no failure: %+v", ts)
	}
	e.refreshTargets(cfg)
	if view, _ := statusTarget(e, "claude:3:claude:main"); !view.NextDue.Equal(time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)) {
		t.Fatalf("next due %v, want 17:00", view.NextDue.In(shanghai))
	}

	c = &clock{t: start}
	e, h, _ = newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	e.poll(ctx, cfg, c.t, "", false)
	h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
		c.add(2 * time.Second)
		return host.ModelResponse{}, errors.New("X-Magpie-Account: claude/3's plan doesn't list " + req.Model)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("the second candidate went out after 12:10: %+v", h.executed)
	}
	if ts := e.state.Target("claude:3:claude:main"); ts.ConsecutiveFailures != 0 || ts.RetryAtEpoch != 0 {
		t.Fatalf("a candidate not sent is no failure: %+v", ts)
	}
}

// The failure event names when the retry runs: a retry within the
// tolerance of the slot after its delay, one past it at the next slot
// (retry_at), as the schedule runs it.
func TestFailureEventNamesTheRetryThatRuns(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{}, errors.New("connection reset")
	}
	lastFailure := func() Event {
		t.Helper()
		for _, ev := range e.Status().Events {
			if ev.Kind == "ignite_failed" {
				return ev
			}
		}
		t.Fatal("no ignite_failed event")
		return Event{}
	}
	e.performDue(ctx, cfg)
	if ev := lastFailure(); ev.Params["retry_seconds"] != "300" || ev.Params["retry_at"] != "" {
		t.Fatalf("first failure %+v", ev)
	}
	c.t = time.Date(2026, 12, 1, 12, 5, 0, 0, shanghai)
	e.performDue(ctx, cfg)
	ev := lastFailure()
	want := time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)
	if at, _ := time.Parse(time.RFC3339, ev.Params["retry_at"]); !at.Equal(want) {
		t.Fatalf("second failure %+v, want retry_at 17:00", ev)
	}
	if !strings.Contains(ev.Message, "下一个点火时刻 12/01 17:00 重试") {
		t.Fatalf("message %q", ev.Message)
	}
	e.refreshTargets(cfg)
	if view, _ := statusTarget(e, "claude:3:claude:main"); !view.NextDue.Equal(want) {
		t.Fatalf("next due %v", view.NextDue.In(shanghai))
	}
}

// A Claude window renewed after its reset passed (renewElapsed) keeps the
// reset for ignition: reset 12:09:30 plus 60 seconds of grace falls after
// the 12:00 slot's tolerance, so the window is ignited at 17:00, not as
// one whose reset is unknown at 12:09:40.
func TestRenewedClaudeWindowKeepsTheGrace(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	reset := time.Date(2026, 12, 1, 12, 9, 30, 0, shanghai)
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, reset, 40))
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	c.t = time.Date(2026, 12, 1, 12, 9, 40, 0, shanghai)
	e.pollKept(ctx)
	if group := claudeTarget(t, e).group; true {
		w, _ := group.fiveHour()
		if !w.Reset.IsZero() || !w.Elapsed.Equal(reset) {
			t.Fatalf("window not renewed: %+v", w)
		}
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited at 12:09:40: %+v", h.executed)
	}
	e.refreshTargets(cfg)
	if view, _ := statusTarget(e, "claude:3:claude:main"); !view.NextDue.Equal(time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)) {
		t.Fatalf("next due %v, want 17:00", view.NextDue.In(shanghai))
	}

	// A reset within the tolerance with its grace is ignited after the
	// grace.
	c.t = time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)
	reset = time.Date(2026, 12, 1, 17, 2, 0, 0, shanghai)
	e, h, _ = newKeptClaudeEngine(t, c, claudeCard("3", c.t, reset, 40))
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	c.t = time.Date(2026, 12, 1, 17, 2, 10, 0, shanghai)
	e.pollKept(ctx)
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited within the grace: %+v", h.executed)
	}
	e.refreshTargets(cfg)
	if view, _ := statusTarget(e, "claude:3:claude:main"); !view.NextDue.Equal(reset.Add(time.Minute)) {
		t.Fatalf("next due %v, want 17:03", view.NextDue.In(shanghai))
	}
}

// A Codex window that resets within the tolerance of a slot is known as a
// rolling placeholder within it: the scheduled query at 12:05 is the first
// to show the placeholder, so the credential is queried again 30 seconds
// later (noteRollingCheck), which tells it, and the window is ignited at
// 12:05:30 instead of waiting for 17:00.
func TestCodexResetWithinTheToleranceIsIgnitedInTheSlot(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2026, 12, 1, 11, 58, 0, 0, shanghai)}
	h := standardHost(c)
	oldReset := time.Date(2026, 12, 1, 12, 5, 0, 0, shanghai)
	base := h.http
	h.http = func(req httpRequest) httpResponse {
		if req.URL != providers.CodexUsageURL || req.Headers.Get("Authorization") != "Bearer t1" {
			return base(req)
		}
		used, reset := 40, oldReset
		if !c.t.Before(oldReset) {
			// The window reset and has not started: its reset moves with
			// every reading.
			used, reset = 0, c.t.Add(5*time.Hour)
		}
		body := `{"rate_limit":{"primary_window":{"used_percent":` + strconv.Itoa(used) + `,"limit_window_seconds":18000,"reset_at":` +
			strconv.FormatInt(reset.Unix(), 10) + `},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`
		return httpResponse{StatusCode: 200, Body: []byte(body)}
	}
	e, _ := newTestEngine(t, h, c)
	cfg := e.config()
	key := "codex:1:codex:main"
	e.poll(ctx, cfg, c.t, "", false)

	c.t = oldReset
	e.poll(ctx, cfg, c.t, "", false)
	if e.state.Target(key).RollingReset {
		t.Fatal("one reading told a rolling placeholder")
	}
	if _, next := e.probes(c.t); !next.Equal(oldReset.Add(30 * time.Second)) {
		t.Fatalf("next probe %v, want 12:05:30", next.In(shanghai))
	}
	c.t = oldReset.Add(30 * time.Second)
	e.runProbes(ctx, cfg, c.t)
	if !e.state.Target(key).RollingReset {
		t.Fatal("the second reading did not tell the rolling placeholder")
	}
	e.refreshTargets(cfg)
	if view, _ := statusTarget(e, key); !view.NextDue.Equal(c.t) {
		t.Fatalf("next due %v, want 12:05:30", view.NextDue.In(shanghai))
	}
	// The check ran once: a fixed reset or the placeholder is known now.
	if due, _ := e.probes(c.t.Add(time.Minute)); len(due) != 0 {
		t.Fatalf("probes %+v", due)
	}
}
