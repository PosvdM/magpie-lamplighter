package engine

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover a Claude account, whose quota comes only
// from Magpie: Lamplighter reads no Claude credential and queries no
// Claude vendor.

// claudeCard is a kept card of the Claude account pin read at at, with a
// 5-hour window that resets at reset and a 7-day window.
func claudeCard(pin string, at, reset time.Time, remaining float64) host.KeptQuota {
	return host.KeptQuota{Pin: pin, ReadAt: at, Groups: []quota.RawGroup{{
		Key: "claude:main", SourceLabel: "Claude",
		Windows: []quota.Window{
			{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: remaining, Reset: reset, Period: quota.FiveHours},
			{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: 50, Reset: at.Add(3 * 24 * time.Hour), Period: quota.SevenDays},
		},
	}}}
}

// statusWindow is the window id of account pin in the status.
func statusWindow(e *Engine, pin, id string) WindowStatus {
	for _, a := range e.Status().Accounts {
		if a.AuthIndex != pin {
			continue
		}
		for _, g := range a.Groups {
			for _, w := range g.Windows {
				if w.ID == id {
					return w
				}
			}
		}
	}
	return WindowStatus{}
}

// No Claude request reaches a vendor, and no Claude credential is read:
// the fake host fails every Credential of the Claude account.
func TestClaudeReadsOnlyMagpie(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.credErrs = map[string]error{"3": errors.New("the Claude credential was read")}
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	c.add(5 * time.Minute)
	e.poll(ctx, e.config(), c.t, "3", true)
	if err := e.refreshCred(ctx, e.config(), e.creds["3"]); err != nil {
		t.Fatal(err)
	}
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "3" && (a.Error != "" || len(a.Groups) == 0) {
			t.Fatalf("Claude account %+v", a)
		}
	}
	for _, req := range h.requests {
		if req.URL != claudeKeptURL && !strings.Contains(req.URL, "chatgpt.com") {
			t.Fatalf("request to %s", req.URL)
		}
	}
	if h.requestsTo(claudeKeptURL) == 0 {
		t.Fatal("Magpie's kept card was not read")
	}
}

// A window whose reset has passed while Magpie kept the reading from
// before it is full, with no reset, from the reset on: in the status, the
// history and ignition. The reading time stays Magpie's.
func TestClaudeWindowRenewsAfterItsReset(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	read := c.t.Add(-time.Hour)
	reset := c.t.Add(time.Hour)
	h.kept = []host.KeptQuota{claudeCard("3", read, reset, 30)}
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.Enabled = false
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 30 || !w.Reset.Equal(reset) {
		t.Fatalf("before the reset: %+v", w)
	}

	// Before the reset, nothing changes.
	c.add(30 * time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 30 {
		t.Fatalf("renewed before its reset: %+v", w)
	}

	// After it, the kept card, still the same, does not hold the window
	// back.
	c.add(time.Hour)
	e.pollKept(ctx)
	w := statusWindow(e, "3", quota.WindowFiveHour)
	if w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("after the reset: %+v", w)
	}
	if week := statusWindow(e, "3", quota.WindowSevenDay); week.Remaining != 50 {
		t.Fatalf("the 7-day window changed: %+v", week)
	}
	if !e.keptAt["3"].Equal(read) {
		t.Fatalf("the reading time moved to %s", e.keptAt["3"])
	}
	// A scheduled round renews it too, and asks Magpie nothing while the
	// reading is younger than keptRefreshAge.
	c.add(5 * time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 || len(h.refreshed) != 0 {
		t.Fatalf("after a round: %+v, refreshed %v", w, h.refreshed)
	}
	// A new reading of Magpie takes over.
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(4*time.Hour), 80)}
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 80 || w.Reset.IsZero() {
		t.Fatalf("after a new reading: %+v", w)
	}
}

// The renewed window lets ignition start the new cycle of an idle account
// whose kept reading Magpie no longer updates.
func TestRenewedClaudeWindowIsIgnited(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := claudeIgnitionHost(c, nil)
	h.keptOnly = true
	read := c.t.Add(-4 * time.Hour)
	h.kept = []host.KeptQuota{claudeCard("3", read, c.t.Add(-time.Minute), 10)}
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("window %+v", w)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 || h.executed[0].Account != "3" {
		t.Fatalf("executed %+v", h.executed)
	}
}

// A scheduled round has Magpie refresh a Claude account whose kept reading
// is keptRefreshAge old, one account per round; refreshes that bring no
// new reading back off, and a card whose last reading failed waits
// keptRefreshAge.
func TestOldClaudeReadingIsRefreshed(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.auths = append(h.auths, authEntry{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"})
	old := c.t.Add(-keptRefreshAge - time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", old, c.t.Add(time.Hour), 40), claudeCard("6", c.t.Add(-time.Hour), c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	poll := func(d time.Duration) {
		c.add(d)
		e.poll(ctx, cfg, c.t, "", false)
		e.runKeptRefresh(ctx, cfg, time.Time{})
	}
	poll(0)
	if strings.Join(renew.refreshed, ",") != "3" {
		t.Fatalf("refreshed %v, want [3]", renew.refreshed)
	}
	// The refresh brought no new reading: the next one waits
	// scheduledRenewGap, then twice as long.
	poll(scheduledRenewGap - time.Minute)
	if len(renew.refreshed) != 1 {
		t.Fatalf("refreshed %v within the gap", renew.refreshed)
	}
	poll(2 * time.Minute)
	if len(renew.refreshed) != 2 {
		t.Fatalf("refreshed %v after the gap", renew.refreshed)
	}
	poll(2*scheduledRenewGap - time.Minute)
	if len(renew.refreshed) != 2 {
		t.Fatalf("refreshed %v within the doubled gap", renew.refreshed)
	}
	poll(2 * time.Minute)
	if len(renew.refreshed) != 3 {
		t.Fatalf("refreshed %v after the doubled gap", renew.refreshed)
	}

	// A refresh that brings a new reading ends the back-off; the account
	// then waits for its reading to grow old again.
	renew.refresh = func(_ context.Context, pin string) error {
		h.kept = []host.KeptQuota{claudeCard(pin, c.t, c.t.Add(time.Hour), 70), h.kept[1]}
		return nil
	}
	poll(4*scheduledRenewGap + time.Minute)
	if len(renew.refreshed) != 4 || statusWindow(e, "3", quota.WindowFiveHour).Remaining != 70 || e.state.KeptRefreshFor("3").Failures != 0 {
		t.Fatalf("refreshed %v, window %+v", renew.refreshed, statusWindow(e, "3", quota.WindowFiveHour))
	}
	h.kept[1] = claudeCard("6", c.t, c.t.Add(time.Hour), 40)
	poll(keptRefreshAge - time.Hour)
	if len(renew.refreshed) != 4 {
		t.Fatalf("refreshed %v before the reading grew old", renew.refreshed)
	}

	// Both readings old: one account per round.
	renew.refreshed = nil
	renew.refresh = nil
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-keptRefreshAge), c.t, 40), claudeCard("6", c.t.Add(-keptRefreshAge), c.t, 40)}
	poll(2 * time.Hour)
	if len(renew.refreshed) != 1 {
		t.Fatalf("refreshed %v in one round", renew.refreshed)
	}
	poll(5 * time.Minute)
	if slices.Sort(renew.refreshed); strings.Join(renew.refreshed, ",") != "3,6" {
		t.Fatalf("refreshed %v over two rounds", renew.refreshed)
	}

	// A card whose last reading failed is refreshed once per
	// keptRefreshAge.
	renew.refreshed = nil
	bad := claudeCard("6", c.t.Add(-2*keptRefreshAge), c.t, 40)
	bad.Unreadable = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 40), bad}
	e.state.KeptRefresh = nil
	poll(5 * time.Minute)
	poll(scheduledRenewGap + time.Minute)
	poll(2*scheduledRenewGap + time.Minute)
	if strings.Join(renew.refreshed, ",") != "6" {
		t.Fatalf("refreshed %v, want one refresh of the unreadable card", renew.refreshed)
	}
	// By then the reading of account 3 has grown old too: one round each.
	poll(keptRefreshAge)
	poll(5 * time.Minute)
	if slices.Sort(renew.refreshed); strings.Join(renew.refreshed, ",") != "3,6,6" {
		t.Fatalf("refreshed %v after keptRefreshAge", renew.refreshed)
	}

	// Ignition's queries never refresh. The card of account 6 says that
	// Magpie could not read it, which is the query's error.
	renew.refreshed = nil
	e.state.KeptRefresh = nil
	if err := e.queryCred(ctx, cfg, e.creds["6"], false); err == nil || !strings.Contains(err.Error(), "Magpie 上次读取这个账号的额度失败") {
		t.Fatalf("err = %v", err)
	}
	if len(renew.refreshed) != 0 {
		t.Fatalf("an ignition query refreshed %v", renew.refreshed)
	}
}

// The confirmation of a Claude ignition reads Magpie's kept card again
// and never has Magpie refresh.
func TestClaudeIgnitionIsConfirmedFromTheKeptCard(t *testing.T) {
	old := confirmDelays
	confirmDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { confirmDelays = old }()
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
	// The response has no quota headers.
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		ignited = true
		return host.ModelResponse{StatusCode: 200, Header: http.Header{}}, nil
	}
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	reads := h.requestsTo(claudeKeptURL)
	e.performDue(ctx, cfg)
	ts := e.state.Target("claude:3:claude:main")
	if len(h.executed) != 1 || ts.LastSuccessEpoch == 0 || ts.ConsecutiveFailures != 0 {
		t.Fatalf("%d ignitions, target %+v", len(h.executed), ts)
	}
	if h.requestsTo(claudeKeptURL) == reads || len(h.refreshed) != 0 {
		t.Fatalf("confirmation: %d kept readings, refreshed %v", h.requestsTo(claudeKeptURL)-reads, h.refreshed)
	}
}

// Lamplighter reads no Claude credential to tell a new sign-in. After an
// ignition found the credential rejected, a newer kept reading, which
// shows that Claude Code works with the account again, lets ignition try
// again; a suspension waits for a manual ignition that works.
func TestClaudeCredentialProblemsWithoutACredential(t *testing.T) {
	authErr := &host.Error{Code: "host_call_failed", Status: 401,
		Message: `{"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired."}}`}
	for _, tc := range []struct {
		name    string
		err     error
		resumes bool
	}{{"rejected", authErr, true}, {"suspended", tosError, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
			h := claudeIgnitionHost(c, nil)
			fail := true
			success := h.execute
			h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
				if fail {
					return host.ModelResponse{}, tc.err
				}
				return success(req)
			}
			e, _ := newTestEngine(t, h, c)
			ctx := context.Background()
			cfg := e.config()
			cfg.Providers["codex"] = config.Provider{}
			e.Configure(cfg, nil)
			e.poll(ctx, cfg, c.t, "", false)
			e.performDue(ctx, cfg)
			if len(h.executed) != 1 || !e.credentialBlocked("3") {
				t.Fatalf("%d ignitions, state %+v", len(h.executed), e.state.Credentials["3"])
			}
			// The same reading time changes nothing.
			e.performDue(ctx, cfg)
			if len(h.executed) != 1 {
				t.Fatal("ignition tried again without a new reading")
			}
			c.add(5 * time.Minute)
			e.poll(ctx, cfg, c.t, "", false)
			if e.credentialBlocked("3") != !tc.resumes {
				t.Fatalf("blocked = %v after a new reading", e.credentialBlocked("3"))
			}
			fail = false
			if tc.resumes {
				e.performDue(ctx, cfg)
				if len(h.executed) != 2 || e.credentialBlocked("3") {
					t.Fatalf("%d ignitions, state %+v", len(h.executed), e.state.Credentials["3"])
				}
				return
			}
			if err := e.igniteTarget(ctx, cfg, claudeTarget(t, e), true); err != nil {
				t.Fatal(err)
			}
			if e.credentialBlocked("3") {
				t.Fatalf("state %+v after a manual ignition", e.state.Credentials["3"])
			}
		})
	}
}

// A manual refresh that the host refuses because the account was
// refreshed within the last ten minutes says so, and still shows Magpie's
// last reading.
func TestManualClaudeRefreshTooSoon(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-time.Hour), c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	renew.refresh = func(context.Context, string) error { return host.ErrRefreshLimited }
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	err := manualRefresh(e, "3")
	if err == nil || !strings.Contains(err.Error(), errRefreshLimitedReason) {
		t.Fatalf("err = %v", err)
	}
	if strings.Join(renew.refreshed, ",") != "3" || statusWindow(e, "3", quota.WindowFiveHour).Remaining != 40 {
		t.Fatalf("refreshed %v, window %+v", renew.refreshed, statusWindow(e, "3", quota.WindowFiveHour))
	}
}
