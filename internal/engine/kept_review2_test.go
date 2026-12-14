package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover the second review of how Lamplighter
// trusts Magpie's kept card of a Claude account.

// claudeRecords counts the history records of the Claude account 3.
func claudeRecords(t *testing.T, e *Engine) int {
	t.Helper()
	e.flushSamples(e.now(), true)
	records, err := e.history.Query(time.Unix(0, 0), e.now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range records {
		if strings.HasPrefix(r.Group, "claude:3:") {
			n++
		}
	}
	return n
}

// claudeError is the error the status shows for the Claude account 3.
func claudeError(e *Engine) string {
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "3" {
			return a.Error
		}
	}
	return "no account"
}

// The windows of a card whose last reading failed are no reading, also
// for the first card after a restart: they go to no history, total,
// notification or ignition, and the windows of the last good reading stay.
func TestUnreadableClaudeCardIsNoReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	// Magpie renewed the windows itself after their reset (elapsed).
	bad := claudeCard("3", c.t.Add(-6*time.Hour), time.Time{}, 100)
	bad.Unreadable, bad.Reason = true, "usage endpoint answered 429"
	e, h, sender := newKeptClaudeEngine(t, c, bad)
	ctx := context.Background()
	cfg := e.config()
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll, SevenDay: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = cfg
	e.poll(ctx, cfg, c.t, "", false)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("window of an unreadable card: %+v", w)
	}
	if n := claudeRecords(t, e); n != 0 {
		t.Fatalf("%d history records", n)
	}
	if !strings.Contains(claudeError(e), "429") {
		t.Fatalf("error %q", claudeError(e))
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}

	// A good reading, then a failed card read later with full windows.
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(2*time.Hour), 10)}
	c.add(time.Minute)
	e.pollKept(ctx)
	sent, records := len(sender.sent), claudeRecords(t, e)
	if records == 0 || claudeError(e) != "" {
		t.Fatalf("good reading: %d records, error %q", records, claudeError(e))
	}
	bad = claudeCard("3", c.t, time.Time{}, 100)
	bad.Unreadable, bad.Reason = true, "usage endpoint answered 429"
	h.kept = []host.KeptQuota{bad}
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 10 {
		t.Fatalf("window %+v", w)
	}
	if len(sender.sent) != sent || claudeRecords(t, e) != records {
		t.Fatalf("notified %+v, %d records", sender.sent[sent:], claudeRecords(t, e))
	}
}

// A card with only an error shows its error at once, before the next
// round; and when Magpie gives the reading from before the error again,
// with the same reading time, its windows return.
func TestErrorOnlyClaudeCardShowsAtOnceAndTheSameReadingReturns(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	good := claudeCard("3", c.t, c.t.Add(time.Hour), 40)
	e, h, _ := newKeptClaudeEngine(t, c, good)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" || !strings.Contains(claudeError(e), "signed out") {
		t.Fatalf("window %+v, error %q", w, claudeError(e))
	}
	h.kept = []host.KeptQuota{good}
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 || claudeError(e) != "" {
		t.Fatalf("window %+v, error %q", w, claudeError(e))
	}
}

// A full 5-hour window without a reset, read while the reset of the
// window's last reading with one is still to come, waits for that reset:
// Magpie failed to read the reset, and the window shown stays (see
// TestFullClaudeWindowOfAnUnknownResetIsNoReset). After it, or without
// such a reading, the window has not started and is ignited.
func TestFullClaudeWindowBeforeItsKnownResetWaits(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(5*time.Hour), 40))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(time.Minute), time.Time{}, 100)}
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("window %+v", w)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}
	// After the reset, on the 17:00 slot.
	c.add(5 * time.Hour)
	e.pollKept(ctx)
	if held := claudeHeld(t, e); held != "" {
		t.Fatalf("held %q after the reset", held)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("executed %+v", h.executed)
	}

	// After a restart nothing tells the earlier reset.
	fresh, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 100))
	fresh.poll(ctx, fresh.config(), c.t, "", false)
	if held := claudeHeld(t, fresh); held != "" {
		t.Fatalf("held %q after a restart", held)
	}
}

// A newer card without a failure and without any window Lamplighter
// reads removes the account's windows; it is no missing card.
func TestClaudeCardWithoutWindowsRemovesThem(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(time.Hour), 40))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	h.kept = []host.KeptQuota{{Pin: "3", ReadAt: c.t.Add(time.Minute)}}
	c.add(time.Minute)
	e.pollKept(ctx)
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "3" && (len(a.Groups) != 0 || a.Error != "") {
			t.Fatalf("groups %+v, error %q", a.Groups, a.Error)
		}
	}
}

// sendHost is renewHost with a RefreshKept that takes 20 seconds of its
// clock before it tells that it sends (host.BeforeSend), and checks the
// state.json on disk then; with unsent, the refresh then fails as not
// sent. With delay it first waits that long in real time. A refresh
// whose host.BeforeSend fails is not sent.
type sendHost struct {
	*renewHost
	c         *clock
	dir       string
	unsent    bool
	delay     time.Duration
	onDisk    []int64
	sentAts   []int64
	sentTimes []time.Time
}

func (h *sendHost) RefreshKept(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
	time.Sleep(h.delay)
	h.c.add(20 * time.Second)
	if err := host.BeforeSend(ctx); err != nil {
		return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, err)
	}
	h.sentAts = append(h.sentAts, h.c.t.Unix())
	h.sentTimes = append(h.sentTimes, h.c.t)
	state, _, err := (&store.StateFile{Path: filepath.Join(h.dir, "state.json")}).Load()
	if err != nil {
		return host.KeptQuota{}, false, err
	}
	h.onDisk = append(h.onDisk, state.KeptRefreshFor(pin).Sent)
	if h.unsent {
		return host.KeptQuota{}, false, fmt.Errorf("%w: refused", host.ErrRefreshUnsent)
	}
	h.refreshed = append(h.refreshed, pin)
	h.c.add(time.Minute)
	return keptClaude(pin, h.c.t, 40), true, nil
}

// A Claude refresh is in state.json before it is sent, at a time no
// earlier than it is sent, and recorded at the time it is sent; one that
// turns out not to have been sent is taken back.
func TestClaudeRefreshIsSavedBeforeItIsSent(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir}
	e.host = sh
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	if len(sh.onDisk) != 1 || sh.onDisk[0] < sh.sentAts[0] || sh.onDisk[0] > sh.sentAts[0]+int64(keptSaveLimit/time.Second) ||
		e.state.KeptRefreshFor("3").Sent != sh.sentAts[0] {
		t.Fatalf("sent at %v, on disk %v, recorded %d", sh.sentAts, sh.onDisk, e.state.KeptRefreshFor("3").Sent)
	}

	c.add(keptSendGap)
	sh.unsent = true
	previous := e.state.KeptRefreshFor("3").Sent
	if err := manualRefresh(e, "3"); err == nil {
		t.Fatal("no error")
	}
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	if e.state.KeptRefreshFor("3").Sent != previous || state.KeptRefreshFor("3").Sent != previous {
		t.Fatalf("recorded %d, on disk %d, want %d", e.state.KeptRefreshFor("3").Sent, state.KeptRefreshFor("3").Sent, previous)
	}
}

// A kept card with a confirming 5-hour window confirms no ignition while
// it says that Magpie's last attempt to read the account failed.
func TestClaudeIgnitionIsNotConfirmedByAnUnreadableCard(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t.Add(-4*time.Hour), c.t.Add(-time.Minute), 10))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	answer := h.execute
	h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
		resp, err := answer(req)
		card := claudeCard("3", c.t.Add(time.Second), c.t.Add(5*time.Hour), 99)
		card.Unreadable, card.Reason = true, "usage endpoint answered 429"
		h.kept = []host.KeptQuota{card}
		return resp, err
	}
	var chosen target
	for _, t := range e.collectTargets(e.config()) {
		if t.group.AuthIndex == "3" {
			chosen = t
		}
	}
	if err := e.igniteTarget(ctx, e.config(), chosen, false); !errors.Is(err, ignite.ErrNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
}

// A manual refresh of every account refreshes the expired Codex sign-in
// whatever the Claude accounts listed before it take: they are queried
// after it.
func TestClaudeRefreshLeavesTheCodexRenewalItsTime(t *testing.T) {
	shortManualBudget(t, 600*time.Millisecond, 200*time.Millisecond)
	e, h, renew, c := newRenewEngine(t)
	i := slices.IndexFunc(h.auths, func(a authEntry) bool { return a.AuthIndex == "3" })
	claude := h.auths[i]
	h.auths = append([]authEntry{claude}, slices.Delete(h.auths, i, i+1)...)
	h.kept = []host.KeptQuota{keptCodex("1", c.t.Add(-time.Hour), 70), keptClaude("3", c.t.Add(-time.Hour), 47)}
	var renewed []string
	renew.refresh = func(ctx context.Context, pin string) error {
		if pin == "3" {
			<-ctx.Done()
			return ctx.Err()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		renewed = append(renewed, pin)
		return nil
	}
	if err := manualRefresh(e, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(renewed, "1") {
		t.Fatalf("renewed %v, asked %v", renewed, renew.refreshed)
	}
}

// The alerts on the same kept reading, processed again later, count it as
// seen when Magpie read it: a recovery does not report an old reading as
// the last one before the reset.
func TestRepeatedClaudeReadingKeepsItsTime(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	read := c.t
	e, _, sender := newKeptClaudeEngine(t, c, claudeCard("3", read, c.t.Add(3*time.Hour), 50))
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.Enabled = false
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = cfg
	e.poll(ctx, cfg, c.t, "", false)
	c.add(2*time.Hour + 55*time.Minute)
	e.pollKept(ctx)
	ws := e.state.Group("claude:3:claude:main").Windows[quota.WindowFiveHour]
	if ws == nil || ws.CycleSeen != read.Unix() || ws.LastSeen != read.Unix() {
		t.Fatalf("baseline %+v", ws)
	}
	before := len(sender.sent)
	c.add(10 * time.Minute)
	e.pollKept(ctx)
	if len(sender.sent) == before {
		t.Fatal("no recovery")
	}
	for _, msg := range sender.sent[before:] {
		if strings.Contains(msg.Body, "上周期剩余") || strings.Contains(msg.Body, "Left last cycle") {
			t.Fatalf("an old reading was reported as the last one: %q", msg.Body)
		}
	}
}

// The one scheduled Claude refresh of a round goes to the account due
// whose last one was tried longest ago, so that every account has its
// turn, also with a poll interval longer than the back-off.
func TestClaudeRefreshesTakeTurns(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.auths = append(h.auths, authEntry{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"})
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}, {Pin: "6", Unreadable: true, Reason: "signed out"}}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	for range 4 {
		e.poll(ctx, cfg, c.t, "", false)
		e.runKeptRefresh(ctx, cfg)
		c.add(7 * time.Hour)
	}
	if got := strings.Join(renew.refreshed, ","); got != "3,6,3,6" {
		t.Fatalf("refreshed %s", got)
	}
}
