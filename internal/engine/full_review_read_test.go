package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover how the engine reads quotas: the accounts
// of a provider not monitored, the scheduled Claude refresh, credential
// problems, the agy-cli placeholder, state.json, labels and the history.

// setMonitor has the engine take a config, a copy of its own, in which
// provider is monitored or not.
func setMonitor(e *Engine, provider string, on bool) config.Config {
	cfg := e.config()
	cfg.Providers = maps.Clone(cfg.Providers)
	p := cfg.Provider(provider)
	p.Monitor = on
	cfg.Providers[provider] = p
	e.Configure(cfg, nil)
	return cfg
}

// logged reports whether h logged a line at level that contains part.
func (h *logHost) logged(level, part string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, line := range h.lines {
		if strings.HasPrefix(line, level+" ") && strings.Contains(line, part) {
			return true
		}
	}
	return false
}

// While the monitoring of a provider is off, Magpie's kept cards of its
// accounts change nothing until the next round unloads them: no window is
// renewed, removed or replaced, no notification is sent, and the time of
// the last reading stays, so that the first card after the monitoring is
// on again is applied. A change of the monitoring has the loop load the
// accounts at once.
func TestUnmonitoredKeptAccountIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	t0 := round3At(10, 0, 0, 0)

	// A window whose reset passes is not renewed.
	c := &clock{t: t0}
	e, _, sender := newKeptClaudeEngine(t, c, claudeCard("3", t0, t0.Add(5*time.Minute), 5))
	e.poll(ctx, e.config(), c.t, "", false)
	sender.sent = nil
	setMonitor(e, "claude", false)
	c.t = t0.Add(6 * time.Minute)
	e.pollKept(ctx)
	if len(sender.sent) != 0 {
		t.Fatalf("sent %d notifications, the first %q", len(sender.sent), sender.sent[0].Kind)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 5 {
		t.Fatalf("5-hour window %+v", w)
	}

	// A newer card with another plan changes nothing.
	c = &clock{t: t0}
	card := claudeCard("3", t0, t0.Add(3*time.Hour), 40)
	card.Plan = "pro"
	e, h, sender := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	sender.sent = nil
	setMonitor(e, "claude", false)
	c.add(time.Minute)
	newer := host.KeptQuota{Pin: "3", ReadAt: c.t, Plan: "max", Groups: []quota.RawGroup{{Key: "claude:main", SourceLabel: "Claude", Windows: []quota.Window{
		{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 15, Reset: t0.Add(3 * time.Hour), Period: quota.FiveHours},
	}}}}
	setKept(h, newer)
	e.pollKept(ctx)
	if len(sender.sent) != 0 || !e.keptAt["3"].Equal(t0) {
		t.Fatalf("sent %d notifications, kept at %v", len(sender.sent), e.keptAt["3"])
	}
	if w := statusWindow(e, "3", quota.WindowSevenDay); w.ID == "" {
		t.Fatal("the 7-day window was removed")
	}
	// Nor does the read before a scheduled refresh note it as without a
	// card.
	e.takeKeptOnly(ctx, nil)
	if trouble := e.keptTroubleOf("3"); trouble != "" {
		t.Fatalf("trouble %q", trouble)
	}
	// No query around a reset either.
	if due, _ := e.probes(t0.Add(3*time.Hour - probeOffset)); slices.ContainsFunc(due, func(p probe) bool { return p.authIndex == "3" }) {
		t.Fatalf("probes %v", due)
	}

	// On again before the next round, the newer card is applied.
	setMonitor(e, "claude", true)
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 15 {
		t.Fatalf("5-hour window %+v", w)
	}

	// The loop loads the accounts at once when a monitoring changes.
	applied := e.config()
	setMonitor(e, "codex", !applied.Provider("codex").Monitor)
	if _, changed := e.applyPendingConfig(applied); !changed {
		t.Fatal("a changed monitoring does not start a round")
	}
}

// A scheduled refresh that the host refuses before it sends it, other
// than for a card no longer due or a busy loop, records the try with a
// failure: the round's turn goes to the next account due, and the account
// refused waits for keptRefreshGap.
func TestUnsentClaudeRefreshMakesWayForTheNextAccount(t *testing.T) {
	ctx := context.Background()
	var calls []string
	var c *clock
	e, _, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		calls = append(calls, pin)
		if pin == "3" {
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent,
				&host.Error{Method: "POST /v1/magpie/quotas/refresh", Code: "account_not_found", Message: "Magpie 没有给出这个账号的名称"})
		}
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 75), true, nil
	})
	cfg := e.config()
	e.runKeptRefresh(ctx, cfg)
	if r := e.state.KeptRefreshFor("3"); r.Tried != c.t.Unix() || r.Failures != 1 || r.Sent != 0 {
		t.Fatalf("account 3: %+v", *r)
	}
	if e.keptRoundRefreshed || !e.keptRefreshWanted || claudeError(e) == "" {
		t.Fatalf("round refreshed %v, wanted %v, account error %q", e.keptRoundRefreshed, e.keptRefreshWanted, claudeError(e))
	}
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6" || !e.keptRoundRefreshed {
		t.Fatalf("refreshed %s, round refreshed %v", got, e.keptRoundRefreshed)
	}
	// Later rounds: account 3 waits for its gap, and is tried again then.
	for range 5 {
		c.add(10 * time.Minute)
		e.poll(ctx, cfg, c.t, "", false)
		e.runKeptRefresh(ctx, cfg)
	}
	if got := strings.Join(calls, ","); got != "3,6,3" {
		t.Fatalf("refreshed %s", got)
	}
	if r := e.state.KeptRefreshFor("3"); r.Failures != 2 {
		t.Fatalf("account 3: %+v", *r)
	}
}

// A scheduled refresh the host refuses because the account was refreshed
// within its gap (host.ErrRefreshLimited) is no failure: the account shows
// no error and does not back off, the round's turn goes to the next
// account due, and the account is tried again once the gap has passed.
func TestLimitedClaudeRefreshIsNoFailure(t *testing.T) {
	ctx := context.Background()
	var calls []string
	var c *clock
	e, _, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		calls = append(calls, pin)
		if pin == "3" && len(calls) == 1 {
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent,
				fmt.Errorf("%w：3 在 9m0s 后才能再次刷新", host.ErrRefreshLimited))
		}
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 75), true, nil
	})
	cfg := e.config()
	e.runKeptRefresh(ctx, cfg)
	if r := e.state.KeptRefreshFor("3"); r.Failures != 0 || r.Sent != 0 {
		t.Fatalf("account 3: %+v", *r)
	}
	if e.keptRoundRefreshed || !e.keptRefreshWanted || claudeError(e) != "" {
		t.Fatalf("round refreshed %v, wanted %v, account error %q", e.keptRoundRefreshed, e.keptRefreshWanted, claudeError(e))
	}
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6" || !e.keptRoundRefreshed {
		t.Fatalf("refreshed %s, round refreshed %v", got, e.keptRoundRefreshed)
	}
	c.add(5 * time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6" {
		t.Fatalf("refreshed %s within the gap", got)
	}
	c.add(5 * time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6,3" {
		t.Fatalf("refreshed %s", got)
	}
	if r := e.state.KeptRefreshFor("3"); r.Failures != 0 || r.Sent == 0 {
		t.Fatalf("account 3: %+v", *r)
	}
}

// An account whose scheduled refresh the host refused for its gap
// (host.ErrRefreshLimited) is picked again once the clock is set back by
// more than the gap: the time of the refusal counts only within the gap
// on either side, as the times of sending and trying do.
func TestLimitedClaudeRefreshAfterClockSetBack(t *testing.T) {
	ctx := context.Background()
	var calls []string
	var c *clock
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		calls = append(calls, pin)
		if pin == "3" && len(calls) == 1 {
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent,
				fmt.Errorf("%w：3 在 9m0s 后才能再次刷新", host.ErrRefreshLimited))
		}
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 75), true, nil
	})
	// Magpie's reading of account 3 stays keptRefreshAge old after the
	// clock is set back.
	old := c.t.Add(-24 * time.Hour)
	h.kept[0] = claudeCard("3", old, c.t.Add(time.Hour), 40)
	e.keptAt["3"] = old
	cfg := e.config()
	e.runKeptRefresh(ctx, cfg)
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6" {
		t.Fatalf("refreshed %s", got)
	}
	c.add(-2 * time.Hour)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	if got := strings.Join(calls, ","); got != "3,6,3" {
		t.Fatalf("refreshed %s after the clock was set back", got)
	}
}

// The code of a credential problem is redacted and cut before state.json
// and the notification get it.
func TestCredentialCodeIsRedacted(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, sender := newTestEngine(t, standardHost(c), c)
	e.poll(ctx, e.config(), c.t, "", false)
	code := "account_deactivated:alice@corp.example:" + strings.Repeat("x", 300)
	err := &quota.HTTPError{Status: 403, Body: fmt.Sprintf(`{"error":{"code":%q,"message":"disabled"}}`, code)}
	e.noteQueryFailure(ctx, e.creds["1"], "fp1", err)
	st := e.state.Credentials["1"]
	if st == nil {
		t.Fatal("no credential problem")
	}
	raw, _ := json.Marshal(st)
	if strings.Contains(string(raw), "alice@corp.example") || len([]rune(st.Code)) > credentialCodeLimit+1 {
		t.Fatalf("state %s", raw)
	}
	if len(sender.sent) == 0 || strings.Contains(sender.sent[0].Body, "alice@corp.example") {
		t.Fatalf("notifications %+v", sender.sent)
	}
}

// The placeholder of an agy-cli 5-hour window that has not started has a
// made-up reset: it is not renewed when it passes, and no query around it
// is run.
func TestAgyPlaceholderIsNeitherRenewedNorProbed(t *testing.T) {
	ctx := context.Background()
	readAt := round3At(10, 0, 0, 0)
	fakeReset := readAt.Add(quota.FiveHours)
	c := &clock{t: readAt.Add(time.Minute)}
	h, e := agyHost(t, c)
	setKept(h, agyFiveHour(readAt, 100, fakeReset))
	e.pollKept(ctx)
	if v := agyView(t, e); !v.Rolling {
		t.Fatalf("target %+v", v)
	}
	if due, next := e.probes(c.t); len(due) != 0 || next.Equal(fakeReset.Add(-probeOffset)) {
		t.Fatalf("probes %v, next %v", due, next)
	}
	c.t = fakeReset.Add(5 * time.Second)
	e.pollKept(ctx)
	if v := agyView(t, e); !v.Rolling {
		t.Fatalf("target after the made-up reset %+v", v)
	}
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("%d samples", n)
	}
}

// A query that finds the same problem on a credential changed since the
// problem was recorded records the new fingerprint and holds ignition
// again, without another notification.
func TestQueryHoldsAChangedCredentialWithTheSameProblem(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, sender := newTestEngine(t, standardHost(c), c)
	e.poll(ctx, e.config(), c.t, "", false)
	cred := e.creds["1"]
	suspended := &quota.HTTPError{Status: 403, Body: `{"error":{"code":"account_deactivated","message":"disabled"}}`}
	e.noteQueryFailure(ctx, cred, "FP1", suspended)
	e.noteFingerprint(cred, "FP2")
	if e.credentialBlocked("1") {
		t.Fatal("still held after the credential changed")
	}
	sent := len(sender.sent)
	e.noteQueryFailure(ctx, cred, "FP2", suspended)
	if st := e.state.Credentials["1"]; !e.credentialBlocked("1") || st.Fingerprint != "FP2" {
		t.Fatalf("held %v, state %+v", e.credentialBlocked("1"), *st)
	}
	if len(sender.sent) != sent {
		t.Fatalf("%d more notifications", len(sender.sent)-sent)
	}
}

// A refresh answered with a card that says Magpie's last reading failed
// and has no windows removes the windows shown: its error does not say
// that Magpie's reading is shown.
func TestRefreshOfAnUnreadableCardWithoutWindows(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t.Add(-time.Hour), c.t.Add(time.Hour), 50))
	e.poll(ctx, e.config(), c.t, "", false)
	r := refreshResult{
		cards: true, answered: true, sent: true,
		card: host.KeptQuota{Pin: "3", Unreadable: true, Reason: "Claude Code failed"},
		err:  staleRefresh("读取失败：Claude Code failed", errors.New("stale")),
	}
	err := e.settleRefresh(ctx, e.creds["3"], e.keptAt["3"], r)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("5-hour window %+v", w)
	}
	if err == nil || strings.Contains(err.Error(), "已显示 Magpie 记下的读数") {
		t.Fatalf("error %v", err)
	}
}

// After an observation without a reset, the first reading of a reset 5
// hours away cannot tell whether the window has started.
func TestStartUnknownAfterAnObservationWithoutReset(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, _ := newTestEngine(t, standardHost(c), c)
	e.poll(ctx, e.config(), c.t, "", false)
	key := "codex:1:codex:main"
	e.state.Target(key).ResetObservation = &store.Observation{SeenEpoch: float64(c.t.Unix())}
	e.state.Target(key).RollingReset = false
	c.add(time.Minute)
	e.applyGroups(ctx, e.config(), e.creds["1"], []quota.RawGroup{{Key: "codex:main", SourceLabel: "GPT", Windows: []quota.Window{
		{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 100, Reset: c.t.Add(quota.FiveHours), Period: quota.FiveHours},
	}}}, quota.SourceActive, c.t, c.t, false)
	if starts := e.Status().starts[key]; starts[0] {
		t.Fatalf("start known, not started: %v", starts)
	}
}

// fakeLoad has openStores load state.json as load does.
func fakeLoad(t *testing.T, load func(*store.StateFile) (*store.State, bool, error)) {
	t.Helper()
	was := loadStateFile
	loadStateFile = load
	t.Cleanup(func() { loadStateFile = was })
}

// A state.json that cannot be read stops the run before anything is
// saved over it: supervise runs the loop again later. One that cannot be
// parsed, which the store has set aside, is logged and shown as an event.
func TestStateFileThatCannotBeRead(t *testing.T) {
	c := &clock{t: round3At(12, 0, 0, 0)}
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"language":"en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeLoad(t, func(*store.StateFile) (*store.State, bool, error) {
		return nil, false, fmt.Errorf("%w: access denied", store.ErrStateUnreadable)
	})
	lh := &logHost{fakeHost: standardHost(c)}
	lh.now = c.now
	e := New(Options{Host: lh, Version: "test", DataDir: dir, Now: c.now, Doer: lh.fakeHost})
	e.Configure(config.Default(), nil)
	if err := e.openStores(e.config()); !errors.Is(err, store.ErrStateUnreadable) || e.state != nil {
		t.Fatalf("error %v, state %v", err, e.state)
	}
	was := startupDelay
	startupDelay = time.Millisecond
	t.Cleanup(func() { startupDelay = was })
	e.run()
	if raw, _ := os.ReadFile(path); string(raw) != `{"language":"en"}` {
		t.Fatalf("state.json %s", raw)
	}
	if e.Status().Running {
		t.Fatal("running")
	}

	fakeLoad(t, func(*store.StateFile) (*store.State, bool, error) {
		return store.NewState(), true, fmt.Errorf("%w: set aside as state.json.corrupt-20261201-120000", store.ErrStateCorrupt)
	})
	e = New(Options{Host: lh, Version: "test", DataDir: dir, Now: c.now, Doer: lh.fakeHost})
	e.Configure(config.Default(), nil)
	if err := e.openStores(e.config()); err != nil || e.state == nil {
		t.Fatalf("error %v", err)
	}
	if !lh.logged("error", "corrupt-20261201-120000") {
		t.Fatalf("log %v", lh.lines)
	}
	found := false
	for _, ev := range e.Status().Events {
		found = found || ev.Level == "error" && strings.Contains(ev.Message, "corrupt-20261201-120000")
	}
	if !found {
		t.Fatalf("events %+v", e.Status().Events)
	}
}

// Two unnamed accounts of a provider whose masked emails are the same get
// numbers in the order of their pins.
func TestSameMaskedSuffixesGetNumbers(t *testing.T) {
	c := &clock{t: round3At(12, 0, 0, 0)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	h.auths = []authEntry{
		{ID: "c.json", AuthIndex: "12", Name: "c.json", Provider: "codex", Email: "nick@example.org"},
		{ID: "a.json", AuthIndex: "2", Name: "a.json", Provider: "codex", Email: "jack@example.com"},
		{ID: "b.json", AuthIndex: "7", Name: "b.json", Provider: "codex", Email: "rick@example.net"},
		{ID: "d.json", AuthIndex: "9", Name: "d.json", Provider: "codex", Email: "bob@example.net"},
	}
	if _, err := e.loadCreds(context.Background(), e.config()); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for pin, cred := range e.creds {
		got[pin] = accountLabel(cred)
	}
	want := map[string]string{"2": "GPT#ck", "7": "GPT#ck#2", "12": "GPT#ck#3", "9": "GPT#ob"}
	if !maps.Equal(got, want) {
		t.Fatalf("labels %v", got)
	}
}

// A passive sample whose write fails stays to be written: the same
// reading later is written, and a failed flush keeps its samples.
func TestFailedSampleWriteIsRetried(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	dir := t.TempDir()
	lh := &logHost{fakeHost: standardHost(c)}
	e, _ := newTestEngineIn(t, lh.fakeHost, c, dir)
	e.host = lh
	if _, err := e.loadCreds(ctx, e.config()); err != nil {
		t.Fatal(err)
	}
	cred := e.creds["1"]
	histDir := filepath.Join(dir, "history")
	// breakHistory sets the history directory aside, and has a file in
	// its place, so that no sample can be written; fixHistory puts it
	// back.
	breakHistory := func() {
		if err := os.MkdirAll(histDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(histDir, histDir+".aside"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(histDir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fixHistory := func() {
		if err := os.Remove(histDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(histDir+".aside", histDir); err != nil {
			t.Fatal(err)
		}
	}
	reset := c.t.Add(3 * time.Hour)
	reading := func(remaining float64) []quota.RawGroup {
		return []quota.RawGroup{{Key: "codex:main", SourceLabel: "GPT", Windows: []quota.Window{{
			ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Period: quota.FiveHours, Remaining: remaining, Reset: reset}}}}
	}
	samples := func() int {
		records, _ := e.history.Query(c.t.Add(-time.Hour), c.t.Add(time.Hour))
		n := 0
		for _, r := range records {
			if r.Kind == "s" && r.Group == "codex:1:codex:main" {
				n++
			}
		}
		return n
	}
	breakHistory()
	e.applyGroups(ctx, e.config(), cred, reading(40), quota.SourcePassive, c.t, c.t, false)
	if !lh.logged("warn", "写入历史记录失败") {
		t.Fatalf("log %v", lh.lines)
	}
	fixHistory()
	c.add(2 * time.Minute)
	e.applyGroups(ctx, e.config(), cred, reading(40), quota.SourcePassive, c.t, c.t, false)
	e.flushSamples(c.t, true)
	if n := samples(); n != 1 {
		t.Fatalf("%d samples", n)
	}

	// A sample waiting in the minute whose flush fails stays.
	c.add(10 * time.Second)
	e.applyGroups(ctx, e.config(), cred, reading(30), quota.SourcePassive, c.t, c.t, false)
	if len(e.pendingSamp) != 1 {
		t.Fatalf("pending %v", e.pendingSamp)
	}
	breakHistory()
	lh.mu.Lock()
	lh.lines = nil
	lh.mu.Unlock()
	e.flushSamples(c.t, true)
	if len(e.pendingSamp) != 1 || !lh.logged("warn", "写入历史记录失败") {
		t.Fatalf("pending %v, log %v", e.pendingSamp, lh.lines)
	}
	fixHistory()
	e.flushSamples(c.t, true)
	if n := samples(); len(e.pendingSamp) != 0 || n != 2 {
		t.Fatalf("pending %v, %d samples", e.pendingSamp, n)
	}
}

// panicHost panics when the account list is read.
type panicHost struct{ *fakeHost }

func (p *panicHost) Accounts(context.Context) ([]host.Account, error) { panic("boom") }

// A run that panics leaves no goroutine behind, as supervise runs it
// again after each panic.
func TestRunPanicLeavesNoGoroutine(t *testing.T) {
	was := startupDelay
	startupDelay = time.Millisecond
	t.Cleanup(func() { startupDelay = was })
	c := &clock{t: round3At(12, 0, 0, 0)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	e.host = &panicHost{fakeHost: h}
	before := runtime.NumGoroutine()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic")
			}
		}()
		e.run()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("%d goroutines, %d before", n, before)
	}
}

// listFailHost fails to read the account list while fail is set.
type listFailHost struct {
	*fakeHost
	fail bool
}

func (h *listFailHost) Accounts(ctx context.Context) ([]host.Account, error) {
	if h.fail {
		return nil, errors.New("gateway down")
	}
	return h.fakeHost.Accounts(ctx)
}

// A query of one account that cannot read the account list keeps the
// errors of the other accounts.
func TestSingleAccountListFailureKeepsOtherErrors(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(12, 0, 0, 0)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	lf := &listFailHost{fakeHost: h}
	e.host = lf
	e.poll(ctx, e.config(), c.t, "", false)
	e.mu.Lock()
	e.pollErrs["2"] = "HTTP 401"
	e.mu.Unlock()
	lf.fail = true
	e.poll(ctx, e.config(), c.t, "1", true)
	e.mu.Lock()
	errs := maps.Clone(e.pollErrs)
	e.mu.Unlock()
	if errs["2"] != "HTTP 401" || errs[""] == "" {
		t.Fatalf("errors %v", errs)
	}
}

// A sample keeps the time of its reading when it is written later: an
// active sample whose write failed, written once the history works again,
// and a passive sample that waited for its minute.
func TestLateSampleKeepsItsTime(t *testing.T) {
	ctx := context.Background()
	t0 := round3At(12, 0, 0, 0)
	c := &clock{t: t0}
	e, _ := newTestEngine(t, standardHost(c), c)
	if _, err := e.loadCreds(ctx, e.config()); err != nil {
		t.Fatal(err)
	}
	cred := e.creds["1"]
	reset := t0.Add(3 * time.Hour)
	reading := func(remaining float64) []quota.RawGroup {
		return []quota.RawGroup{{Key: "codex:main", SourceLabel: "GPT", Windows: []quota.Window{{
			ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Period: quota.FiveHours, Remaining: remaining, Reset: reset}}}}
	}
	times := func() []time.Time {
		records, err := e.history.Query(t0.Add(-time.Hour), t0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var out []time.Time
		for _, r := range records {
			if r.Kind == "s" && r.Group == "codex:1:codex:main" {
				out = append(out, time.Unix(r.Time, 0))
			}
		}
		return out
	}
	// A directory in place of the day file fails the write.
	day := filepath.Join(e.history.Dir, t0.UTC().Format("2006-01-02")+".jsonl")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	e.applyGroups(ctx, e.config(), cred, reading(80), quota.SourceActive, t0, t0, false)
	if err := os.Remove(day); err != nil {
		t.Fatal(err)
	}
	c.add(20 * time.Minute)
	e.flushSamples(c.t, false)
	if got := times(); len(got) != 1 || !got[0].Equal(t0) {
		t.Errorf("retried active sample at %v, want %v", got, t0)
	}

	c.add(10 * time.Second)
	read := c.t
	e.applyGroups(ctx, e.config(), cred, reading(70), quota.SourcePassive, read, read, false)
	c.add(2 * time.Minute)
	e.flushSamples(c.t, false)
	if got := times(); len(got) != 2 || !got[1].Equal(read) {
		t.Errorf("samples at %v, want the passive one at %v", got, read)
	}
}
