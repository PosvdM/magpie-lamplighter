package engine

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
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

// The plans of a target stay while its account is in Magpie's account
// list, even with no reading, as when the first query after a restart
// fails; they are dropped once the list no longer has the account, also
// when it has no account at all, and not before the list has been read.
func TestPlansGoOnlyWithTheAccount(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	h := standardHost(c)
	base := h.http
	h.http = func(req httpRequest) httpResponse {
		if req.URL == providers.CodexUsageURL && req.Headers.Get("Authorization") == "Bearer t1" {
			return httpResponse{StatusCode: 500}
		}
		return base(req)
	}
	e, _ := newTestEngine(t, h, c)
	cfg := e.config()
	key := "codex:1:codex:main"
	plan := func() *store.TargetState {
		return &store.TargetState{LastSuccessEpoch: 1, PlanSlotEpoch: float64(round3At(12, 0, 0, 0).Unix()), PlanDueEpoch: float64(round3At(12, 6, 0, 0).Unix()), ClosedSlotEpoch: 2}
	}
	e.state.Scheduler[key] = plan()
	e.state.Scheduler["claude:9:claude:main"] = plan()
	e.refreshTargets(cfg)
	if ts := e.state.Scheduler[key]; ts.PlanDueEpoch == 0 {
		t.Fatalf("dropped before the account list was read: %+v", ts)
	}
	e.poll(ctx, cfg, c.t, "", false)
	e.refreshTargets(cfg)
	if _, ok := e.group(key); ok {
		t.Fatal("the failed query gave the group a reading")
	}
	if ts := e.state.Scheduler[key]; ts.PlanDueEpoch == 0 || ts.PlanSlotEpoch == 0 || ts.ClosedSlotEpoch == 0 {
		t.Fatalf("plan of a listed account without a reading dropped: %+v", ts)
	}
	if ts := e.state.Scheduler["claude:9:claude:main"]; ts.PlanDueEpoch != 0 || ts.ClosedSlotEpoch != 0 || ts.LastSuccessEpoch != 1 {
		t.Fatalf("plan of an account not listed kept: %+v", ts)
	}
	// Magpie lists no account at all.
	h.mu.Lock()
	h.auths = nil
	h.mu.Unlock()
	e.poll(ctx, cfg, c.t, "", false)
	e.refreshTargets(cfg)
	for k, ts := range e.state.Scheduler {
		if ts.PlanDueEpoch != 0 || ts.PlanSlotEpoch != 0 || ts.ClosedSlotEpoch != 0 {
			t.Fatalf("%s kept its plan with no account listed: %+v", k, ts)
		}
	}
}

// While a scheduled refresh of the Claude account runs (keptJob), the
// confirmation of a manual ignition whose card asks to sign in again
// renews nothing: the 5-hour window that reset at 13:00 stays as it was,
// with no history and no recovery notification.
func TestManualConfirmationRenewsNothingWhileARefreshRuns(t *testing.T) {
	release := make(chan struct{})
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		<-release
		return host.KeptQuota{}, false, errors.New("refresh cut short")
	})
	ctx := context.Background()
	cfg := e.config()
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = e.config()
	cfg = e.config()
	sender := e.alerts.Sender.(*fakeSender)
	e.state.KeptRefreshFor("6").Tried = c.t.Unix()
	e.state.KeptRefreshFor("3").Tried = c.t.Add(-20 * time.Hour).Unix()
	if !e.startKeptRefresh(ctx) || e.keptJob == nil || e.keptJob.cred.AuthIndex != "3" {
		t.Fatal("no refresh of account 3 runs")
	}
	job := e.keptJob
	defer func() {
		close(release)
		<-job.result
	}()
	shown := statusWindow(e, "3", quota.WindowFiveHour)
	e.flushSamples(c.t, true)
	before := historyRecords(t, e, "3")
	c.t = shown.Reset.Add(10 * time.Second)
	h.mu.Lock()
	h.kept[0] = signInLapsed()
	h.mu.Unlock()
	if err := e.queryCred(ctx, cfg, e.creds["3"], false); err != nil {
		t.Logf("query: %v", err)
	}
	e.flushSamples(c.t, true)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != shown.Remaining || !w.Reset.Equal(shown.Reset) {
		t.Fatalf("the window was renewed: %+v, was %+v", w, shown)
	}
	if after := historyRecords(t, e, "3"); after != before {
		t.Fatalf("history %d records, was %d", after, before)
	}
	if got := messagesOf(sender, notify.KindRecovery); len(got) != 0 {
		t.Fatalf("recovery notifications %+v", got)
	}
}

// The windows of a reading and the marks of whether its 5-hour window has
// started are published together: a Status taken right after the windows
// of agy's real 40% window replace a placeholder (groupsAppliedHook)
// shows the window with its reset and started, not the placeholder's
// hidden reset and started:false.
func TestWindowsAndTheirStartArePublishedTogether(t *testing.T) {
	read := time.Date(2026, 12, 14, 16, 0, 0, 0, shanghai)
	c := &clock{t: read.Add(time.Minute)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyFiveHour(read, 100, read.Add(quota.FiveHours)))
	e.pollKept(ctx)
	if w := statusWindow(e, "4", "gemini-5h"); !w.Reset.IsZero() {
		t.Fatalf("placeholder shows its reset: %+v", w)
	}
	later := read.Add(10 * time.Minute)
	reset := later.Add(3 * time.Hour)
	c.t = later.Add(time.Minute)
	setKept(h, agyFiveHour(later, 40, reset))
	var mid WindowStatus
	var start [2]bool
	groupsAppliedHook = func() {
		mid = statusWindow(e, "4", "gemini-5h")
		start = e.Status().starts[agyGemini]
	}
	t.Cleanup(func() { groupsAppliedHook = nil })
	e.pollKept(ctx)
	if mid.Remaining != 40 || !mid.Reset.Equal(reset) {
		t.Fatalf("window in between %+v", mid)
	}
	// [known, rolling]: the start is known and the window runs.
	if start != [2]bool{true, false} {
		t.Fatalf("start in between %v, want started", start)
	}
}
