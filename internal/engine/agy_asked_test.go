package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// agyGemini is the key of the Gemini group of the agy-cli account "4".
const agyGemini = "antigravity:4:antigravity:gemini-models"

// agyHost serves only the agy-cli account "4", which Magpie reads only
// when asked, with the plan Google AI Pro in Magpie's account list. Its
// Gemini group is ignited, and the gateway answers every request.
func agyHost(t *testing.T, c *clock) (*fakeHost, *Engine) {
	t.Helper()
	h := standardHost(c)
	h.auths = []authEntry{h.auths[4]}
	h.auths[0].Plan = "Google AI Pro"
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{StatusCode: 200}, nil
	}
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	e.poll(context.Background(), e.config(), c.t, "", false)
	return h, e
}

// monitorAgy turns on monitoring and ignition of Antigravity.
func monitorAgy(e *Engine) {
	cfg := e.config()
	p := cfg.Provider("antigravity")
	p.Monitor, p.Ignite = true, true
	cfg.Providers["antigravity"] = p
	e.Configure(cfg, nil)
}

func agyTarget(t *testing.T, e *Engine) target {
	t.Helper()
	for _, candidate := range e.collectTargets(e.config()) {
		if candidate.group.Provider == "antigravity" {
			return candidate
		}
	}
	t.Fatal("missing Antigravity target")
	return target{}
}

// agyCard is Magpie's card of the agy-cli account "4" read at at: a Gemini
// 5-hour window that resets 3 hours later, and a 7-day window.
func agyCard(at time.Time, remaining float64) host.KeptQuota {
	return host.KeptQuota{Pin: "4", ReadAt: at, Plan: "Google AI Ultra", Groups: []quota.RawGroup{{Key: "antigravity:gemini-models", SourceLabel: "Gemini", Windows: []quota.Window{
		{ID: "gemini-5h", Label: quota.LabelFiveHour, Remaining: remaining, Reset: at.Add(3 * time.Hour), Period: quota.FiveHours},
		{ID: "gemini-weekly", Label: quota.LabelSevenDay, Remaining: 80, Reset: at.Add(72 * time.Hour), Period: quota.SevenDays},
	}}}}
}

// setKept sets Magpie's kept cards of h under its lock.
func setKept(h *fakeHost, cards ...host.KeptQuota) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kept = cards
}

func agyStatus(t *testing.T, e *Engine) AccountStatus {
	t.Helper()
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "4" {
			return a
		}
	}
	t.Fatal("missing the agy-cli account")
	return AccountStatus{}
}

// agySamples counts the history samples of the Gemini 5-hour window.
func agySamples(t *testing.T, e *Engine) int {
	t.Helper()
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == agyGemini && s.Window == "gemini-5h" {
			return len(s.Points)
		}
	}
	return 0
}

// agyView is the ignition status of the Gemini target.
func agyView(t *testing.T, e *Engine) TargetView {
	t.Helper()
	e.refreshTargets(e.config())
	for _, v := range e.Status().Targets {
		if v.Key == agyGemini {
			return v
		}
	}
	t.Fatal("missing the Gemini target")
	return TargetView{}
}

// listQuotas calls list_quotas on a running engine.
func listQuotas(t *testing.T, e *Engine, c *clock) map[string]any {
	t.Helper()
	e.refreshTargets(e.config())
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.mu.Unlock()
	result, err := NewMCPBackend(e).CallTool(context.Background(), "list_quotas", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	return result.(map[string]any)
}

// Magpie's kept reading of an agy-cli account is shown with the time Magpie
// read it, and goes to the history once per new reading. A card that says
// Magpie's last attempt to read the account failed still shows the reading
// it keeps, with the reason as the account's error. The plan comes from
// Magpie's account list.
func TestAgyShowsMagpiesReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	read := c.t.Add(-2 * time.Hour)
	setKept(h, agyCard(read, 40))
	e.pollKept(ctx)
	a := agyStatus(t, e)
	if !a.ReadWhenAsked || a.UsageWithheld || a.UsageNotRead || a.Error != "" || a.Plan != "Pro" || len(a.Groups) != 2 {
		t.Fatalf("status %+v", a)
	}
	w := statusWindow(e, "4", "gemini-5h")
	if w.Remaining != 40 || !w.ReadAt.Equal(read) || !w.Reset.Equal(read.Add(3*time.Hour)) || w.Kind != quota.KindFiveHour {
		t.Fatalf("window %+v", w)
	}
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("%d samples", n)
	}
	// The same reading again adds no sample.
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("%d samples after the same reading", n)
	}
	// list_quotas gives the reading with Magpie's reading time.
	found := false
	for _, g := range listQuotas(t, e, c)["groups"].([]*quotaGroupDTO) {
		if g.Provider != "antigravity" || g.Group != "Gemini" {
			continue
		}
		for _, dto := range g.Accounts[0].Windows {
			if dto.ID == "gemini-5h" {
				found = dto.ReadAt != nil && dto.Updated != nil && dto.Updated.ISO == dto.ReadAt.ISO && dto.AgeSeconds == int64(c.t.Sub(read).Seconds()) && dto.Remaining == 40
			}
		}
	}
	if !found {
		t.Fatal("list_quotas has no Gemini window with its reading time")
	}

	// A newer reading whose card says a later attempt failed: its windows
	// are shown, and the reason is the account's error.
	c.add(2 * time.Minute)
	failed := agyCard(c.t.Add(-time.Minute), 20)
	failed.Unreadable, failed.Reason = true, "agy's sign-in is due to be renewed."
	setKept(h, failed)
	e.pollKept(ctx)
	a = agyStatus(t, e)
	if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 20 || !strings.Contains(a.Error, "agy's sign-in is due to be renewed.") {
		t.Fatalf("after a failed reading: window %+v, error %q", w, a.Error)
	}
	if n := agySamples(t, e); n != 2 {
		t.Fatalf("%d samples after a new reading", n)
	}
}

// An agy-cli account Magpie has not read yet has no windows and no error:
// the page and list_quotas tell that Magpie has not read it. Its groups
// stay, so it is still ignited. A card without a reading removes the
// windows of an earlier one.
func TestAgyNotReadYet(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyCard(c.t.Add(-time.Hour), 40))
	e.pollKept(ctx)
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true, Plan: "Google AI Pro"})
	e.pollKept(ctx)
	a := agyStatus(t, e)
	if !a.UsageNotRead || !a.ReadWhenAsked || a.Error != "" || len(a.Groups) != 2 {
		t.Fatalf("status %+v", a)
	}
	for _, g := range a.Groups {
		if len(g.Windows) != 0 {
			t.Fatalf("group %s has windows %+v", g.Key, g.Windows)
		}
	}
	if v := agyView(t, e); !v.FromLastSuccess || v.NextDue.IsZero() {
		t.Fatalf("target %+v", v)
	}
	var row map[string]any
	for _, r := range listQuotas(t, e, c)["accounts_without_windows"].([]any) {
		if m := r.(map[string]any); m["provider"] == "antigravity" {
			row = m
		}
	}
	raw, _ := json.Marshal(row)
	if row == nil || row["usage_not_read"] != true || row["usage_note"] != notReadNote || row["next_ignition"] == nil || row["recent_error"] != "" || row["usage_withheld"] != nil {
		t.Fatalf("Antigravity row %s", raw)
	}
	if !strings.Contains(notReadNote, "neither 0% nor 100%") {
		t.Fatalf("note %q", notReadNote)
	}
	// A reading ends it.
	setKept(h, agyCard(c.t, 70))
	e.pollKept(ctx)
	if a := agyStatus(t, e); a.UsageNotRead || statusWindow(e, "4", "gemini-5h").Remaining != 70 {
		t.Fatalf("after a reading: %+v", a)
	}
}

// Lamplighter asks Magpie to read an agy-cli account only for a refresh of
// that account on the page: not in a scheduled round, a probe, a scheduled
// kept refresh, a refresh of all accounts or of the page view, nor with
// refresh_quotas, which skips it with its reason without a command. Two
// refreshes of the account are at least keptSendGap apart, also across a
// restart.
func TestAgyIsReadOnlyWhenTheUserRefreshesItOnThePage(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true})
	h.onRefresh = func(pin string) { setKept(h, agyCard(c.t, 50)) }
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.poll(ctx, e.config(), c.t, "4", false)
	e.poll(ctx, e.config(), c.t, "", true)
	e.pollKept(ctx)
	if e.startKeptRefresh(ctx) {
		t.Fatal("a scheduled refresh started")
	}
	if err := manualRefresh(e, ""); err != nil {
		t.Fatalf("refresh of all: %v", err)
	}
	view := command{kind: "refresh_view", arg: "4", reply: make(chan commandReply, 1)}
	e.runCommand(ctx, view)
	if err := (<-view.reply).err; err != nil {
		t.Fatalf("refresh of the page view: %v", err)
	}
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	go func() {
		cmd := <-e.cmdCh
		if cmd.kind != "refresh_tool" {
			panic("refresh_quotas sent " + cmd.kind)
		}
		e.runCommand(context.Background(), cmd)
	}()
	b := NewMCPBackend(e)
	all, err := b.refresh(ctx, map[string]string{})
	if err != nil || all.(map[string]any)["ok"] != true {
		t.Fatalf("refresh_quotas = %#v, %v", all, err)
	}
	skipped, _ := all.(map[string]any)["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["reason"] != askedSkipNote {
		t.Fatalf("refresh_quotas skipped %#v", all)
	}
	// Asked alone, it is skipped at once, without a command or the limit.
	label := accountLabels(e.Status().Accounts)[0]
	b.nextRefresh = time.Time{}
	one, err := b.refresh(ctx, map[string]string{"account": label})
	if err != nil || one.(map[string]any)["ok"] != true || len(one.(map[string]any)["skipped"].([]any)) != 1 || !b.nextRefresh.IsZero() {
		t.Fatalf("refresh_quotas of the agy-cli account = %#v, %v", one, err)
	}
	if one.(map[string]any)["skipped"].([]any)[0].(map[string]any)["reason"] != askedSkipNote {
		t.Fatalf("reason %#v", one)
	}
	if len(h.refreshed) != 0 {
		t.Fatalf("Magpie was asked to read the agy-cli account: %v", h.refreshed)
	}

	// The refresh of the account on the page reads it.
	if err := manualRefresh(e, "4"); err != nil {
		t.Fatalf("refresh of the account: %v", err)
	}
	if len(h.refreshed) != 1 || h.refreshed[0] != "4" || statusWindow(e, "4", "gemini-5h").Remaining != 50 {
		t.Fatalf("refreshed %v, window %+v", h.refreshed, statusWindow(e, "4", "gemini-5h"))
	}
	c.add(keptSendGap - time.Minute)
	if err := manualRefresh(e, "4"); err == nil || !strings.Contains(err.Error(), errRefreshLimitedReason) || len(h.refreshed) != 1 {
		t.Fatalf("within the gap: %v, refreshed %v", err, h.refreshed)
	}
	// After a restart, the gap still holds.
	e, _ = newTestEngineIn(t, h, c, e.defaultDataDir)
	monitorAgy(e)
	e.poll(ctx, e.config(), c.t, "", false)
	if err := manualRefresh(e, "4"); err == nil || !strings.Contains(err.Error(), errRefreshLimitedReason) || len(h.refreshed) != 1 {
		t.Fatalf("after a restart: %v, refreshed %v", err, h.refreshed)
	}
	c.add(time.Minute)
	if err := manualRefresh(e, "4"); err != nil || len(h.refreshed) != 2 {
		t.Fatalf("after the gap: %v, refreshed %v", err, h.refreshed)
	}
}

// With a reading of its 5-hour window, an agy-cli target is ignited at
// the window's reset plus grace_seconds. After the ignition, the reading
// is older than the window it started, and the target is ignited 5 hours
// after the success, until a newer reading tells otherwise: a full window
// without a reset read after the success is ignited at once.
func TestAgyIgnitionFollowsTheReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	grace := time.Duration(cfg.Ignition.GraceSeconds) * time.Second
	card := agyCard(c.t.Add(-time.Hour), 40)
	reset := card.Groups[0].Windows[0].Reset
	setKept(h, card)
	e.pollKept(ctx)
	if v := agyView(t, e); v.FromLastSuccess || v.UsageWithheld || !v.Reset.Equal(reset) || v.Rolling || !v.NextDue.Equal(reset.Add(grace).UTC()) {
		t.Fatalf("with a reading: %+v", v)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited before the reset: %+v", h.executed)
	}
	c.t = reset.Add(grace)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 || !epochTime(e.state.Target(agyGemini).LastSuccessEpoch).Equal(c.t) || len(h.refreshed) != 0 {
		t.Fatalf("at the reset: %d requests, %+v, refreshed %v", len(h.executed), e.state.Target(agyGemini), h.refreshed)
	}
	success := c.t
	if v := agyView(t, e); !v.FromLastSuccess || !v.Reset.IsZero() || !v.NextDue.Equal(success.Add(quota.FiveHours+grace).UTC()) {
		t.Fatalf("after the ignition: %+v", v)
	}
	c.add(time.Hour)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited again within 5 hours: %d requests", len(h.executed))
	}
	// Magpie reads the window full and without a reset after the success.
	idle := agyCard(c.t.Add(-time.Minute), 100)
	idle.Groups[0].Windows[0].Reset = time.Time{}
	setKept(h, idle)
	e.pollKept(ctx)
	if v := agyView(t, e); v.FromLastSuccess || !v.Reset.IsZero() || v.NextDue.After(c.t.Add(time.Hour)) {
		t.Fatalf("with a full window read after the success: %+v", v)
	}
	if ts := e.state.Target(agyGemini); ts.RollingReset || ts.ResetObservation != nil {
		t.Fatalf("a reading was observed: %+v", ts)
	}
}

// Without a reading of its window, an agy-cli target is ignited at once
// when it has never been, then 5 hours after its last success. A request
// the gateway answered is a success, recorded at once, with no
// confirmation and no refresh.
func TestAgyIgnitionIsDueFiveHoursAfterItsLastSuccess(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	grace := time.Duration(cfg.Ignition.GraceSeconds) * time.Second
	if v := agyView(t, e); !v.FromLastSuccess || v.UsageWithheld || !v.Reset.IsZero() || v.Rolling || !v.NextDue.Equal(c.t.UTC()) {
		t.Fatalf("before the first ignition: %+v", v)
	}

	e.performDue(ctx, cfg)
	if len(h.executed) != 1 || h.executed[0].Account != "4" {
		t.Fatalf("want one ignition of the agy-cli account, got %+v", h.executed)
	}
	ts := e.state.Target(agyGemini)
	if !epochTime(ts.LastSuccessEpoch).Equal(c.t) || ts.ConsecutiveFailures != 0 || ts.LastError != "" {
		t.Fatalf("target state %+v", ts)
	}
	ignited := eventsOf(e, "ignite")
	if len(ignited) != 1 || ignited[0].Params["reset"] != "" || strings.Contains(ignited[0].Message, "下次重置") || len(eventsOf(e, "ignite_failed")) != 0 {
		t.Fatalf("events %+v", e.Status().Events)
	}
	if len(h.refreshed) != 0 {
		t.Fatalf("refreshed %v", h.refreshed)
	}
	first := c.t
	if v := agyView(t, e); !v.NextDue.Equal(first.Add(quota.FiveHours+grace).UTC()) || !v.Reset.IsZero() {
		t.Fatalf("after the ignition: %+v", v)
	}

	c.add(quota.FiveHours - time.Minute)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited again within 5 hours: %d requests", len(h.executed))
	}
	c.t = first.Add(quota.FiveHours + grace)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 || !epochTime(e.state.Target(agyGemini).LastSuccessEpoch).Equal(c.t) {
		t.Fatalf("5 hours after the last success: %d requests, %+v", len(h.executed), e.state.Target(agyGemini))
	}
	// A manual ignition is recorded at once too.
	if err := e.igniteTarget(ctx, cfg, agyTarget(t, e), true); err != nil {
		t.Fatalf("manual ignition: %v", err)
	}
	if len(eventsOf(e, "ignite_manual")) != 1 {
		t.Fatalf("events %+v", e.Status().Events)
	}
}

// Automatic ignition of an agy-cli account does not wait for Magpie while
// Magpie's card says that its last attempt to read the account failed, as
// that of a Claude account would.
func TestAgyIgnitionDoesNotWaitForAFailedReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	failed := host.KeptQuota{Pin: "4", Unreadable: true, Reason: "agy isn't signed in to this account"}
	setKept(h, failed)
	e.pollKept(context.Background())
	if v := agyView(t, e); v.Held != "" || !v.FromLastSuccess || !v.NextDue.Equal(c.t.UTC()) {
		t.Fatalf("target %+v", v)
	}
	if a := agyStatus(t, e); !strings.Contains(a.Error, "agy isn't signed in to this account") || a.UsageNotRead {
		t.Fatalf("status %+v", a)
	}
	e.performDue(context.Background(), e.config())
	if len(h.executed) != 1 {
		t.Fatalf("%d requests", len(h.executed))
	}
}

// Google's 403 that disables the account still ends ignition of an agy-cli
// account until its sign-in changes.
func TestAgySuspensionIsStillFound(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) { return host.ModelResponse{}, tosError }
	ctx := context.Background()
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 || e.credentialProblem("4") != failure.ReasonSuspended || !e.credentialBlocked("4") {
		t.Fatalf("executed %d, credential %+v", len(h.executed), e.state.Credentials["4"])
	}
	if ts := e.state.Target(agyGemini); ts.LastSuccessEpoch != 0 || len(eventsOf(e, "ignite")) != 0 {
		t.Fatalf("a rejected request was recorded as a success: %+v", ts)
	}
	c.add(6 * time.Hour)
	e.poll(ctx, e.config(), c.t, "", false)
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 {
		t.Fatalf("ignited a disabled account: %d requests", len(h.executed))
	}
}

// After an update, the ignition state of an agy-cli target forgets what
// Magpie's readings left: a rolling placeholder would ignite it every
// round.
func TestAgyForgetsTheWindowOfOldReadings(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) { return host.ModelResponse{StatusCode: 200}, nil }
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	seen := float64(c.t.Add(-time.Hour).Unix())
	ts := e.state.Target(agyGemini)
	ts.RollingReset, ts.ResetObservation = true, &store.Observation{SeenEpoch: seen, ResetEpoch: &seen}
	ts.LastSuccessEpoch = float64(c.t.Add(-time.Hour).Unix())
	e.poll(context.Background(), e.config(), c.t, "", false)
	if ts := e.state.Target(agyGemini); ts.RollingReset || ts.ResetObservation != nil {
		t.Fatalf("target state %+v", ts)
	}
	e.performDue(context.Background(), e.config())
	for _, req := range h.executed {
		if req.Account == "4" {
			t.Fatal("ignited within 5 hours of the last success")
		}
	}
}

// withheldGroup is a quota group of an account of Magpie's withdrawn
// antigravity plugin, whose usage Magpie withholds.
const withheldGroup = "antigravity:antigravity/0123456789abcdef:antigravity:claude-and-gpt-models"

// The history returns the samples of agy-cli accounts, those of earlier
// readings included, and leaves out those of accounts whose usage Magpie
// withholds, so the chart has no rows of them. Their ignition events stay.
func TestHistoryKeepsAgySamples(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.kept = []host.KeptQuota{agyCard(c.t.Add(-time.Hour), 40)}
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	e.poll(context.Background(), e.config(), c.t, "", false)
	at := c.t.Add(-2 * time.Hour).Unix()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: at, Group: agyGemini, Window: "gemini-5h", Remaining: 40},
		store.Record{Kind: "s", Time: at, Group: withheldGroup, Window: "3p-5h", Remaining: 70},
		store.Record{Kind: "s", Time: at, Group: "codex:1:codex:main", Window: quota.WindowFiveHour, Remaining: 60},
		store.Record{Kind: "e", Time: at, Group: withheldGroup, Event: "ignite", Label: "Claude / GPT", Level: "info"},
	); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"", "5h"} {
		resp, err := e.History(24*time.Hour, kind)
		if err != nil {
			t.Fatal(err)
		}
		codex, agy := false, false
		for _, s := range resp.Series {
			if s.Group == withheldGroup {
				t.Fatalf("%q series of a withheld account %+v", kind, s)
			}
			codex = codex || s.Group == "codex:1:codex:main" && s.Window == quota.WindowFiveHour
			agy = agy || s.Group == agyGemini && s.Window == "gemini-5h"
		}
		if !codex || !agy {
			t.Fatalf("%q series %+v", kind, resp.Series)
		}
		ignited := false
		for _, ev := range resp.Events {
			ignited = ignited || ev.Group == withheldGroup && ev.Kind == "ignite"
		}
		if !ignited {
			t.Fatalf("%q events %+v", kind, resp.Events)
		}
	}
}

// An agy-cli target waits for 5 hours plus grace_seconds after its last
// success even when the engine checks only after the 5 hours, and is not
// ignited at the end of the daily hours when its grace ends after them.
func TestAgyIgnitionKeepsGraceAndCutoff(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	cfg = e.config()
	ctx := context.Background()
	nextDue := func() time.Time { return agyView(t, e).NextDue }
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("first ignition: %d requests", len(h.executed))
	}
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 11, 29, hour, minute, second, 0, shanghai)
	}
	// Checked 10 seconds after the 5 hours, within the grace.
	c.t = at(15, 0, 10)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited within the grace: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(at(15, 1, 0)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = at(15, 1, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("after the grace: %d requests", len(h.executed))
	}
	// A success at 17:29:30 ends its window at 22:29:30, and the grace at
	// 22:30:30, after the daily hours end at 22:30.
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 29, 30).Unix())
	c.t = at(22, 30, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("ignited at the end of the daily hours: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(time.Date(2026, 11, 30, 7, 0, 0, 0, shanghai)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
}

// A manual refresh of every account that runs out of time before the
// agy-cli account gives it no error: the refresh does not read it again.
// Neither the card nor list_quotas reports a failed query of it.
func TestManualRefreshOutOfTimeLeavesAgyWithoutError(t *testing.T) {
	shortManualBudget(t, 600*time.Millisecond, 200*time.Millisecond)
	e, h, _, c := newRenewEngine(t)
	monitorAgy(e)
	e.host = &slowHost{fakeHost: h, expired: map[string]bool{"1": true, "2": true, "3": true}}
	if err := manualRefresh(e, ""); err != nil {
		t.Fatal(err)
	}
	timedOut := false
	for _, a := range e.Status().Accounts {
		timedOut = timedOut || a.AuthIndex == "3" && strings.Contains(a.Error, "超过手动刷新的时限")
	}
	if !timedOut {
		t.Fatalf("the refresh did not run out of time: %+v", e.Status().Accounts)
	}
	if a := agyStatus(t, e); a.Error != "" {
		t.Fatalf("agy-cli account error %q", a.Error)
	}
	e.host = h
	found := false
	for _, r := range listQuotas(t, e, c)["accounts_without_windows"].([]any) {
		if m := r.(map[string]any); m["provider"] == "antigravity" {
			found = true
			if m["recent_error"] != "" {
				t.Fatalf("Antigravity row %+v", m)
			}
		}
	}
	if !found {
		t.Fatal("no Antigravity row")
	}
}

// The samples of accounts whose usage Magpie withholds are dropped while
// the history files are scanned: however many old ones there are, they do
// not fill the bucket limit of a long MCP history query, which still
// returns the others.
func TestLongHistoryIsNotFilledByWithheldSamples(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	// 25 windows of hourly samples over 35 days are 21,000 buckets of an
	// hour, more than the 20,000 of store.History.QuerySampled.
	var records []store.Record
	start := c.t.Add(-35 * 24 * time.Hour)
	for hour := 0; hour < 35*24; hour++ {
		at := start.Add(time.Duration(hour) * time.Hour).Unix()
		for w := 0; w < 25; w++ {
			records = append(records, store.Record{Kind: "s", Time: at, Group: withheldGroup, Window: fmt.Sprintf("old-%d", w), Remaining: 50})
		}
	}
	records = append(records, store.Record{Kind: "s", Time: c.t.Add(-time.Hour).Unix(), Group: "codex:1:codex:main", Window: quota.WindowFiveHour, Remaining: 60})
	if err := e.history.Append(records...); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []func(store.Record) bool{nil, func(store.Record) bool { return true }} {
		resp, err := e.mcpHistoryRange(ctx, "36d", "", accept)
		if err != nil {
			t.Fatalf("history: %v", err)
		}
		codex := false
		for _, s := range resp.Series {
			if s.Group == withheldGroup {
				t.Fatalf("series of a withheld account %+v", s.Group)
			}
			codex = codex || s.Group == "codex:1:codex:main"
		}
		if !codex {
			t.Fatalf("series %+v", resp.Series)
		}
	}
	resp, err := e.HistoryRange(ctx, "36d", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == withheldGroup {
			t.Fatalf("page series of a withheld account %+v", s.Group)
		}
	}
}

// refresh_quotas lists the accounts it skipped from the status after the
// refresh: called before the first round, it still lists the agy-cli
// account, and an account switched off meanwhile is not listed.
func TestRefreshQuotasSkipsAgyByTheAccountsAfterTheRefresh(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	if n := len(e.Status().Accounts); n != 0 {
		t.Fatalf("%d accounts before the first round", n)
	}
	b := NewMCPBackend(e)
	refresh := func() map[string]any {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			cmd := <-e.cmdCh
			e.runCommand(context.Background(), cmd)
		}()
		out, err := b.refresh(context.Background(), map[string]string{})
		if err != nil || out.(map[string]any)["ok"] != true {
			t.Fatalf("refresh_quotas = %#v, %v", out, err)
		}
		<-done
		return out.(map[string]any)
	}
	out := refresh()
	skipped, _ := out["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["reason"] != askedSkipNote {
		t.Fatalf("before the first round: %#v", out)
	}
	for _, pin := range h.refreshed {
		if pin == "4" {
			t.Fatalf("refreshed %v", h.refreshed)
		}
	}
	// Switched off in Magpie before the next refresh.
	h.auths[4].Disabled = true
	c.add(2 * time.Minute)
	if out := refresh(); out["skipped"] != nil {
		t.Fatalf("an account switched off is listed: %#v", out)
	}
}

// No provider Lamplighter loads accounts of is withheld: the settings
// offer "Quota groups shown" for Antigravity too. The withdrawn
// antigravity plugin shares Antigravity's ID, but its accounts are not
// loaded.
func TestProviderInfoMarksUsageWithheld(t *testing.T) {
	for _, info := range providerInfos() {
		if info.UsageWithheld {
			t.Errorf("%s: usage_withheld", info.ID)
		}
	}
}

// After ignition found the agy-cli account's credential rejected, a new
// reading of Magpie's, with or without a failure, does not resume
// automatic ignition: Magpie may read the account with agy's sign-in that
// ignition keeps failing with. Only a new sign-in does.
func TestAgyNewReadingDoesNotEndARejectedCredential(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{StatusCode: 401}, rejected401
	}
	e.performDue(ctx, e.config())
	if !e.credentialBlocked("4") || len(h.executed) != 1 {
		t.Fatalf("executed %d, credential %+v", len(h.executed), e.state.Credentials["4"])
	}
	c.add(10 * time.Minute)
	setKept(h, agyCard(c.t.Add(-time.Minute), 100))
	e.pollKept(ctx)
	if !e.credentialBlocked("4") {
		t.Fatalf("a new reading resumed ignition: %+v", e.state.Credentials["4"])
	}
	c.add(10 * time.Minute)
	failed := agyCard(c.t.Add(-time.Minute), 100)
	failed.Unreadable, failed.Reason = true, "agy's sign-in is due to be renewed."
	setKept(h, failed)
	e.pollKept(ctx)
	e.poll(ctx, e.config(), c.t, "", false)
	e.performDue(ctx, e.config())
	if !e.credentialBlocked("4") || len(h.executed) != 1 {
		t.Fatalf("a new failed reading resumed ignition: executed %d, %+v", len(h.executed), e.state.Credentials["4"])
	}
	h.files["4"] = `{"access_token":"t4b","refresh_token":"r4b"}`
	c.add(10 * time.Minute)
	e.poll(ctx, e.config(), c.t, "", false)
	if e.credentialBlocked("4") {
		t.Fatalf("a new sign-in: %+v", e.state.Credentials["4"])
	}
}

// A 5-hour window whose reset passes without a new reading of Magpie's is
// renewed as full, and is ignited at that reset plus grace_seconds within
// the daily hours, as before the renewal: a renewal between the reset and
// the end of the grace neither skips the grace nor ignites after the end
// of the daily hours. The renewed window keeps the time Magpie read the
// window, which the page and list_quotas show.
func TestAgyRenewedWindowKeepsGraceCutoffAndReadingTime(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 20, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	ctx := context.Background()
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, shanghai)
	}
	read := at(19, 30, 0)
	card := agyCard(read, 40)
	card.Groups[0].Windows[0].Reset = at(22, 29, 30)
	setKept(h, card)
	e.pollKept(ctx)
	// The engine ignited the target before the reading, so the reading's
	// window is the one it started.
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 29, 30).Unix())
	if v := agyView(t, e); !v.NextDue.Equal(time.Date(2026, 12, 15, 7, 0, 0, 0, shanghai)) || v.FromLastSuccess {
		t.Fatalf("before the reset: %+v", v)
	}
	c.t = at(22, 29, 40)
	e.pollKept(ctx)
	w := statusWindow(e, "4", "gemini-5h")
	if w.Remaining != 100 || !w.Reset.IsZero() || !w.ReadAt.Equal(read) {
		t.Fatalf("renewed window %+v", w)
	}
	if weekly := statusWindow(e, "4", "gemini-weekly"); !weekly.ReadAt.Equal(read) {
		t.Fatalf("weekly window %+v", weekly)
	}
	if v := agyView(t, e); v.FromLastSuccess || !v.NextDue.Equal(time.Date(2026, 12, 15, 7, 0, 0, 0, shanghai)) {
		t.Fatalf("after the renewal: %+v", v)
	}
	for _, now := range []time.Time{at(22, 29, 40), at(22, 30, 0), at(22, 30, 30), at(22, 59, 0)} {
		c.t = now
		e.performDue(ctx, e.config())
	}
	if len(h.executed) != 0 {
		t.Fatalf("ignited after the end of the daily hours: %+v", h.executed)
	}
	found := false
	for _, g := range listQuotas(t, e, c)["groups"].([]*quotaGroupDTO) {
		for _, a := range g.Accounts {
			for _, dto := range a.Windows {
				if g.Provider == "antigravity" && dto.ID == "gemini-5h" {
					found = dto.ReadAt != nil && dto.AgeSeconds == int64(c.t.Sub(read).Seconds()) && dto.Stale
				}
			}
		}
	}
	if !found {
		t.Fatal("list_quotas does not give the renewed window with Magpie's reading time")
	}
	// The next morning, the target is ignited at the start of the hours.
	c.t = time.Date(2026, 12, 15, 7, 0, 0, 0, shanghai)
	e.pollKept(ctx)
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 {
		t.Fatalf("%d requests in the morning", len(h.executed))
	}
}

// Within the grace after a reset, the renewed window waits for the grace.
func TestAgyRenewedWindowWaitsForTheGrace(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	ctx := context.Background()
	reset := time.Date(2026, 12, 14, 14, 0, 0, 0, shanghai)
	card := agyCard(c.t, 40)
	card.Groups[0].Windows[0].Reset = reset
	setKept(h, card)
	e.pollKept(ctx)
	e.state.Target(agyGemini).LastSuccessEpoch = float64(reset.Add(-quota.FiveHours).Unix())
	c.t = reset.Add(10 * time.Second)
	e.pollKept(ctx)
	e.performDue(ctx, e.config())
	if len(h.executed) != 0 || !agyView(t, e).NextDue.Equal(reset.Add(time.Minute).UTC()) {
		t.Fatalf("within the grace: %d requests, %+v", len(h.executed), agyView(t, e))
	}
	c.t = reset.Add(time.Minute)
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 {
		t.Fatalf("after the grace: %d requests", len(h.executed))
	}
}

// When Magpie's list of kept quotas leaves out the card of an agy-cli
// account, as package magpie does with a card it cannot read, the account
// keeps its windows and shows the problem: it is not taken for an account
// Magpie has not read.
func TestAgyCardLeftOutIsNoAccountNotRead(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyCard(c.t.Add(-time.Hour), 40))
	e.pollKept(ctx)
	setKept(h)
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	a := agyStatus(t, e)
	if a.UsageNotRead || !strings.Contains(a.Error, "Magpie 没有这个账号的额度记录") || statusWindow(e, "4", "gemini-5h").Remaining != 40 {
		t.Fatalf("status %+v", a)
	}
}

// A restart does not write Magpie's same reading again to the history,
// nor the window renewed from it.
func TestAgyRestartWritesNoSampleOfTheSameReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyCard(c.t.Add(-time.Hour), 40))
	e.pollKept(ctx)
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("%d samples", n)
	}
	restart := func() {
		t.Helper()
		e.saveState()
		c.add(10 * time.Minute)
		e, _ = newTestEngineIn(t, h, c, e.defaultDataDir)
		monitorAgy(e)
		e.poll(ctx, e.config(), c.t, "", false)
		e.pollKept(ctx)
	}
	restart()
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("%d samples after a restart", n)
	}
	// The reset passes: the renewed window is a sample, once.
	c.add(2 * time.Hour)
	e.pollKept(ctx)
	if n := agySamples(t, e); n != 2 || statusWindow(e, "4", "gemini-5h").Remaining != 100 {
		t.Fatalf("%d samples after the reset", n)
	}
	restart()
	if n := agySamples(t, e); n != 2 || statusWindow(e, "4", "gemini-5h").Remaining != 100 {
		t.Fatalf("%d samples after another restart, window %+v", n, statusWindow(e, "4", "gemini-5h"))
	}
	// A newer reading is written.
	c.add(time.Minute)
	setKept(h, agyCard(c.t, 70))
	e.pollKept(ctx)
	if n := agySamples(t, e); n != 3 {
		t.Fatalf("%d samples after a new reading", n)
	}
	// The samples of an account no longer loaded are forgotten.
	h.auths[0].Disabled = true
	e.poll(ctx, e.config(), c.t, "", false)
	if len(e.state.Samples) != 0 {
		t.Fatalf("samples kept %+v", e.state.Samples)
	}
}

// The history of agy-cli windows Lamplighter no longer shows, as of an
// account Magpie has not read since or that is no longer loaded, is
// still found by the window kind.
func TestAgyHistoryKindWithoutCurrentWindows(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	at := c.t.Add(-2 * time.Hour).Unix()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: at, Group: agyGemini, Window: "gemini-5h", Remaining: 40, Source: "passive"},
		store.Record{Kind: "s", Time: at, Group: agyGemini, Window: "gemini-weekly", Remaining: 80, Source: "passive"},
		store.Record{Kind: "s", Time: at, Group: "antigravity:4:antigravity:claude-and-gpt-models", Window: "3p-5h", Remaining: 60, Source: "passive"},
		store.Record{Kind: "s", Time: at, Group: "antigravity:4:antigravity:claude-and-gpt-models", Window: "3p-weekly", Remaining: 90, Source: "passive"},
	); err != nil {
		t.Fatal(err)
	}
	check := func(state string) {
		t.Helper()
		for kind, want := range map[string][]string{"5h": {"gemini-5h", "3p-5h"}, "7d": {"gemini-weekly", "3p-weekly"}} {
			resp, err := e.History(24*time.Hour, kind)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range resp.Series {
				if strings.HasPrefix(s.Group, "antigravity:4:") {
					got = append(got, s.Window)
				}
			}
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("%s, %s: series %v", state, kind, got)
			}
			mcp, err := e.mcpHistoryRange(ctx, "24h", kind, nil)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, s := range mcp.Series {
				if strings.HasPrefix(s.Group, "antigravity:4:") {
					n++
				}
			}
			if n != 2 {
				t.Fatalf("%s, %s: MCP series %+v", state, kind, mcp.Series)
			}
		}
	}
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true})
	e.pollKept(ctx)
	check("not read")
	h.auths[0].Disabled = true
	e.poll(ctx, e.config(), c.t, "", false)
	check("no longer loaded")
}
