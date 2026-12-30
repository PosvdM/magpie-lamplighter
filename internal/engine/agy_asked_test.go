package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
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
	if v := agyView(t, e); !v.ReadWhenAsked || v.NextDue.IsZero() {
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
// the window's reset plus grace_seconds when the window resets within the
// tolerance of a slot. After the ignition, the next slot waits for 5 hours
// after the success plus grace_seconds, which falls within its tolerance,
// whatever a later reading shows.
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
	if v := agyView(t, e); !v.ReadWhenAsked || v.UsageWithheld || !v.Reset.Equal(reset) || v.Rolling || !v.NextDue.Equal(reset.Add(grace).UTC()) {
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
	if v := agyView(t, e); !v.NextDue.Equal(success.Add(quota.FiveHours + grace).UTC()) {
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
	if v := agyView(t, e); !v.Reset.IsZero() || !v.NextDue.Equal(success.Add(quota.FiveHours+grace).UTC()) {
		t.Fatalf("with a full window read after the success: %+v", v)
	}
	if ts := e.state.Target(agyGemini); ts.RollingReset || ts.ResetObservation != nil {
		t.Fatalf("a reading was observed: %+v", ts)
	}
}

// Without a reading of its window, an agy-cli target is ignited at the
// next slot plus grace_seconds when it has never been, then at the next
// slot, 5 hours plus grace_seconds after its last success. A request
// the gateway answered is a success, recorded at once, with no
// confirmation and no refresh.
func TestAgyIgnitionIsDueFiveHoursAfterItsLastSuccess(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	grace := time.Duration(cfg.Ignition.GraceSeconds) * time.Second
	if v := agyView(t, e); !v.ReadWhenAsked || v.UsageWithheld || !v.Reset.IsZero() || v.Rolling || !v.NextDue.Equal(c.t.Add(grace).UTC()) {
		t.Fatalf("before the first ignition: %+v", v)
	}

	c.t = c.t.Add(grace)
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
// that of a Claude account would: its groups stay as loadCreds declares
// them, not kept unread.
func TestAgyIgnitionDoesNotWaitForAFailedReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	failed := host.KeptQuota{Pin: "4", Unreadable: true, Reason: "agy isn't signed in to this account"}
	setKept(h, failed)
	e.pollKept(context.Background())
	grace := time.Duration(e.config().Ignition.GraceSeconds) * time.Second
	if v := agyView(t, e); v.Held != "" || !v.ReadWhenAsked || !v.NextDue.Equal(c.t.Add(grace).UTC()) {
		t.Fatalf("target %+v", v)
	}
	c.t = c.t.Add(grace)
	if a := agyStatus(t, e); !strings.Contains(a.Error, "agy isn't signed in to this account") || a.UsageNotRead || a.Unread != "" || len(a.Groups) == 0 {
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
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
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

// An agy-cli target is ignited at every slot: the end of the window of
// its last success delays the request when it falls within the tolerance
// of the slot, waiting for the grace even when the engine checks only
// after the 5 hours, and a window that runs across the slot, as one a
// manual ignition started, is ignited all the same, once.
func TestAgyIgnitionFollowsTheSlots(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 1, 0, 0, shanghai)}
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
	c.t = at(17, 1, 10)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited within the grace: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(at(17, 2, 0)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = at(17, 2, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("after the grace: %d requests", len(h.executed))
	}
	// A manual success at 17:29:30 ends its window at 22:29:30, past the
	// tolerance of the 22:00 slot: the slot ignites the running window.
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 29, 30).Unix())
	if due := nextDue(); !due.Equal(at(22, 1, 0)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = at(22, 1, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 3 {
		t.Fatalf("not ignited while the window runs: %d requests", len(h.executed))
	}
	// Once within the slot.
	c.t = at(22, 5, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 3 {
		t.Fatalf("ignited twice in a slot: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(time.Date(2026, 11, 30, 7, 1, 0, 0, shanghai)) {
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
	c := &clock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{StatusCode: 401}, rejected401
	}
	c.add(time.Duration(e.config().Ignition.GraceSeconds) * time.Second)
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
// renewed as full, and keeps the time Magpie read the window, which the
// page and list_quotas show. The reset that passed (quota.Window Elapsed)
// plays no part in ignition: the target is ignited at the 22:00 slot,
// though its window runs until 22:29:30, and not again at the renewal,
// past the tolerance of the slot.
func TestAgyRenewedWindowKeepsReadingTime(t *testing.T) {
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
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 29, 30).Unix())
	if v := agyView(t, e); !v.NextDue.Equal(at(22, 1, 0)) {
		t.Fatalf("before the slot: %+v", v)
	}
	c.t = at(22, 1, 0)
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 {
		t.Fatalf("%d requests at the slot", len(h.executed))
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
	if v := agyView(t, e); !v.NextDue.Equal(time.Date(2026, 12, 15, 7, 1, 0, 0, shanghai)) {
		t.Fatalf("after the renewal: %+v", v)
	}
	for _, now := range []time.Time{at(22, 29, 40), at(22, 30, 0), at(22, 30, 30), at(22, 59, 0)} {
		c.t = now
		e.performDue(ctx, e.config())
	}
	if len(h.executed) != 1 {
		t.Fatalf("ignited past the last slot: %+v", h.executed)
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
	// The next morning, the target is ignited at the first slot.
	c.t = time.Date(2026, 12, 15, 7, 1, 0, 0, shanghai)
	e.pollKept(ctx)
	e.performDue(ctx, e.config())
	if len(h.executed) != 2 {
		t.Fatalf("%d requests in the morning", len(h.executed))
	}
}

// A placeholder read before a success that passes its reset, renewed as a
// full window with the reset that passed (quota.Window Elapsed), does not
// move the next ignition: read at 16:27 with a reset at 21:27, the target
// ignited at 17:05 is ignited at 22:05 plus grace_seconds, the end of the
// window of that success, within the tolerance of the 22:00 slot.
func TestAgyPassedPlaceholderDoesNotMoveTheIgnition(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(16, 30, 0)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 3
	e.Configure(cfg, nil)
	grace := 3 * time.Second
	setKept(h, agyFiveHour(at(16, 27, 0), 100, at(21, 27, 0)))
	e.pollKept(ctx)
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 5, 0).Unix())
	c.t = at(21, 27, 10)
	e.pollKept(ctx)
	if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("renewed window %+v", w)
	}
	for _, now := range []time.Time{at(22, 0, 0), at(22, 0, 3), at(22, 5, 0)} {
		c.t = now
		e.performDue(ctx, e.config())
	}
	if len(h.executed) != 0 || !agyView(t, e).NextDue.Equal(at(22, 5, 0).Add(grace).UTC()) {
		t.Fatalf("%d requests before the end of the window, target %+v", len(h.executed), agyView(t, e))
	}
	c.t = at(22, 5, 0).Add(grace)
	e.performDue(ctx, e.config())
	if len(h.executed) != 1 {
		t.Fatalf("%d requests at the end of the window", len(h.executed))
	}
}

// Within the grace after a reset at a slot, the renewed window waits for
// the grace.
func TestAgyRenewedWindowWaitsForTheGrace(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	ctx := context.Background()
	reset := time.Date(2026, 12, 14, 17, 0, 0, 0, shanghai)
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

// agyRecords are the history samples of the Gemini 5-hour window as
// written, as "<Unix seconds>=<remaining>", oldest first.
func agyRecords(t *testing.T, e *Engine) []string {
	t.Helper()
	records, err := e.history.Query(time.Time{}, e.now().Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range records {
		if r.Kind == "s" && r.Group == agyGemini && r.Window == "gemini-5h" {
			out = append(out, fmt.Sprintf("%d=%g", r.Time, r.Remaining))
		}
	}
	return out
}

// agyPoints are the points of the Gemini 5-hour window in the history of
// the page and in get_quota_history, as "<Unix seconds>=<remaining>".
func agyPoints(t *testing.T, e *Engine) (page, mcp []string) {
	t.Helper()
	// Ranges up to two days have every sample as its own point
	// (historyBucket).
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == agyGemini && s.Window == "gemini-5h" {
			for _, p := range s.Points {
				page = append(page, fmt.Sprintf("%d=%g", int64(p[0]), p[1]))
			}
		}
	}
	e.mu.Lock()
	e.running, e.lastPoll = true, e.now()
	e.mu.Unlock()
	result, err := NewMCPBackend(e).CallTool(context.Background(), "get_quota_history", map[string]string{"provider": "antigravity", "window": "gemini-5h", "range": "24h"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(result)
	var got struct {
		Series []struct {
			Points []struct {
				Time struct {
					At string `json:"at"`
				} `json:"time"`
				Remaining float64 `json:"remaining_percent"`
			} `json:"points"`
		} `json:"series"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, s := range got.Series {
		for _, p := range s.Points {
			mcp = append(mcp, fmt.Sprintf("%g", p.Remaining))
		}
	}
	return page, mcp
}

// restartAgy saves the state, restarts the engine on the same data
// directory, and runs a round and a reading of the kept quotas.
func restartAgy(t *testing.T, e *Engine, h *fakeHost, c *clock) *Engine {
	t.Helper()
	e.saveState()
	c.add(10 * time.Minute)
	e, _ = newTestEngineIn(t, h, c, e.defaultDataDir)
	monitorAgy(e)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	return e
}

// The samples of an agy-cli account are timed by Magpie's reading, and a
// window renewed after its reset by that reset. Within one run a reading
// is written once, also when the account is switched off and on. A
// restart may write it again, with the same time and values: the page
// and get_quota_history show it once.
func TestAgyHistoryShowsEachReadingOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	read := time.Date(2026, 12, 14, 1, 0, 0, 71070140, time.UTC)
	card := agyCard(read, 40)
	reset := card.Groups[0].Windows[0].Reset
	setKept(h, card)
	e.pollKept(ctx)
	want := []string{fmt.Sprintf("%d=40", read.Unix())}
	check := func(when string, written int) {
		t.Helper()
		if got := agyRecords(t, e); len(got) != written {
			t.Fatalf("%s: written %v", when, got)
		}
		page, mcp := agyPoints(t, e)
		if !reflect.DeepEqual(page, want) || len(mcp) != len(want) {
			t.Fatalf("%s: page %v, get_quota_history %v, want %v", when, page, mcp, want)
		}
	}
	check("first reading", 1)
	// Switched off and on in Magpie.
	h.auths[0].Disabled = true
	e.poll(ctx, e.config(), c.t, "", false)
	h.auths[0].Disabled = false
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	check("switched off and on", 1)
	e = restartAgy(t, e, h, c)
	check("after a restart", 2)
	// The reset passes: the renewed window is a sample at the reset.
	c.t = reset.Add(time.Minute)
	e.pollKept(ctx)
	want = append(want, fmt.Sprintf("%d=100", reset.Unix()))
	check("after the reset", 3)
	e = restartAgy(t, e, h, c)
	if statusWindow(e, "4", "gemini-5h").Remaining != 100 {
		t.Fatal("not renewed after the restart")
	}
	page, _ := agyPoints(t, e)
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("after another restart: page %v, written %v", page, agyRecords(t, e))
	}
}

// A sample before the oldest day the history keeps is not written: no
// pruned day file is made again.
func TestAgyHistoryLeavesOutReadingsBeforeRetention(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	old := c.t.AddDate(0, 0, -e.config().HistoryRetentionDays-2)
	card := agyCard(old, 40)
	card.Groups[0].Windows[0].Reset = c.t.Add(time.Hour)
	setKept(h, card)
	e.pollKept(context.Background())
	e.flushSamples(c.t, true)
	if got := agyRecords(t, e); len(got) != 0 {
		t.Fatalf("written %v", got)
	}
	if _, err := os.Stat(filepath.Join(e.history.Dir, old.UTC().Format("2006-01-02")+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("day file of the old reading: %v", err)
	}
	if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 40 {
		t.Fatalf("window %+v", w)
	}
}

// The samples waiting to be written are written one at a time: of two
// samples of two days, the one written is not written again when the other,
// whose day file failed, is written later.
func TestAgyHistoryQueueWritesEachSampleOnce(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	_, e := agyHost(t, c)
	yesterday := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
	blocked := filepath.Join(e.history.Dir, "2026-12-14.jsonl")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	sample := func(at time.Time, remaining float64) store.Record {
		return store.Record{Kind: "s", Time: at.Unix(), Group: agyGemini, Window: "gemini-5h", Remaining: remaining, Source: "passive"}
	}
	e.askedUnwritten = []store.Record{sample(yesterday, 80), sample(today, 70)}
	e.flushSamples(c.t, true)
	e.flushSamples(c.t, true)
	if got := agyRecords(t, e); !reflect.DeepEqual(got, []string{fmt.Sprintf("%d=80", yesterday.Unix())}) || len(e.askedUnwritten) != 1 {
		t.Fatalf("written %v, waiting %v", got, e.askedUnwritten)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	e.flushSamples(c.t, true)
	e.flushSamples(c.t, true)
	want := []string{fmt.Sprintf("%d=80", yesterday.Unix()), fmt.Sprintf("%d=70", today.Unix())}
	if got := agyRecords(t, e); !reflect.DeepEqual(got, want) || len(e.askedUnwritten) != 0 {
		t.Fatalf("written %v, waiting %v", got, e.askedUnwritten)
	}
}

// A sample waiting to be written that the oldest day the history keeps
// passes before it is written is dropped: its pruned day file is not made
// again.
func TestAgyHistoryQueueDropsSamplesPastRetention(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	dir := e.history.Dir
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	read := c.t.Add(-time.Hour)
	card := agyCard(read, 40)
	e.history.Dir = blocked
	setKept(h, card)
	e.pollKept(context.Background())
	e.history.Dir = dir
	if len(e.askedUnwritten) == 0 {
		t.Fatal("nothing waits to be written")
	}
	// The history now keeps one day: the day of the reading has passed.
	cfg := e.config()
	cfg.HistoryRetentionDays = 1
	e.Configure(cfg, nil)
	c.t = read.Add(49 * time.Hour)
	e.history.Prune(c.t, 24*time.Hour)
	e.flushSamples(c.t, true)
	if got := agyRecords(t, e); len(got) != 0 || len(e.askedUnwritten) != 0 {
		t.Fatalf("written %v, waiting %v", got, e.askedUnwritten)
	}
	if _, err := os.Stat(filepath.Join(dir, read.UTC().Format("2006-01-02")+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("day file of the reading: %v", err)
	}
}

// Codex samples are not merged: a passive and an active sample of the
// same second with the same values are both points of the page's history.
func TestCodexSameSecondSamplesAreKept(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	_, e := agyHost(t, c)
	knowGroups(e, "codex:1:codex:main")
	at := c.t.Add(-time.Hour).Unix()
	sample := func(source string) store.Record {
		return store.Record{Kind: "s", Time: at, Group: "codex:1:codex:main", Window: quota.WindowFiveHour, Remaining: 80, Reset: at + 3600, Source: source}
	}
	if err := e.history.Append(sample("passive"), sample("active"), sample("active")); err != nil {
		t.Fatal(err)
	}
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == "codex:1:codex:main" {
			want := [][3]float64{{float64(at), 80, 1}, {float64(at), 80, 0}, {float64(at), 80, 0}}
			if !reflect.DeepEqual(s.Points, want) {
				t.Fatalf("points %v", s.Points)
			}
			return
		}
	}
	t.Fatal("no Codex series")
}

// A sample that fails to be written is not taken as written: it is
// written by a later call.
func TestAgyHistoryWriteFailureIsWrittenLater(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	dir := e.history.Dir
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	read := c.t.Add(-time.Hour)
	want := []string{fmt.Sprintf("%d=40", read.Unix())}
	e.history.Dir = blocked
	setKept(h, agyCard(read, 40))
	e.pollKept(ctx)
	e.flushSamples(c.t, true)
	e.history.Dir = dir
	if got := agyRecords(t, e); len(got) != 0 {
		t.Fatalf("written while the history failed: %v", got)
	}
	// The next reading is written with the one that failed.
	c.add(time.Minute)
	read2 := c.t.Add(-time.Second)
	want = append(want, fmt.Sprintf("%d=30", read2.Unix()))
	setKept(h, agyCard(read2, 30))
	e.pollKept(ctx)
	if got := agyRecords(t, e); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the next reading: %v", got)
	}
	e.flushSamples(c.t, true)
	if got := agyRecords(t, e); !reflect.DeepEqual(got, want) {
		t.Fatalf("after a flush: %v", got)
	}
}

// Claude's samples are timed as before, when applied: a restart that
// applies Magpie's same reading again writes a sample at another time,
// and the page shows both.
func TestClaudeHistoryUnchangedByMerging(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	card := claudeCard("3", c.t.Add(-time.Hour), c.t.Add(2*time.Hour), 60)
	e, h, _ := newKeptClaudeEngine(t, c, card)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	first := c.t
	e.saveState()
	c.add(10 * time.Minute)
	e, _ = newTestEngineIn(t, h, c, e.defaultDataDir)
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	e.flushSamples(c.t, true)
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	var times []int64
	for _, s := range resp.Series {
		if strings.HasPrefix(s.Group, "claude:3:") && s.Window == quota.WindowFiveHour {
			for _, p := range s.Points {
				times = append(times, int64(p[0]))
			}
		}
	}
	if !reflect.DeepEqual(times, []int64{first.Unix(), c.t.Unix()}) {
		t.Fatalf("Claude points at %v", times)
	}
}

// A state.json written with the samples of 0.1.16's first build loads,
// and the samples are left out.
func TestAgyOldStateSamplesAreIgnored(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"version":1,"groups":{},"scheduler":{},"samples":{"`+agyGemini+`|gemini-5h":{"time":1797213600,"remaining":40,"read":1797213600}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := newTestEngineIn(t, h, c, dir)
	monitorAgy(e)
	h.kept = []host.KeptQuota{agyCard(c.t.Add(-time.Hour), 40)}
	e.poll(context.Background(), e.config(), c.t, "", false)
	e.pollKept(context.Background())
	if got := agyRecords(t, e); len(got) != 1 {
		t.Fatalf("samples %v", got)
	}
	e.saveState()
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil || strings.Contains(string(raw), `"samples"`) {
		t.Fatalf("state.json %s, %v", raw, err)
	}
}

// The history of agy-cli windows Lamplighter no longer shows, as of an
// account Magpie has not read since, is still found by the window kind.
// Of an account no longer loaded, whose groups the engine forgets, only
// the MCP history has it.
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
	check := func(state string, page bool) {
		t.Helper()
		for kind, want := range map[string][]string{"5h": {"gemini-5h", "3p-5h"}, "7d": {"gemini-weekly", "3p-weekly"}} {
			if !page {
				want = nil
			}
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
	check("not read", true)
	h.auths[0].Disabled = true
	e.poll(ctx, e.config(), c.t, "", false)
	check("no longer loaded", false)
}

// statusSender records, with each notification it sends, what the status
// gives as the time Magpie read the Gemini 5-hour window.
type statusSender struct {
	e    *Engine
	read []time.Time
}

func (s *statusSender) Send(context.Context, notify.Message) error {
	s.read = append(s.read, statusWindow(s.e, "4", "gemini-5h").ReadAt)
	return nil
}

// While the window renewed after its reset is applied, as its recovery is
// notified, the status already gives the time Magpie read the window, not
// the reset.
func TestAgyRenewalShowsMagpiesReadingTimeWhileApplied(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll, SevenDay: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = e.config()
	sender := &statusSender{e: e}
	e.alerts.Sender = sender
	read := c.t.Add(-time.Hour)
	card := agyCard(read, 40)
	setKept(h, card)
	e.pollKept(ctx)
	c.t = card.Groups[0].Windows[0].Reset.Add(time.Minute)
	e.pollKept(ctx)
	if len(sender.read) == 0 {
		t.Fatal("no recovery was notified")
	}
	for _, at := range sender.read {
		if !at.Equal(read) {
			t.Fatalf("read at %v while applied, want %v", at, read)
		}
	}
}

// Magpie gives a window whose reset passed since its reading renewed
// (notReadSince, quota.Window Elapsed): read first after a restart, it is
// ignited at the next slot, and the end of the window of the last success
// delays the request when it falls within the tolerance of the slot. The
// reset that passed plays no part.
func TestAgyWindowMagpieRenewedIsIgnitedAtTheSlots(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, shanghai)
	}
	for _, tc := range []struct {
		name         string
		reset, now   time.Time
		due          time.Time
		ignitedAtDue bool
	}{
		{"within the grace", at(17, 0, 0), at(17, 0, 10), at(17, 1, 0), true},
		{"within the last slot", at(22, 5, 0), at(22, 5, 10), at(22, 6, 0), true},
		{"between slots", at(14, 0, 0), at(14, 0, 10), at(17, 1, 0), true},
		{"past the last slot", at(22, 29, 30), at(22, 29, 40), time.Date(2026, 12, 15, 7, 1, 0, 0, shanghai), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: tc.now}
			h := standardHost(c)
			h.auths = []authEntry{h.auths[4]}
			h.execute = func(host.ModelRequest) (host.ModelResponse, error) { return host.ModelResponse{StatusCode: 200}, nil }
			read := tc.reset.Add(-2 * time.Hour)
			card := agyCard(read, 100)
			card.Groups[0].Windows[0].Reset, card.Groups[0].Windows[0].Elapsed = time.Time{}, tc.reset
			h.kept = []host.KeptQuota{card}
			dir := t.TempDir()
			e, _ := newTestEngineIn(t, h, c, dir)
			monitorAgy(e)
			cfg := e.config()
			cfg.Ignition.GraceSeconds = 60
			e.Configure(cfg, nil)
			e.state.Target(agyGemini).LastSuccessEpoch = float64(tc.reset.Add(-quota.FiveHours).Unix())
			ctx := context.Background()
			e.poll(ctx, e.config(), c.t, "", false)
			e.pollKept(ctx)
			e.performDue(ctx, e.config())
			if v := agyView(t, e); len(h.executed) != 0 || !v.NextDue.Equal(tc.due.UTC()) {
				t.Fatalf("%d requests, target %+v", len(h.executed), v)
			}
			if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 100 || !w.ReadAt.Equal(read) {
				t.Fatalf("window %+v", w)
			}
			if tc.ignitedAtDue {
				c.t = tc.due
				e.performDue(ctx, e.config())
				if len(h.executed) != 1 {
					t.Fatalf("%d requests at the due time", len(h.executed))
				}
			}
		})
	}
}

// agyFiveHour is the Gemini 5-hour window of a card made by agyCard read
// at read, remaining full and resetting at reset.
func agyFiveHour(read time.Time, remaining float64, reset time.Time) host.KeptQuota {
	card := agyCard(read, remaining)
	card.Groups[0].Windows[0].Reset = reset
	return card
}

// agy shows a 5-hour window that has not started as a full one that resets
// 5 hours after the reading. Such a placeholder, judged by when Magpie read
// it, shows as no running window: the target table and the card show no
// reset, and list_quotas says the window has not started. Without a last
// success the full window is taken as a placeholder. Ignition does not ask:
// the target is ignited at the next slot, as any.
func TestAgyPlaceholderIsIgnitedAtTheNextSlot(t *testing.T) {
	read := time.Date(2026, 12, 14, 8, 27, 6, 0, time.UTC)
	c := &clock{t: time.Date(2026, 12, 14, 16, 40, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	setKept(h, agyFiveHour(read, 100, read.Add(quota.FiveHours)))
	e.pollKept(ctx)
	grace := time.Duration(cfg.Ignition.GraceSeconds) * time.Second
	slot := time.Date(2026, 12, 14, 17, 0, 0, 0, shanghai)
	if v := agyView(t, e); !v.Rolling || !v.Reset.IsZero() || !v.NextDue.Equal(slot.Add(grace)) {
		t.Fatalf("placeholder: %+v", v)
	}
	for _, g := range agyStatus(t, e).Groups {
		for _, w := range g.Windows {
			if w.ID == "gemini-5h" && (!w.Reset.IsZero() || w.Remaining != 100) {
				t.Fatalf("card window %+v", w)
			}
		}
	}
	raw, _ := json.Marshal(listQuotas(t, e, c))
	if !regexp.MustCompile(`"window":"gemini-5h","kind":"5h","remaining_percent":100,"reset":null,"started":false`).Match(raw) {
		t.Fatalf("list %s", raw)
	}
	c.t = slot.Add(grace)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("not ignited at the slot: %d requests", len(h.executed))
	}

	// Read before that success, the placeholder shows as a window: the
	// next slot waits for 5 hours and grace_seconds after the success.
	success := c.t
	if v := agyView(t, e); v.Rolling || !v.NextDue.Equal(success.Add(quota.FiveHours+grace)) {
		t.Fatalf("after the success: %+v", v)
	}
	// Read after it, the window it started, full and resetting 5 hours
	// after it, is no placeholder.
	c.add(time.Minute)
	setKept(h, agyFiveHour(c.t, 100, success.Add(quota.FiveHours)))
	e.pollKept(ctx)
	if v := agyView(t, e); v.Rolling || !v.Reset.Equal(success.Add(quota.FiveHours)) {
		t.Fatalf("the started window: %+v", v)
	}
}

// Only a full window is a placeholder, and the time of the reading
// decides, not the time it is applied.
func TestAgyPlaceholderNeedsAFullWindowJustRead(t *testing.T) {
	read := time.Date(2026, 12, 14, 8, 27, 6, 0, time.UTC)
	c := &clock{t: time.Date(2026, 12, 14, 19, 30, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	// Read 3 hours ago: a placeholder still, though its reset is 2 hours
	// ahead now.
	setKept(h, agyFiveHour(read, 100, read.Add(quota.FiveHours)))
	e.pollKept(ctx)
	grace := time.Duration(e.config().Ignition.GraceSeconds) * time.Second
	if v := agyView(t, e); !v.Rolling || !v.NextDue.Equal(time.Date(2026, 12, 14, 22, 0, 0, 0, shanghai).Add(grace)) {
		t.Fatalf("old placeholder: %+v", v)
	}
	// Used: a running window.
	reset := read.Add(quota.FiveHours)
	setKept(h, agyFiveHour(read.Add(time.Second), 99, reset))
	e.pollKept(ctx)
	if v := agyView(t, e); v.Rolling || !v.Reset.Equal(reset) {
		t.Fatalf("used window: %+v", v)
	}
	// Used and resetting within 10 minutes of 5 hours after the reading:
	// whether it had started when read is unknown to list_quotas.
	setKept(h, agyFiveHour(read.Add(2*time.Second), 99, read.Add(4*time.Hour+55*time.Minute)))
	e.pollKept(ctx)
	if raw, _ := json.Marshal(listQuotas(t, e, c)); !regexp.MustCompile(`"window":"gemini-5h","kind":"5h","remaining_percent":99,"reset":\{[^}]*\},"started":null`).Match(raw) {
		t.Fatalf("list %s", raw)
	}
	// Full, resetting 4 hours after the reading: a running window.
	reset = read.Add(4 * time.Hour)
	setKept(h, agyFiveHour(read.Add(3*time.Second), 100, reset))
	e.pollKept(ctx)
	if v := agyView(t, e); v.Rolling || !v.Reset.Equal(reset) {
		t.Fatalf("window reset within 5 hours: %+v", v)
	}
	// Within 10 minutes of 5 hours: a placeholder.
	setKept(h, agyFiveHour(read.Add(4*time.Second), 100, read.Add(4*time.Second+quota.FiveHours-9*time.Minute)))
	e.pollKept(ctx)
	if v := agyView(t, e); !v.Rolling {
		t.Fatalf("placeholder within the slack: %+v", v)
	}
}

// The reset of agy's placeholder of a 5-hour window that has not started
// is 5 hours after the reading, no reset at all: no reminder comes before
// it. A window that runs gets its reminder.
func TestAgyPlaceholderHasNoResetReminder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remaining float64
		want      int
	}{
		{"placeholder", 100, 0},
		{"running window", 40, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := time.Date(2026, 12, 14, 8, 27, 6, 0, time.UTC)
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
			setKept(h, agyFiveHour(read, tc.remaining, read.Add(quota.FiveHours)))
			e.pollKept(ctx)
			c.t = read.Add(quota.FiveHours - 50*time.Minute)
			e.pollKept(ctx)
			if got := len(messagesOf(sender, notify.KindReminder)); got != tc.want {
				t.Fatalf("%d reminders, want %d: %+v", got, tc.want, sender.sent)
			}
		})
	}
}

func TestAgyReenabledReusesFreshCardWithoutRefresh(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	h, e := agyHost(t, c)
	setKept(h, agyCard(c.t, 66))
	e.pollKept(ctx)
	cfg := e.config()
	p := cfg.Provider("antigravity")
	p.Monitor = false
	cfg.Providers["antigravity"] = p
	e.Configure(cfg, nil)
	c.add(time.Minute)
	setKept(h, agyCard(c.t, 54))
	e.pollKept(ctx)
	if !e.keptAt["4"].Before(c.t) {
		t.Fatal("read advanced while disabled")
	}
	e.poll(ctx, cfg, c.t, "", false)
	if !e.keptAt["4"].IsZero() {
		t.Fatal("removed account kept the card watermark")
	}
	monitorAgy(e)
	e.poll(ctx, e.config(), c.t, "", false)
	if got := statusWindow(e, "4", "gemini-5h").Remaining; got != 54 || len(h.refreshed) > 0 {
		t.Fatalf("remaining=%v, refreshed=%v", got, h.refreshed)
	}
}
