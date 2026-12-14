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

// agyHost serves only the agy-cli account "4", whose usage Magpie
// withholds, with the plan Google AI Pro in Magpie's account list. Its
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

// agyCard is a card an older Magpie gave the agy-cli account "4": a Gemini
// 5-hour window read at at.
func agyCard(at time.Time, remaining float64) host.KeptQuota {
	return host.KeptQuota{Pin: "4", ReadAt: at, Groups: []quota.RawGroup{{Key: "antigravity:gemini-models", SourceLabel: "Gemini", Windows: []quota.Window{
		{ID: "gemini-5h", Label: quota.LabelFiveHour, Remaining: remaining, Reset: at.Add(3 * time.Hour), Period: quota.FiveHours},
	}}}}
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

// Magpie reads no usage of an agy-cli account. Lamplighter neither applies
// a kept card of it nor asks Magpie to refresh it: not in a scheduled
// round, a probe or a manual refresh of it or of all, nor with
// refresh_quotas. The account shows its plan and groups, without windows,
// an error or a notification.
func TestAgyUsageIsNeitherReadNorRefreshed(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.auths[4].Plan = "Google AI Pro"
	h.kept = []host.KeptQuota{agyCard(c.t, 40)}
	e, sender := newTestEngine(t, h, c)
	monitorAgy(e)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{agyCard(c.t, 30)}
	e.pollKept(ctx)
	e.poll(ctx, e.config(), c.t, "4", false)
	e.poll(ctx, e.config(), c.t, "", true)
	if err := manualRefresh(e, "4"); err != nil {
		t.Fatalf("manual refresh of the agy-cli account: %v", err)
	}
	if err := manualRefresh(e, ""); err != nil {
		t.Fatalf("manual refresh of all: %v", err)
	}
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	go func() {
		cmd := <-e.cmdCh
		e.runCommand(context.Background(), cmd)
	}()
	all, err := NewMCPBackend(e).refresh(ctx, map[string]string{})
	if err != nil || all.(map[string]any)["ok"] != true {
		t.Fatalf("refresh_quotas = %#v, %v", all, err)
	}
	skipped, _ := all.(map[string]any)["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["reason"] != withheldNote {
		t.Fatalf("refresh_quotas skipped %#v", all)
	}
	// Asked alone, it is skipped at once, without a command.
	label := ""
	for i, l := range accountLabels(e.Status().Accounts) {
		if e.Status().Accounts[i].AuthIndex == "4" {
			label = l
		}
	}
	one, err := NewMCPBackend(e).refresh(ctx, map[string]string{"account": label})
	if err != nil || one.(map[string]any)["ok"] != true || len(one.(map[string]any)["skipped"].([]any)) != 1 {
		t.Fatalf("refresh_quotas of the agy-cli account = %#v, %v", one, err)
	}

	for _, pin := range h.refreshed {
		if pin == "4" {
			t.Fatalf("Magpie was asked to refresh the agy-cli account: %v", h.refreshed)
		}
	}
	a := agyStatus(t, e)
	if !a.UsageWithheld || a.Error != "" || a.CredentialProblem != "" || a.Plan != "Pro" || len(a.Groups) != 2 {
		t.Fatalf("status %+v", a)
	}
	for _, g := range a.Groups {
		if len(g.Windows) != 0 {
			t.Fatalf("group %s has windows %+v", g.Key, g.Windows)
		}
	}
	for _, other := range e.Status().Accounts {
		if other.AuthIndex != "4" && other.UsageWithheld {
			t.Fatalf("%s marked as withheld", other.AuthIndex)
		}
	}
	if e.state.Groups[agyGemini] != nil {
		t.Fatalf("a reading was recorded: %+v", e.state.Groups[agyGemini])
	}
	for _, ev := range e.Status().Events {
		if ev.Kind == "error" || ev.Kind == "credential_invalid" || ev.Kind == "reset" || ev.Kind == "exhausted" {
			t.Fatalf("event %+v", ev)
		}
	}
	for _, n := range sender.sent {
		if strings.HasPrefix(n.Group, "antigravity:") || strings.Contains(n.Title, "Antigravity") || strings.Contains(n.Title, "Gemini") {
			t.Fatalf("notification %+v", n)
		}
	}
}

// Without a reading of its window, an agy-cli target is ignited at once
// when it has never been, then 5 hours after its last success. A request
// the gateway answered is a success, recorded at once, with no
// confirmation and no refresh.
func TestAgyIgnitionIsDueFiveHoursAfterItsLastSuccess(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	grace := time.Duration(cfg.Ignition.GraceSeconds) * time.Second
	view := func() TargetView {
		e.refreshTargets(e.config())
		for _, v := range e.Status().Targets {
			if v.Key == agyGemini {
				return v
			}
		}
		t.Fatal("missing the Gemini target")
		return TargetView{}
	}
	if v := view(); !v.UsageWithheld || !v.Reset.IsZero() || v.Rolling || !v.NextDue.Equal(c.t.UTC()) {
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
	if v := view(); !v.NextDue.Equal(first.Add(quota.FiveHours+grace).UTC()) || !v.Reset.IsZero() {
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
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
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

// The history leaves out the samples of agy-cli accounts, also those of
// readings Magpie gave before it stopped and of accounts no longer
// loaded, so the chart has no rows of them. Their ignition events stay.
func TestHistoryLeavesOutAgySamples(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	e.poll(context.Background(), e.config(), c.t, "", false)
	at := c.t.Add(-2 * time.Hour).Unix()
	if err := e.history.Append(
		store.Record{Kind: "s", Time: at, Group: agyGemini, Window: "gemini-5h", Remaining: 40},
		store.Record{Kind: "s", Time: at, Group: "antigravity:agy-cli/0123456789abcdef:antigravity:claude-and-gpt-models", Window: "3p-5h", Remaining: 70},
		store.Record{Kind: "s", Time: at, Group: "codex:1:codex:main", Window: quota.WindowFiveHour, Remaining: 60},
		store.Record{Kind: "e", Time: at, Group: agyGemini, Event: "ignite", Label: "Gemini", Level: "info"},
	); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"", "5h"} {
		resp, err := e.History(24*time.Hour, kind)
		if err != nil {
			t.Fatal(err)
		}
		codex := false
		for _, s := range resp.Series {
			if s.Provider == "antigravity" || strings.HasPrefix(s.Group, "antigravity:") {
				t.Fatalf("%q series of Antigravity %+v", kind, s)
			}
			codex = codex || s.Group == "codex:1:codex:main" && s.Window == quota.WindowFiveHour
		}
		if !codex {
			t.Fatalf("%q series %+v", kind, resp.Series)
		}
		ignited := false
		for _, ev := range resp.Events {
			ignited = ignited || ev.Group == agyGemini && ev.Kind == "ignite"
		}
		if !ignited {
			t.Fatalf("%q events %+v", kind, resp.Events)
		}
	}
}

// list_quotas gives an agy-cli account no quota figures, neither 0% nor
// 100%: it lists it without windows, with the reason and its next
// ignition.
func TestListQuotasSaysWhyAgyHasNoFigures(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	e.poll(context.Background(), e.config(), c.t, "", false)
	e.refreshTargets(e.config())
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.mu.Unlock()
	result, err := NewMCPBackend(e).CallTool(context.Background(), "list_quotas", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	out := result.(map[string]any)
	for _, g := range out["groups"].([]*quotaGroupDTO) {
		if g.Provider == "antigravity" {
			t.Fatalf("Antigravity group with figures: %+v", g)
		}
	}
	var row map[string]any
	for _, r := range out["accounts_without_windows"].([]any) {
		if m := r.(map[string]any); m["provider"] == "antigravity" {
			row = m
		}
	}
	raw, _ := json.Marshal(row)
	if row == nil || row["usage_withheld"] != true || row["usage_note"] != withheldNote || row["next_ignition"] == nil || row["recent_error"] != "" {
		t.Fatalf("Antigravity row %s", raw)
	}
	for key := range row {
		if strings.Contains(key, "remaining") || strings.Contains(key, "percent") || key == "windows" {
			t.Fatalf("Antigravity row has %s: %s", key, raw)
		}
	}
	if !strings.Contains(withheldNote, "neither 0% nor 100%") {
		t.Fatalf("note %q", withheldNote)
	}
}

// An agy-cli target is ignited at the first slot 5 hours plus
// grace_seconds after its last success, and waits for the next day when
// that falls past the tolerance of the last slot.
func TestAgyIgnitionFollowsTheSlots(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 60
	e.Configure(cfg, nil)
	cfg = e.config()
	ctx := context.Background()
	nextDue := func() time.Time {
		e.refreshTargets(cfg)
		for _, v := range e.Status().Targets {
			if v.Key == agyGemini {
				return v.NextDue
			}
		}
		t.Fatal("missing the Gemini target")
		return time.Time{}
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("first ignition: %d requests", len(h.executed))
	}
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 11, 29, hour, minute, second, 0, shanghai)
	}
	// Checked 10 seconds after the 5 hours, within the grace.
	c.t = at(17, 0, 10)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("ignited within the grace: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(at(17, 1, 0)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = at(17, 1, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("after the grace: %d requests", len(h.executed))
	}
	// A manual success at 17:29:30 ends its window at 22:29:30, past the
	// tolerance of the 22:00 slot.
	e.state.Target(agyGemini).LastSuccessEpoch = float64(at(17, 29, 30).Unix())
	c.t = at(22, 0, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("ignited while the window runs: %d requests", len(h.executed))
	}
	if due := nextDue(); !due.Equal(time.Date(2026, 11, 30, 7, 0, 0, 0, shanghai)) {
		t.Fatalf("next due %v", due.In(shanghai))
	}
	c.t = at(22, 30, 0)
	e.performDue(ctx, cfg)
	if len(h.executed) != 2 {
		t.Fatalf("ignited after the slot: %d requests", len(h.executed))
	}
}

// A manual refresh of every account that runs out of time before the
// agy-cli account gives it no error: it has no quota to refresh. Neither
// the card nor list_quotas reports a failed query of it.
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
	e.refreshTargets(e.config())
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.mu.Unlock()
	result, err := NewMCPBackend(e).CallTool(context.Background(), "list_quotas", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range result.(map[string]any)["accounts_without_windows"].([]any) {
		if m := r.(map[string]any); m["provider"] == "antigravity" {
			found = true
			if m["recent_error"] != "" {
				t.Fatalf("Antigravity row %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("no Antigravity row in %+v", result)
	}
}

// The samples of agy-cli accounts are dropped while the history files are
// scanned: however many old ones there are, they do not fill the bucket
// limit of a long MCP history query, which still returns the others.
func TestLongHistoryIsNotFilledByAgySamples(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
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
			records = append(records, store.Record{Kind: "s", Time: at, Group: agyGemini, Window: fmt.Sprintf("old-%d", w), Remaining: 50})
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
			if strings.HasPrefix(s.Group, "antigravity:") {
				t.Fatalf("series of Antigravity %+v", s.Group)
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
		if strings.HasPrefix(s.Group, "antigravity:") {
			t.Fatalf("page series of Antigravity %+v", s.Group)
		}
	}
}

// refresh_quotas lists the accounts it skipped from the status after the
// refresh: called before the first round, it still lists the agy-cli
// account, and an account switched off meanwhile is not listed.
func TestRefreshQuotasSkipsAgyByTheAccountsAfterTheRefresh(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, shanghai)}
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
	if len(skipped) != 1 || skipped[0].(map[string]any)["reason"] != withheldNote {
		t.Fatalf("before the first round: %#v", out)
	}
	// Switched off in Magpie before the next refresh.
	h.auths[4].Disabled = true
	c.add(2 * time.Minute)
	if out := refresh(); out["skipped"] != nil {
		t.Fatalf("an account switched off is listed: %#v", out)
	}
}

// The settings offer no "Quota groups shown" for a provider whose usage
// Magpie withholds.
func TestProviderInfoMarksUsageWithheld(t *testing.T) {
	for _, info := range providerInfos() {
		if info.UsageWithheld != (info.ID == "antigravity") {
			t.Errorf("%s: usage_withheld %v", info.ID, info.UsageWithheld)
		}
	}
}
