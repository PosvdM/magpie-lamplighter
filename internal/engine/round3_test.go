package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// round3At is a time on 2026-12-01 in Shanghai.
func round3At(hour, minute, second, nano int) time.Time {
	return time.Date(2026, 12, 1, hour, minute, second, nano, shanghai)
}

// A Codex window that runs until 15:00 and a 429 at the 12:00 slot that
// pauses the target: the query at 12:05 shows the same 15:00, the same
// window, which neither ends the pause nor ignites the target again.
func TestSameResetKeepsThePauseOfA429(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	h := standardHost(c)
	reset := round3At(15, 0, 0, 0)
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
	cfg := e.config()
	key := "codex:1:codex:main"
	requests := func() int {
		n := 0
		for _, req := range h.executed {
			if req.Account == "1" {
				n++
			}
		}
		return n
	}
	e.poll(ctx, cfg, c.t, "", false)
	c.t = round3At(12, 0, 3, 0)
	e.performDue(ctx, cfg)
	if requests() != 1 {
		t.Fatalf("not ignited at the slot: %+v", h.executed)
	}
	if ts := e.state.Target(key); ts.CircuitOpenUntilEpoch == 0 {
		t.Fatalf("429 did not pause: %+v", ts)
	}
	for _, now := range []time.Time{round3At(12, 5, 0, 0), round3At(12, 8, 0, 0)} {
		c.t = now
		e.poll(ctx, cfg, c.t, "", false)
		e.performDue(ctx, cfg)
	}
	if requests() != 1 {
		t.Fatalf("sent again within the pause: %d requests", requests())
	}
	if ts := e.state.Target(key); ts.CircuitOpenUntilEpoch == 0 || ts.RetryAtEpoch == 0 {
		t.Fatalf("the reading ended the pause: %+v", ts)
	}
}

// The time planned within a slot does not move earlier: a Claude window
// that resets at 12:05 with grace_seconds 60 is planned at 12:06; at
// 12:05:10 the full window that replaces the passed reset (renewElapsed)
// has no reset, and the request still waits for 12:06.
func TestRenewedWindowDoesNotPullThePlanEarlier(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, round3At(12, 5, 0, 0), 40))
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	cfg = e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if due := claudeNextDue(t, e); !due.Equal(round3At(12, 6, 0, 0)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = round3At(12, 5, 10, 0)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); !w.Reset.IsZero() || w.Remaining != 100 {
		t.Fatalf("window not renewed: %+v", w)
	}
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 0 {
		t.Fatalf("sent before the reset plus the grace: %+v", h.executed)
	}
	if due := claudeNextDue(t, e); !due.Equal(round3At(12, 6, 0, 0)) {
		t.Fatalf("next due after the renewal %v", due.In(shanghai))
	}
	c.t = round3At(12, 6, 0, 0)
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 1 {
		t.Fatalf("not sent at 12:06: %+v", h.executed)
	}
}

// The end of the window of a success at 07:09:59, plus grace_seconds,
// falls after 12:09, a minute before the end of the tolerance: the
// request goes out at the slot plus grace_seconds, not at 12:10:00, which
// a timer a moment late would miss.
func TestRequestIsNotPlannedAtTheEndOfTheTolerance(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(9, 0, 0, 0)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 3
	e.Configure(cfg, nil)
	e.poll(ctx, e.config(), c.t, "", false)
	e.state.Target("claude:3:claude:main").LastSuccessEpoch = float64(round3At(7, 9, 59, 0).Unix())
	if due := claudeNextDue(t, e); !due.Equal(round3At(12, 0, 3, 0)) {
		t.Fatalf("next due %v, want 12:00:03", due.In(shanghai))
	}
}

// No request goes out before the time planned, not even a moment before:
// at 12:04:59.8 the window that resets at 12:05 still runs.
func TestNoRequestBeforeTheTimePlanned(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, round3At(12, 5, 0, 0), 40))
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	c.t = round3At(12, 4, 59, 800000000)
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 0 {
		t.Fatalf("sent 200 ms early: %+v", h.executed)
	}
	c.t = round3At(12, 5, 0, 0)
	e.performDue(ctx, cfg)
	if claudeRequests(h) != 1 {
		t.Fatalf("not sent at 12:05: %+v", h.executed)
	}
}

// Each success is saved to state.json before the next target of the round
// is ignited: a crash while the second one confirms does not lose the
// first, which a restart within the slot would ignite again.
func TestEachSuccessIsSavedBeforeTheNextTarget(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	h := standardHost(c)
	var e *Engine
	var firstAccount string
	saved := -1.0
	h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
		if req.Account != "1" && req.Account != "2" {
			return host.ModelResponse{StatusCode: 200}, nil
		}
		if firstAccount == "" {
			firstAccount = req.Account
		} else if saved < 0 {
			state, _, err := e.stateFile.Load()
			if err != nil {
				t.Errorf("load: %v", err)
			}
			saved = 0
			if ts := state.Scheduler["codex:"+firstAccount+":codex:main"]; ts != nil {
				saved = ts.LastSuccessEpoch
			}
		}
		return host.ModelResponse{StatusCode: 200}, nil
	}
	e, _ = newTestEngine(t, h, c)
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if firstAccount == "" || saved < 0 {
		t.Fatalf("both Codex accounts not ignited: %+v", h.executed)
	}
	if ts := e.state.Target("codex:" + firstAccount + ":codex:main"); ts.LastSuccessEpoch == 0 {
		t.Fatalf("the first ignition did not succeed: %+v", ts)
	}
	if saved == 0 {
		t.Fatal("the first success was not in state.json while the second target was ignited")
	}
}

// Each target is taken afresh right before it is ignited: a reading
// applied while an earlier target was ignited, such as a used-up 7-day
// window or a reset within the tolerance of the slot, counts.
func TestEachTargetIsCheckedAfresh(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(g *GroupView)
	}{
		{"7-day window used up", func(g *GroupView) {
			for i := range g.Windows {
				if !quota.IsFiveHour(g.Windows[i].Window) {
					g.Windows[i].Remaining = 0
				}
			}
		}},
		{"reset within the tolerance", func(g *GroupView) {
			for i := range g.Windows {
				if quota.IsFiveHour(g.Windows[i].Window) {
					g.Windows[i].Reset = round3At(12, 6, 0, 0)
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := &clock{t: round3At(12, 0, 0, 0)}
			h := standardHost(c)
			var e *Engine
			var accounts []string
			h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
				if req.Account == "1" || req.Account == "2" {
					accounts = append(accounts, req.Account)
					if len(accounts) == 1 {
						other := "2"
						if req.Account == "2" {
							other = "1"
						}
						e.mu.Lock()
						tc.change(e.groups["codex:"+other+":codex:main"])
						e.mu.Unlock()
					}
				}
				return host.ModelResponse{StatusCode: 200}, nil
			}
			e, _ = newTestEngine(t, h, c)
			cfg := e.config()
			e.poll(ctx, cfg, c.t, "", false)
			e.performDue(ctx, cfg)
			if len(accounts) != 1 {
				t.Fatalf("the other account was ignited on its old reading: %v", accounts)
			}
		})
	}
}

// A hold longer than three days still gives the slot after it: the
// eighth transient failure that max_transient_failures 10 allows waits
// 656100 seconds, and the failure event and next_due name the first slot
// after it, not the next day's start_hour.
func TestLongRetryNamesTheSlotAfterIt(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 3, 0)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	cfg := e.config()
	cfg.Ignition.MaxTransientFailures = 10
	e.Configure(cfg, nil)
	cfg = e.config()
	e.poll(ctx, cfg, c.t, "", false)
	key := "claude:3:claude:main"
	e.state.Target(key).ConsecutiveFailures = 7
	h := e.host.(*fakeHost)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{}, errors.New("connection reset")
	}
	e.performDue(ctx, cfg)
	if ts := e.state.Target(key); ts.ConsecutiveFailures != 8 || ts.CircuitOpenUntilEpoch != 0 {
		t.Fatalf("target %+v", ts)
	}
	want := round3At(7, 0, 0, 0).AddDate(0, 0, 8)
	var ev Event
	for _, candidate := range e.Status().Events {
		if candidate.Kind == "ignite_failed" {
			ev = candidate
			break
		}
	}
	if at, _ := time.Parse(time.RFC3339, ev.Params["retry_at"]); !at.Equal(want) {
		t.Fatalf("event %+v, want retry_at %v", ev, want)
	}
	if due := claudeNextDue(t, e); !due.Equal(want) {
		t.Fatalf("next due %v, want %v", due.In(shanghai), want.In(shanghai))
	}
}

// The plan and the known reset of a target whose group is no longer
// loaded are dropped; those of a loaded one stay.
func TestPlansOfUnloadedTargetsAreDropped(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(11, 58, 0, 0)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, round3At(12, 5, 0, 0), 40))
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	gone := "claude:9:claude:main"
	e.state.Scheduler[gone] = &store.TargetState{LastSuccessEpoch: 1, KnownResetEpoch: 2, PlanSlotEpoch: 3, PlanDueEpoch: 4}
	e.refreshTargets(cfg)
	if ts := e.state.Scheduler[gone]; ts.KnownResetEpoch != 0 || ts.PlanSlotEpoch != 0 || ts.PlanDueEpoch != 0 || ts.LastSuccessEpoch != 1 {
		t.Fatalf("unloaded target %+v", ts)
	}
	if ts := e.state.Target("claude:3:claude:main"); ts.KnownResetEpoch == 0 || ts.PlanDueEpoch == 0 {
		t.Fatalf("loaded target %+v", ts)
	}
}

// The confirmation of a manual ignition that reads a card asking to sign
// in again changes nothing: the window shown, which reset at 12:05 while
// the request ran, is not renewed as full, written to the history or
// alerted on.
func TestManualConfirmationRenewsNothingOnABadCard(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, h, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, round3At(12, 5, 0, 0), 40))
	cfg := e.config()
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = e.config()
	cfg = e.config()
	e.poll(ctx, cfg, c.t, "", false)
	e.flushSamples(c.t, true)
	before := historyRecords(t, e, "3")
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		c.t = round3At(12, 5, 10, 0)
		h.kept = []host.KeptQuota{signInLapsed()}
		return host.ModelResponse{StatusCode: 200}, nil
	}
	_ = e.igniteTarget(ctx, cfg, claudeTarget(t, e), true)
	e.flushSamples(c.t, true)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 || !w.Reset.Equal(round3At(12, 5, 0, 0)) {
		t.Fatalf("the window was renewed: %+v", w)
	}
	if after := historyRecords(t, e, "3"); after != before {
		t.Fatalf("history %d points, was %d", after, before)
	}
	if got := messagesOf(sender, notify.KindRecovery); len(got) != 0 {
		t.Fatalf("recovery notifications %+v", got)
	}
}

// historyRecords is the number of history records of the account pin.
func historyRecords(t *testing.T, e *Engine, pin string) int {
	t.Helper()
	records, err := e.history.Query(e.now().Add(-24*time.Hour), e.now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range records {
		if r.Kind == "s" && strings.Contains(r.Group, ":"+pin+":") {
			n++
		}
	}
	return n
}

// agy's placeholder read at 16:27 (reset 21:27) before a success at
// 17:05 no longer tells a window that has not started, but its reset is
// still made up: the window shows without it, no reminder comes before
// it, and list_quotas does not know whether the window runs. The window
// that runs resets at 22:05.
func TestAgyPlaceholderBeforeTheLastSuccessStaysMadeUp(t *testing.T) {
	read := time.Date(2026, 12, 14, 16, 27, 6, 0, shanghai)
	c := &clock{t: read.Add(time.Minute)}
	h, e := agyHost(t, c)
	sender := &fakeSender{}
	e.alerts.Sender = sender
	cfg := e.config()
	cfg.Ignition.Enabled = false
	cfg.ResetReminder = config.WindowModes{FiveHour: config.ReminderAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = e.config()
	ctx := context.Background()
	setKept(h, agyFiveHour(read, 100, read.Add(quota.FiveHours)))
	e.pollKept(ctx)
	e.state.Target(agyGemini).LastSuccessEpoch = float64(time.Date(2026, 12, 14, 17, 5, 0, 0, shanghai).Unix())
	c.t = time.Date(2026, 12, 14, 20, 37, 0, 0, shanghai)
	e.pollKept(ctx)
	if got := messagesOf(sender, notify.KindReminder); len(got) != 0 {
		t.Fatalf("reminders %+v", got)
	}
	if w := statusWindow(e, "4", "gemini-5h"); !w.Reset.IsZero() {
		t.Fatalf("window %+v", w)
	}
	if v := agyView(t, e); v.Rolling || !v.Reset.IsZero() {
		t.Fatalf("target %+v", v)
	}
	result := listQuotas(t, e, c)
	raw, _ := json.Marshal(result)
	five := string(raw)
	i := strings.Index(five, `"window":"gemini-5h"`)
	if i < 0 {
		t.Fatalf("no 5-hour window: %s", raw)
	}
	five = five[i:]
	if j := strings.Index(five[1:], `"window":`); j >= 0 {
		five = five[:j+1]
	}
	if strings.Contains(five, `"started":false`) || strings.Contains(five, `"started":true`) {
		t.Fatalf("list_quotas tells whether the window runs: %s", five)
	}
}

// list_quotas reads one snapshot: a reading applied while it reads the
// history, which turns agy's window into a placeholder that has not
// started, does not pair the window it took (40%, running) with
// started:false.
func TestListQuotasReadsOneSnapshot(t *testing.T) {
	read := time.Date(2026, 12, 14, 16, 0, 0, 0, shanghai)
	c := &clock{t: read.Add(time.Minute)}
	h, e := agyHost(t, c)
	setKept(h, agyFiveHour(read, 40, read.Add(3*time.Hour)))
	e.pollKept(context.Background())
	listHistoryHook = func() {
		e.mu.Lock()
		if g := e.groups[agyGemini]; g != nil {
			g.placeholder, g.unstarted = true, true
		}
		e.mu.Unlock()
	}
	t.Cleanup(func() { listHistoryHook = nil })
	raw, _ := json.Marshal(listQuotas(t, e, c))
	five := string(raw)
	i := strings.Index(five, `"window":"gemini-5h"`)
	if i < 0 {
		t.Fatalf("no 5-hour window: %s", raw)
	}
	five = five[i:]
	if j := strings.Index(five[1:], `"window":`); j >= 0 {
		five = five[:j+1]
	}
	if !strings.Contains(five, `"remaining_percent":40`) || !strings.Contains(five, `"started":true`) {
		t.Fatalf("window %s", five)
	}
}
