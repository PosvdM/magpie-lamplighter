package engine

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover the third review of how Lamplighter reads
// and refreshes a Claude account through Magpie.

// A card with only an error shows its own error at once, also when the
// account showed another error before, such as that of a manual refresh
// refused within the gap.
func TestErrorOnlyClaudeCardShowsItsOwnError(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	renew.refresh = func(_ context.Context, pin string) error {
		h.kept = []host.KeptQuota{keptClaude(pin, c.t, 40)}
		return nil
	}
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	if err := manualRefresh(e, "3"); err == nil || !strings.Contains(claudeError(e), "刚刷新过") {
		t.Fatalf("err = %v, account error %q", err, claudeError(e))
	}
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	e.pollKept(context.Background())
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" || !strings.Contains(claudeError(e), "signed out") {
		t.Fatalf("window %+v, account error %q", w, claudeError(e))
	}
}

// A Claude refresh is not sent when state.json cannot be saved before it:
// it fails as not sent, says why, and the gap does not start.
func TestClaudeRefreshIsNotSentWithoutState(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir}
	e.host = sh
	// A directory where the save writes its temporary file.
	blocked := e.stateFile.Path + ".tmp"
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	err := manualRefresh(e, "3")
	if err == nil || !strings.Contains(err.Error(), "保存 state.json 失败") || len(sh.sentAts) != 0 {
		t.Fatalf("err = %v, sent %v", err, sh.sentAts)
	}
	if sent := e.state.KeptRefreshFor("3").Sent; sent != 0 {
		t.Fatalf("recorded as sent at %d", sent)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if err := manualRefresh(e, "3"); err != nil || len(sh.sentAts) != 1 {
		t.Fatalf("err = %v, sent %v", err, sh.sentAts)
	}
}

// A Claude refresh that runs out of time while state.json is saved
// before it is not sent, and is taken back on disk too.
func TestClaudeRefreshOutOfTimeAfterTheSaveIsNotSent(t *testing.T) {
	shortManualBudget(t, 400*time.Millisecond, 100*time.Millisecond)
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir, delay: 350 * time.Millisecond}
	e.host = sh
	err := manualRefresh(e, "3")
	if err == nil || len(sh.sentAts) != 0 {
		t.Fatalf("err = %v, sent %v", err, sh.sentAts)
	}
	state, _, loadErr := e.stateFile.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if e.state.KeptRefreshFor("3").Sent != 0 || state.KeptRefreshFor("3").Sent != 0 {
		t.Fatalf("recorded %d, on disk %d", e.state.KeptRefreshFor("3").Sent, state.KeptRefreshFor("3").Sent)
	}
}

// The time of sending is taken after state.json is saved, and rounded up,
// so that the gap is never shorter than keptSendGap; a save that takes
// longer than keptSaveLimit sends nothing.
func TestClaudeSendTimeIsTakenAfterTheSave(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 500_000_000, shanghai)}
	e, _, _ := newKeptClaudeEngine(t, c)
	// Each reading of the clock takes 3 seconds, as a slow save would.
	step := 3 * time.Second
	e.now = func() time.Time { c.add(step); return c.t }
	record := e.state.KeptRefreshFor("3")
	if err := e.markKeptSent(context.Background(), record, 0); err != nil {
		t.Fatal(err)
	}
	if want := ceilUnix(c.t); record.Sent != want {
		t.Fatalf("sent %d, want %d (after the save)", record.Sent, want)
	}
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk := state.KeptRefreshFor("3").Sent; onDisk < record.Sent {
		t.Fatalf("on disk %d, before the send %d", onDisk, record.Sent)
	}

	step = keptSaveLimit + time.Second
	record = &store.KeptRefreshState{Sent: 7}
	e.dirty = true
	if err := e.markKeptSent(context.Background(), record, 7); err == nil || record.Sent != 7 {
		t.Fatalf("err = %v, sent %d", err, record.Sent)
	}
}

// A refresh sent within a second's fraction counts its gap from the next
// whole second: a refresh just under keptSendGap later is refused.
func TestClaudeSendGapIsNeverShort(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.t = c.t.Add(time.Minute + 500*time.Millisecond)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir}
	e.host = sh
	if err := manualRefresh(e, "3"); err != nil || len(sh.sentAts) != 1 {
		t.Fatalf("err = %v, sent %v", err, sh.sentAts)
	}
	sent := sh.sentTimes[0]
	c.t = sent.Add(keptSendGap - 100*time.Millisecond)
	if err := manualRefresh(e, "3"); err == nil || !strings.Contains(err.Error(), "刚刷新过") || len(sh.sentAts) != 1 {
		t.Fatalf("err = %v, sent %v", err, sh.sentAts)
	}
}

// A scheduled round refreshes no Claude account itself: the loop has one
// refreshed at the end of its pass (runKeptRefresh).
func TestScheduledRoundLeavesTheClaudeRefreshToTheEndOfThePass(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-keptRefreshAge-time.Minute), c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if len(renew.refreshed) != 0 {
		t.Fatalf("the round refreshed %v", renew.refreshed)
	}
	if !e.runKeptRefresh(ctx, cfg) || strings.Join(renew.refreshed, ",") != "3" {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
	// Once per round, and not without a round or a probe.
	if e.runKeptRefresh(ctx, cfg) || len(renew.refreshed) != 1 {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// The turn of a round goes by every account's reading of the round: an
// account listed later whose reading turns out fresh takes no turn from
// one listed before it, as right after a restart.
func TestClaudeTurnIsNotLostToALaterAccount(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	// Account 6 is listed first, and Magpie has no card of it; account
	// 3 has a fresh one.
	h.auths = append([]authEntry{{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"}}, h.auths...)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	if strings.Join(renew.refreshed, ",") != "6" {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// A probe has the same one turn per round as the scheduled round, and the
// same order: the account whose last scheduled refresh was tried longest
// ago goes first, whichever account the probe is for.
func TestClaudeProbeTakesTheTurnInOrder(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.auths = append(h.auths, authEntry{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"})
	old := c.t.Add(-keptRefreshAge - time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", old, c.t.Add(time.Hour), 40), claudeCard("6", old, c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	e.state.KeptRefreshFor("3").Tried = c.t.Add(-10 * time.Hour).Unix()
	e.state.KeptRefreshFor("6").Tried = c.t.Add(-20 * time.Hour).Unix()
	e.poll(ctx, cfg, c.t, "3", true)
	e.runKeptRefresh(ctx, cfg)
	e.poll(ctx, cfg, c.t, "3", true)
	e.runKeptRefresh(ctx, cfg)
	if strings.Join(renew.refreshed, ",") != "6" {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// slowKeptHost is renewHost whose reading of Magpie's kept quota takes d
// of the clock c.
type slowKeptHost struct {
	*renewHost
	c *clock
	d time.Duration
}

func (h *slowKeptHost) KeptQuotas(ctx context.Context) ([]host.KeptQuota, error) {
	h.c.add(h.d)
	return h.renewHost.KeptQuotas(ctx)
}

// A scheduled round queries the accounts in the order of Magpie's list, a
// Claude account listed before a Codex account too: whether the Codex
// account's active query may be skipped for its passive data is told when
// its turn comes, as it always was.
func TestScheduledRoundKeepsTheOrderOfTheList(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	i := slices.IndexFunc(h.auths, func(a authEntry) bool { return a.AuthIndex == "3" })
	claude := h.auths[i]
	h.auths = append([]authEntry{claude}, slices.Delete(h.auths, i, i+1)...)
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 40)}
	e, _ := newTestEngine(t, h, c)
	e.host = &slowKeptHost{renewHost: &renewHost{expiredHost: &expiredHost{fakeHost: h}}, c: c, d: 10 * time.Second}
	ctx := context.Background()
	cfg := e.config()
	cfg.PassiveSkipSeconds = 300
	cfg.PassiveSkipMaxMinutes = 30
	e.passiveAt["1"] = c.t
	before := c.t.Add(-30*time.Minute + 5*time.Second)
	e.activeAt["1"] = before
	e.poll(ctx, cfg, c.t, "", false)
	if !e.activeAt["1"].After(before) {
		t.Fatal("the Codex account was skipped: it was queried before the Claude account listed first")
	}
}

// A manual refresh of every account sends the pending credential
// notifications before the Claude refreshes, which may use up the time
// left.
func TestManualRefreshSendsNoticesBeforeTheClaudeRefresh(t *testing.T) {
	shortManualBudget(t, 600*time.Millisecond, 200*time.Millisecond)
	e, h, renew, c := newRenewEngine(t)
	h.kept = []host.KeptQuota{keptCodex("1", c.t.Add(-time.Hour), 70), keptClaude("3", c.t.Add(-time.Hour), 47)}
	renew.refresh = func(ctx context.Context, pin string) error {
		if pin == "3" {
			// Past the end of the whole round.
			time.Sleep(700 * time.Millisecond)
			return ctx.Err()
		}
		return nil
	}
	if e.state.Credentials == nil {
		e.state.Credentials = map[string]*store.CredentialState{}
	}
	e.state.Credentials["3"] = &store.CredentialState{Notice: noticeRestored, NoticeAt: c.t.Unix(), Source: sourceQuery}
	sender := e.alerts.Sender.(*fakeSender)
	before := len(sender.sent)
	if err := manualRefresh(e, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(sender.sent[before:], func(msg notify.Message) bool { return msg.Kind == "credential_ok" }) {
		t.Fatalf("notifications %+v", sender.sent[before:])
	}
}

// A full 5-hour window without a reset, read while the reset of the
// window shown is still to come, is no reading of the window: the window
// shown stays, with no history, reset or recovery notification, and is not
// ignited. Its reset renews it. Without a window shown, as after a card
// with only an error, the full window is applied, and ignition waits.
func TestFullClaudeWindowOfAnUnknownResetIsNoReset(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	e, h, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	ctx := context.Background()
	cfg := e.config()
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll, SevenDay: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = cfg
	e.poll(ctx, cfg, c.t, "", false)
	records, sent := claudeRecords(t, e), len(sender.sent)

	card := claudeCard("3", c.t.Add(time.Minute), time.Time{}, 100)
	card.Groups[0].Windows = card.Groups[0].Windows[:1]
	h.kept = []host.KeptQuota{card}
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 50 {
		t.Fatalf("window %+v", w)
	}
	if claudeRecords(t, e) != records || len(sender.sent) != sent {
		t.Fatalf("%d records, notified %+v", claudeRecords(t, e)-records, sender.sent[sent:])
	}
	for _, ev := range e.Status().Events {
		if strings.Contains(ev.Kind, "reset") {
			t.Fatalf("event %+v", ev)
		}
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}

	// The reset renews the window shown.
	c.add(3 * time.Hour)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 {
		t.Fatalf("not renewed: %+v", w)
	}

	// After a card with only an error the account shows no window.
	fresh, fh, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	fresh.poll(ctx, fresh.config(), c.t, "", false)
	fh.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	fresh.pollKept(ctx)
	fh.kept = []host.KeptQuota{claudeCard("3", c.t, time.Time{}, 100)}
	c.add(time.Minute)
	fresh.pollKept(ctx)
	if w := statusWindow(fresh, "3", quota.WindowFiveHour); w.Remaining != 100 || claudeHeld(t, fresh) != heldResetUnknown {
		t.Fatalf("window %+v, held %q", w, claudeHeld(t, fresh))
	}
}
