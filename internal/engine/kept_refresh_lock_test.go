package engine

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover the lock of the account of a scheduled
// refresh in progress (keptLocked), and the checks of the monitoring
// around it.

// signedOut is the refresh_stale answer of a refresh whose card has only
// an error: Magpie can no longer read the account.
func signedOut(pin string) (host.KeptQuota, bool, error) {
	return host.KeptQuota{Pin: pin, Unreadable: true, Reason: "signed out"}, true,
		&host.Error{Code: refreshStaleCode, Message: "读取失败：signed out"}
}

// claudeOff is cfg with the Claude monitoring switched off.
func claudeOff(cfg config.Config) config.Config {
	cfg.Providers = maps.Clone(cfg.Providers)
	claude := cfg.Providers["claude"]
	claude.Monitor = false
	cfg.Providers["claude"] = claude
	return cfg
}

// planChanges counts the plan change events of the engine.
func planChanges(e *Engine) int {
	n := 0
	for _, ev := range e.Status().Events {
		if ev.Kind == "plan_change" {
			n++
		}
	}
	return n
}

// While a scheduled refresh runs, no other read of Magpie's kept quotas
// applies a card of its account, or notes that it has none: the scheduled
// round and pollKept leave it as it was, and the other account takes its
// card. Here the refresh answers a new reading while the kept quotas
// still show the reading before it, and then no card of the account:
// the new reading is applied when the refresh returns, it counts as one
// that brought a new reading, and the kept quotas are not read again for
// it. Once the refresh has ended, the next read applies as usual.
func TestKeptRefreshLocksTheAccountUntilItEnds(t *testing.T) {
	var c *clock
	e, h, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	e.state.KeptRefreshFor("3").Failures = 2
	if !e.startKeptRefresh(ctx) || e.keptJob == nil || e.keptJob.cred.AuthIndex != "3" {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	before := statusWindow(e, "3", quota.WindowFiveHour)

	// The kept quotas still show the reading before the refresh, and
	// Magpie has read the other account.
	c.add(time.Minute)
	h.mu.Lock()
	old := h.kept[0]
	h.kept[1] = claudeCard("6", c.t, c.t.Add(time.Hour), 55)
	h.mu.Unlock()
	e.pollKept(ctx)
	if err := e.queryCredWith(ctx, cfg, e.creds["3"], true, nil, queryScheduled); err != nil {
		t.Fatalf("scheduled query of the locked account: %v", err)
	}
	// Then they have no card of the account.
	h.mu.Lock()
	h.kept = h.kept[1:]
	h.mu.Unlock()
	e.pollKept(ctx)
	if err := e.queryCredWith(ctx, cfg, e.creds["3"], true, nil, queryScheduled); err != nil {
		t.Fatalf("scheduled query of the locked account without a card: %v", err)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != before.Remaining || e.keptTroubleOf("3") != "" || claudeError(e) != "" {
		t.Fatalf("locked account: window %+v, trouble %q, error %q", w, e.keptTroubleOf("3"), claudeError(e))
	}
	if w := statusWindow(e, "6", quota.WindowFiveHour); w.Remaining != 55 {
		t.Fatalf("other account: window %+v", w)
	}

	reads := jh.reads.Load()
	keptFails(jh)
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent || out.err != nil {
		t.Fatalf("outcome %+v", out)
	}
	if got := jh.reads.Load(); got != reads {
		t.Fatalf("read the kept quotas %d times after a refresh that answered a card", got-reads)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 || claudeError(e) != "" {
		t.Fatalf("window %+v, error %q", w, claudeError(e))
	}
	if rec := e.state.KeptRefreshFor("3"); rec.Failures != 0 {
		t.Fatalf("record %+v", *rec)
	}

	// Unlocked: the reading before the refresh is older, and changes
	// nothing; a missing card and a newer reading apply as usual.
	jh.kept = nil
	h.mu.Lock()
	h.kept = []host.KeptQuota{old, h.kept[0]}
	h.mu.Unlock()
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 {
		t.Fatalf("after an older card: window %+v", w)
	}
	h.mu.Lock()
	h.kept = h.kept[1:]
	h.mu.Unlock()
	e.pollKept(ctx)
	if e.keptTroubleOf("3") != errNoKeptCard.Error() {
		t.Fatalf("after no card: trouble %q", e.keptTroubleOf("3"))
	}
	c.add(time.Minute)
	h.mu.Lock()
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 60), h.kept[0]}
	h.mu.Unlock()
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 60 || e.keptTroubleOf("3") != "" {
		t.Fatalf("after a newer card: window %+v, trouble %q", w, e.keptTroubleOf("3"))
	}
}

// A card with only an error that a scheduled refresh answered is applied
// when the refresh returns, also when Magpie showed the account recovered
// meanwhile, which the lock kept from being applied: the kept quotas
// are not read again for it, and the account ends with the refresh's
// card until the next read, which shows it recovered.
func TestKeptRefreshFailureIsAppliedAndTheNextReadRecovers(t *testing.T) {
	e, h, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return signedOut(pin)
	})
	ctx := context.Background()
	cfg := e.config()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	c.add(time.Minute)
	h.mu.Lock()
	h.kept[0] = claudeCard("3", c.t, c.t.Add(time.Hour), 70)
	h.mu.Unlock()
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 || e.keptTroubleOf("3") != "" {
		t.Fatalf("locked: window %+v, trouble %q", w, e.keptTroubleOf("3"))
	}
	reads := jh.reads.Load()
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent || out.err == nil {
		t.Fatalf("outcome %+v", out)
	}
	if jh.reads.Load() != reads {
		t.Fatal("read the kept quotas again")
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" || !strings.Contains(e.keptTroubleOf("3"), "signed out") {
		t.Fatalf("after the refresh: window %+v, trouble %q", w, e.keptTroubleOf("3"))
	}
	if rec := e.state.KeptRefreshFor("3"); rec.Failures != 1 {
		t.Fatalf("record %+v", *rec)
	}
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 || e.keptTroubleOf("3") != "" {
		t.Fatalf("after the next read: window %+v, trouble %q", w, e.keptTroubleOf("3"))
	}
}

// The plan of a scheduled refresh's account comes from one card: the
// plan of a card read while the refresh runs is not recorded, and the
// card the refresh answered changes the plan once.
func TestKeptRefreshPlanComesFromOneCard(t *testing.T) {
	var c *clock
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		k := claudeCard(pin, c.t, c.t.Add(time.Hour), 70)
		k.Plan = "pro"
		return k, true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	h.mu.Lock()
	h.kept[0].Plan = "max"
	h.mu.Unlock()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	if p := e.state.PlanFor("3").Plan; p != "max" {
		t.Fatalf("plan %q before the refresh", p)
	}
	changes := planChanges(e)
	serveAsk(t, e)
	r := <-e.keptJob.result
	// Magpie shows another plan meanwhile.
	h.mu.Lock()
	h.kept[0].Plan = "team"
	h.mu.Unlock()
	e.pollKept(ctx)
	if p := e.state.PlanFor("3").Plan; p != "max" || planChanges(e) != changes {
		t.Fatalf("locked: plan %q, %d plan changes", p, planChanges(e)-changes)
	}
	e.finishKeptJob(ctx, cfg, r)
	if p := e.state.PlanFor("3").Plan; p != "pro" || planChanges(e) != changes+1 {
		t.Fatalf("after the refresh: plan %q, %d plan changes", p, planChanges(e)-changes)
	}
}

// The monitoring switched off while the loop saves state.json before the
// refresh is sent keeps the refresh from being sent: the loop checks it
// again once the save is done, and takes the refresh back, on disk too.
func TestKeptRefreshSwitchedOffWhileSavingIsNotSent(t *testing.T) {
	var sent atomic.Int32
	e, _, _, _ := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		sent.Add(1)
		return host.KeptQuota{}, false, errors.New("sent")
	})
	ctx := context.Background()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	// prewriteKeptSent reads the clock before the save and right after
	// it: Configure switches the monitoring off as the save ends.
	clock, calls := e.now, 0
	off := claudeOff(e.config())
	e.now = func() time.Time {
		if calls++; calls == 2 {
			e.Configure(off, nil)
		}
		return clock()
	}
	out := e.serveKeptJob(ctx, e.config())
	e.now = clock
	if calls < 2 {
		t.Fatalf("the clock was read %d times", calls)
	}
	if out.sent || out.err != errRefreshAccountGone || sent.Load() != 0 {
		t.Fatalf("outcome %+v, sent %d", out, sent.Load())
	}
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []int64{e.state.KeptRefreshFor("3").Sent, e.state.KeptRefreshFor("3").Tried,
		state.KeptRefreshFor("3").Sent, state.KeptRefreshFor("3").Tried} {
		if r != 0 {
			t.Fatalf("record %+v, on disk %+v", *e.state.KeptRefreshFor("3"), *state.KeptRefreshFor("3"))
		}
	}
	if e.keptRoundRefreshed {
		t.Fatal("round refreshed")
	}
}

// The monitoring switched off while the loop reads the kept quotas again
// after a scheduled refresh that answered no card keeps the card read
// from being applied: the window and the plan stay, and no notification
// is sent. The refresh was sent, so it still takes the round's turn and
// counts as failed.
func TestKeptRefreshSwitchedOffWhileRereadingAppliesNothing(t *testing.T) {
	var c *clock
	e, _, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return host.KeptQuota{}, false, errors.New("Magpie failed")
	})
	ctx := context.Background()
	cfg := e.config()
	e.state.PlanFor("3").Plan = "max"
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	changes := planChanges(e)
	off := claudeOff(cfg)
	jh.kept = func(context.Context) ([]host.KeptQuota, error) {
		e.Configure(off, nil)
		k := claudeCard("3", c.t, c.t.Add(time.Hour), 70)
		k.Plan = "pro"
		return []host.KeptQuota{k}, nil
	}
	out := e.finishKeptJob(ctx, cfg, r)
	if !out.sent || out.err != errRefreshAccountGone {
		t.Fatalf("outcome %+v", out)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("window %+v", w)
	}
	if p := e.state.PlanFor("3").Plan; p != "max" || planChanges(e) != changes {
		t.Fatalf("plan %q, %d plan changes", p, planChanges(e)-changes)
	}
	if rec := e.state.KeptRefreshFor("3"); rec.Failures != 1 || !e.keptRoundRefreshed {
		t.Fatalf("record %+v, round refreshed %v", *rec, e.keptRoundRefreshed)
	}
}

// lockKept makes the account pin the account of a scheduled refresh in
// progress, without a goroutine: the test hands over the result.
func lockKept(e *Engine, pin string) *keptJob {
	e.mu.Lock()
	cred := e.creds[pin]
	e.mu.Unlock()
	record := e.keptRecord(pin)
	ctx, cancel := context.WithCancel(context.Background())
	job := &keptJob{stop: context.Background(), ctx: ctx, cancel: cancel,
		result: make(chan refreshResult, 1), asks: make(chan keptAsk),
		cred: cred, record: record, tried: record.Tried, previous: record.Sent, at: e.now().Unix(),
		before: e.keptAt[pin]}
	e.keptJob = job
	return job
}

// The confirmation of a Claude ignition takes the result of the
// scheduled refresh of the account while it waits (waitWithUsage), which
// unlocks the account: the new window Magpie read after the ignition is
// applied, and the ignition is confirmed. A refresh that does not return
// before the confirmation ends leaves the account locked, and the
// ignition unconfirmed.
func TestClaudeIgnitionConfirmationTakesTheKeptRefresh(t *testing.T) {
	old := confirmDelays
	confirmDelays = []time.Duration{50 * time.Millisecond, 50 * time.Millisecond}
	defer func() { confirmDelays = old }()
	for _, returns := range []bool{true, false} {
		name := "refresh returns"
		if !returns {
			name = "refresh does not return"
		}
		t.Run(name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
			h := claudeIgnitionHost(c, nil)
			ignited := false
			base := h.http
			h.http = func(req httpRequest) httpResponse {
				if req.URL == claudeKeptURL && ignited {
					// Magpie reads the new window after the request.
					c.add(time.Second)
					return httpResponse{StatusCode: 200, Body: []byte(`{"five_hour":{"utilization":1,"resets_at":"` + c.t.Add(5*time.Hour).UTC().Format(time.RFC3339) + `"}}`)}
				}
				return base(req)
			}
			e, _ := newTestEngine(t, h, c)
			ctx := context.Background()
			cfg := e.config()
			cfg.Providers["codex"] = config.Provider{Monitor: true}
			e.Configure(cfg, nil)
			e.poll(ctx, cfg, c.t, "", false)
			job := lockKept(e, "3")
			defer job.cancel()
			// The response has no quota headers; the refresh returns
			// once the ignition has been sent, without a card.
			h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
				ignited = true
				if returns {
					job.result <- refreshResult{sent: true}
				}
				return host.ModelResponse{StatusCode: 200, Header: http.Header{}}, nil
			}
			e.performDue(ctx, cfg)
			ts := e.state.Target("claude:3:claude:main")
			if len(h.executed) != 1 {
				t.Fatalf("%d ignitions", len(h.executed))
			}
			if !returns {
				if ts.LastSuccessEpoch != 0 || e.keptJob != job {
					t.Fatalf("target %+v, job %v", ts, e.keptJob)
				}
				return
			}
			if ts.LastSuccessEpoch == 0 || ts.ConsecutiveFailures != 0 || e.keptJob != nil {
				t.Fatalf("target %+v, job %v", ts, e.keptJob)
			}
		})
	}
}
