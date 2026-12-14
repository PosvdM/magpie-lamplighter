package engine

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover the fifth review of 0.1.17.

// signedOutClaude is newKeptClaudeEngine whose Claude account 3 Magpie
// read at read, then at a minute past 12:00 asked to sign in again.
func signedOutClaude(t *testing.T, read time.Time) (*Engine, *fakeHost, *clock) {
	t.Helper()
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", read, c.t.Add(time.Hour), 40))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	c.add(time.Minute)
	setKept(h, signInLapsed())
	e.pollKept(ctx)
	return e, h, c
}

// stillSignedOut fails unless account 3 still has the trouble Magpie's
// sign-in card left: held ignition, a credential problem and no window.
func stillSignedOut(t *testing.T, e *Engine, when string) {
	t.Helper()
	if e.keptTroubleOf("3") == "" || claudeHeld(t, e) != heldUnread || !e.credentialBlocked("3") {
		t.Fatalf("%s: trouble %q, held %q, credential %+v", when, e.keptTroubleOf("3"), claudeHeld(t, e), e.state.Credentials["3"])
	}
	if u, _ := e.unreadOfLocked("3"); u != unreadSignIn {
		t.Fatalf("%s: unread %q", when, u)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 0 || !w.Reset.IsZero() {
		t.Fatalf("%s: window %+v", when, w)
	}
}

// A good card older than the latest one Lamplighter took changes nothing
// of what Magpie said since: the sign-in Magpie asks for, the held
// ignition and the removed windows stay, through the kept quotas and a
// tracked query, which reports the trouble. A later reading ends them.
func TestOlderGoodCardLeavesTheTrouble(t *testing.T) {
	read := round3At(11, 56, 0, 0)
	e, h, c := signedOutClaude(t, read)
	ctx := context.Background()
	cfg := e.config()
	stillSignedOut(t, e, "signed out")
	setKept(h, claudeCard("3", read.Add(-time.Hour), c.t.Add(time.Hour), 70))
	e.pollKept(ctx)
	stillSignedOut(t, e, "older card in the kept quotas")
	if err := e.queryCredWith(ctx, cfg, e.creds["3"], true, nil, queryScheduled); err == nil {
		t.Fatal("the query of the older card found no trouble")
	}
	stillSignedOut(t, e, "older card in a query")

	c.add(time.Minute)
	setKept(h, claudeCard("3", c.t, c.t.Add(time.Hour), 70))
	e.pollKept(ctx)
	if e.keptTroubleOf("3") != "" || claudeHeld(t, e) != "" || e.credentialBlocked("3") {
		t.Fatalf("later card: trouble %q, held %q, credential %+v", e.keptTroubleOf("3"), claudeHeld(t, e), e.state.Credentials["3"])
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 {
		t.Fatalf("later card: window %+v", w)
	}
}

// Magpie's answer to a scheduled refresh that runs while the account
// is signed out, a good card older than the latest one taken, changes
// nothing either; nor does the same card in the kept quotas while the
// refresh runs (keptLocked).
func TestOlderCardOfARefreshLeavesTheTrouble(t *testing.T) {
	var c *clock
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t.Add(-keptRefreshAge-time.Hour), c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	c.add(time.Minute)
	h.mu.Lock()
	h.kept[0] = signInLapsed()
	h.mu.Unlock()
	e.pollKept(ctx)
	stillSignedOut(t, e, "signed out")
	e.state.KeptRefreshFor("6").Tried = c.t.Unix()
	e.state.KeptRefreshFor("3").Tried = c.t.Add(-20 * time.Hour).Unix()
	if !e.startKeptRefresh(ctx) || e.keptJob == nil || e.keptJob.cred.AuthIndex != "3" {
		t.Fatal("no refresh of account 3 runs")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	h.mu.Lock()
	h.kept[0] = r.card
	h.mu.Unlock()
	e.pollKept(ctx)
	stillSignedOut(t, e, "older card while the refresh runs")
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent || out.err == nil {
		t.Fatalf("outcome %+v", out)
	}
	stillSignedOut(t, e, "older card of the refresh")
}

// Only a card older than the latest one is left out: the same card, back
// after Magpie had none of the account, ends the trouble, and ignition
// goes on.
func TestSameCardBackAfterNoCardResumesIgnition(t *testing.T) {
	read := round3At(11, 56, 0, 0)
	c := &clock{t: round3At(12, 0, 0, 0)}
	card := claudeCard("3", read, c.t.Add(time.Hour), 40)
	e, h, _ := newKeptClaudeEngine(t, c, card)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	c.add(time.Minute)
	setKept(h)
	e.pollKept(ctx)
	if e.keptTroubleOf("3") != errNoKeptCard.Error() || claudeHeld(t, e) != heldUnread {
		t.Fatalf("no card: trouble %q, held %q", e.keptTroubleOf("3"), claudeHeld(t, e))
	}
	c.add(time.Minute)
	setKept(h, card)
	e.pollKept(ctx)
	if e.keptTroubleOf("3") != "" || claudeHeld(t, e) != "" || claudeError(e) != "" {
		t.Fatalf("card back: trouble %q, held %q, error %q", e.keptTroubleOf("3"), claudeHeld(t, e), claudeError(e))
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("card back: window %+v", w)
	}
}

// agy's placeholder, a full 5-hour window whose reset is made up 5 hours
// after Magpie's reading, plans no ignition: read at 07:03 with a reset at
// 12:03, the target is due at the 12:00 slot plus grace_seconds, not after
// the made-up reset.
func TestAgyPlaceholderResetPlansNothing(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(7, 11, 0)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 3
	e.Configure(cfg, nil)
	cfg = e.config()
	setKept(h, agyFiveHour(at(7, 3, 0), 100, at(12, 3, 0)))
	e.pollKept(ctx)
	if v := agyView(t, e); !v.Reset.IsZero() || !v.NextDue.Equal(at(12, 0, 3).UTC()) {
		t.Fatalf("placeholder: reset %v, next due %v, want 12:00:03", v.Reset, v.NextDue.In(shanghai))
	}
	c.t = at(12, 0, 3)
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("%d requests at 12:00:03", len(h.executed))
	}
}

// A state.json of a version before closed_slot_epoch with a failure at
// 12:04:30 whose retry at 12:09:30 gave up the 12:00 slot, loaded at
// 12:09:31: the slot stays given up, and the target waits for 17:00.
func TestOldStateKeepsTheSlotItGaveUp(t *testing.T) {
	old := confirmDelays
	confirmDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { confirmDelays = old })
	ctx := context.Background()
	c := &clock{t: round3At(12, 9, 31, 0)}
	h := claudeIgnitionHost(c, nil)
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", round3At(11, 58, 0, 0), time.Time{}, 100)}
	dir := t.TempDir()
	epochOf := func(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }
	state := `{"scheduler":{"claude:3:claude:main":{"last_attempt_epoch":` + epochOf(round3At(12, 4, 30, 0)) +
		`,"last_error":"connection reset","last_failure_epoch":` + epochOf(round3At(12, 4, 30, 0)) +
		`,"consecutive_failures":1,"retry_at_epoch":` + epochOf(round3At(12, 9, 30, 0)) +
		`,"plan_slot_epoch":` + epochOf(round3At(17, 0, 0, 0)) + `,"plan_due_epoch":` + epochOf(round3At(17, 0, 0, 0)) + `}}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := newTestEngineIn(t, h, c, dir)
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	cfg = e.config()
	e.poll(ctx, cfg, c.t, "", false)
	e.performDue(ctx, cfg)
	if n := claudeRequests(h); n != 0 {
		t.Fatalf("sent within the slot given up: %d requests", n)
	}
	if due := claudeNextDue(t, e); !due.Equal(round3At(17, 0, 0, 0)) {
		t.Fatalf("next due %v, want 17:00", due.In(shanghai))
	}
	if ts := e.state.Target("claude:3:claude:main"); ts.ClosedSlotEpoch != float64(round3At(12, 0, 0, 0).Unix()) {
		t.Fatalf("target %+v", ts)
	}
}
