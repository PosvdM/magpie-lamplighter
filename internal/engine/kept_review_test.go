package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover how Lamplighter trusts Magpie's kept card
// of a Claude account: what it renews, ignites, reminds of and refreshes.

// newKeptClaudeEngine is an engine whose Claude account 3 has the kept
// cards of h.kept only, and whose ignitions of it succeed.
func newKeptClaudeEngine(t *testing.T, c *clock, cards ...host.KeptQuota) (*Engine, *fakeHost, *fakeSender) {
	t.Helper()
	old := confirmDelays
	confirmDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { confirmDelays = old })
	h := claudeIgnitionHost(c, nil)
	h.keptOnly = true
	h.kept = cards
	e, sender := newTestEngine(t, h, c)
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	return e, h, sender
}

// claudeHeld is the held reason of the target of the Claude account 3,
// "none" when it has none.
func claudeHeld(t *testing.T, e *Engine) string {
	t.Helper()
	for _, target := range e.collectTargets(e.config()) {
		if target.group.AuthIndex == "3" {
			return target.held
		}
	}
	return "none"
}

// A card whose last reading failed is no reading: the windows of the
// last good reading stay, are not renewed after their reset, automatic
// ignition waits, and the account shows why. A card with only an error
// removes the windows and keeps the group, held.
func TestUnreadableClaudeCardIsNeitherRenewedNorIgnited(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t.Add(-4*time.Hour), c.t.Add(time.Minute), 10))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	// Magpie's card after the reset: the same reading, renewed by Magpie,
	// with the error of its last attempt.
	bad := claudeCard("3", c.t.Add(-4*time.Hour), time.Time{}, 100)
	bad.Unreadable, bad.Reason = true, "usage endpoint answered 429"
	h.kept = []host.KeptQuota{bad}
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 10 {
		t.Fatalf("an unreadable card was applied or renewed: %+v", w)
	}
	if held := claudeHeld(t, e); held != heldUnread {
		t.Fatalf("held %q", held)
	}
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "3" && !strings.Contains(a.Error, "usage endpoint answered 429") {
			t.Fatalf("account error %q", a.Error)
		}
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}

	// Only an error, no windows: the account keeps no window, but keeps
	// its group and its target, held.
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 || claudeHeld(t, e) != heldUnread {
		t.Fatalf("ignited %+v, held %q", h.executed, claudeHeld(t, e))
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("a window stayed: %+v", w)
	}

	// A good reading ends the hold; its window renews after its reset,
	// and is ignited at the 17:00 slot.
	slot := time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, slot, 10)}
	e.pollKept(ctx)
	c.t = slot.Add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 || claudeHeld(t, e) != "" {
		t.Fatalf("after a good reading: %+v, held %q", w, claudeHeld(t, e))
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 1 {
		t.Fatalf("executed %+v", h.executed)
	}
}

// A used 5-hour window without a reset is a running window whose end is
// unknown, not one that has not started: automatic ignition waits. A full
// window without a reset has not started.
func TestClaudeWindowWithoutAResetIsNotIgnited(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, time.Time{}, 60))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if held := claudeHeld(t, e); held != heldResetUnknown {
		t.Fatalf("held %q", held)
	}
	e.performDue(ctx, cfg)
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}

	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(time.Minute), time.Time{}, 100)}
	c.add(time.Minute)
	e.pollKept(ctx)
	if held := claudeHeld(t, e); held != "" {
		t.Fatalf("held %q", held)
	}
}

// Windows and groups that a newer card no longer has are removed.
func TestClaudeWindowsMissingFromANewCardAreRemoved(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	card := claudeCard("3", c.t, c.t.Add(time.Hour), 40)
	card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:opus", SourceLabel: "Opus", Windows: []quota.Window{
		{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: 70, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays},
	}})
	e, h, _ := newKeptClaudeEngine(t, c, card)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	groups := func() int {
		for _, a := range e.Status().Accounts {
			if a.AuthIndex == "3" {
				return len(a.Groups)
			}
		}
		return 0
	}
	if statusWindow(e, "3", quota.WindowFiveHour).ID == "" || groups() != 2 {
		t.Fatalf("before: %d groups", groups())
	}

	// Magpie no longer reports the 5-hour window, nor the Opus group.
	next := claudeCard("3", c.t.Add(time.Minute), c.t.Add(time.Hour), 40)
	next.Groups[0].Windows = next.Groups[0].Windows[1:]
	h.kept = []host.KeptQuota{next}
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" || groups() != 1 {
		t.Fatalf("after: 5h %+v, %d groups", w, groups())
	}
	if statusWindow(e, "3", quota.WindowSevenDay).Remaining != 50 {
		t.Fatal("the 7-day window is gone")
	}
}

// flakySender fails while fail is set.
type flakySender struct {
	fail bool
	sent []notify.Message
}

func (f *flakySender) Send(_ context.Context, msg notify.Message) error {
	if f.fail {
		return errors.New("down")
	}
	f.sent = append(f.sent, msg)
	return nil
}

// Reminders and recoveries of a Claude account are processed on every
// kept reading, also while Magpie's card is the same: a reset reminder
// comes on time, and a recovery that failed to send is sent again.
func TestClaudeAlertsDoNotWaitForANewReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	sender := &flakySender{}
	e.alerts.Sender = sender
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.Enabled = false
	cfg.ResetReminder = config.WindowModes{FiveHour: config.ReminderAll}
	cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryAll}
	e.Configure(cfg, nil)
	e.alerts.Cfg = cfg
	e.poll(ctx, cfg, c.t, "", false)
	e.pollKept(ctx)
	before := len(sender.sent)

	// An hour before the reset, the card being the same.
	c.add(2*time.Hour + 5*time.Minute)
	e.pollKept(ctx)
	if len(sender.sent) != before+1 {
		t.Fatalf("no reset reminder: %+v", sender.sent)
	}

	// The window resets; its recovery fails to send, then is sent.
	sender.fail = true
	c.add(time.Hour)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 {
		t.Fatalf("not renewed: %+v", w)
	}
	sender.fail = false
	c.add(time.Minute)
	e.pollKept(ctx)
	if len(sender.sent) != before+2 {
		t.Fatalf("the recovery was not sent again: %+v", sender.sent)
	}
	c.add(time.Minute)
	e.pollKept(ctx)
	if len(sender.sent) != before+2 {
		t.Fatalf("sent twice: %+v", sender.sent)
	}
}

// A card with only an error is refreshed at most once per keptRefreshAge,
// as one whose last reading failed.
func TestErrorOnlyClaudeCardBacksOff(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	poll := func(d time.Duration) {
		c.add(d)
		e.poll(ctx, cfg, c.t, "", false)
		e.runKeptRefresh(ctx, cfg)
	}
	poll(0)
	poll(scheduledRenewGap + time.Minute)
	poll(2*scheduledRenewGap + time.Minute)
	poll(keptRefreshAge - 4*scheduledRenewGap)
	if strings.Join(renew.refreshed, ",") != "3" {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
	poll(2 * scheduledRenewGap)
	if strings.Join(renew.refreshed, ",") != "3,3" {
		t.Fatalf("refreshed %v after keptRefreshAge", renew.refreshed)
	}
}

// A loop refreshes one old Claude reading at most, its probes included,
// and the refresh leaves the round's renewal of an expired Codex sign-in.
func TestOneClaudeRefreshPerLoop(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.auths = append(h.auths, authEntry{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"})
	old := c.t.Add(-keptRefreshAge - time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", old, c.t.Add(time.Hour), 40), claudeCard("6", old, c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h, pin: "1"}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	e.poll(ctx, cfg, c.t, "6", true)
	e.runKeptRefresh(ctx, cfg)
	e.poll(ctx, cfg, c.t, "3", true)
	e.runKeptRefresh(ctx, cfg)
	claude := 0
	for _, pin := range renew.refreshed {
		if pin == "3" || pin == "6" {
			claude++
		}
	}
	if claude != 1 || !slices.Contains(renew.refreshed, "1") {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
	// The next scheduled round refreshes the other one.
	c.add(5 * time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	if slices.Sort(renew.refreshed); !slices.Contains(renew.refreshed, "3") || !slices.Contains(renew.refreshed, "6") {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// The manual gap and the back-off of refreshes survive a restart.
func TestClaudeRefreshLimitsSurviveARestart(t *testing.T) {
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
	e.saveState()
	restarted, _ := newTestEngineIn(t, h, c, e.dataDir)
	restarted.host = renew
	restarted.poll(context.Background(), restarted.config(), c.t, "", false)
	c.add(time.Minute)
	renew.refreshed = nil
	err := manualRefresh(restarted, "3")
	if err == nil || !strings.Contains(err.Error(), "刚刷新过") || slices.Contains(renew.refreshed, "3") {
		t.Fatalf("err = %v, refreshed %v", err, renew.refreshed)
	}
	c.add(keptSendGap)
	if err := manualRefresh(restarted, "3"); err != nil || !slices.Contains(renew.refreshed, "3") {
		t.Fatalf("err = %v, refreshed %v", err, renew.refreshed)
	}
}

// A reading of the status for display, as after saving an account's
// note, asks Magpie to refresh no Claude account; a Codex account is
// refreshed as by the refresh button.
func TestViewRefreshAsksMagpieNothing(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t, 47)}
	renew.refreshed = nil
	for _, arg := range []string{"3", ""} {
		cmd := command{kind: "refresh_view", arg: arg, reply: make(chan commandReply, 1)}
		e.runCommand(context.Background(), cmd)
		if err := (<-cmd.reply).err; err != nil {
			t.Fatal(err)
		}
	}
	// The expired Codex sign-in of account 1 is renewed as by any manual
	// refresh.
	if !slices.Equal(renew.refreshed, []string{"1"}) {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
	if w := claudeWindow(e); w.Remaining != 47 {
		t.Fatalf("window %+v", w)
	}
	if r := e.state.KeptRefreshFor("3"); r.Sent != 0 {
		t.Fatalf("the manual gap started: %+v", r)
	}
}

// An account whose monitoring is switched off and on again shows its
// windows from the same kept card.
func TestClaudeAccountReturnsWithTheSameCard(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t.Add(-time.Hour), c.t.Add(time.Hour), 40))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("before: %+v", w)
	}
	off := cfg
	off.Providers = map[string]config.Provider{}
	for k, v := range cfg.Providers {
		off.Providers[k] = v
	}
	off.Providers["claude"] = config.Provider{}
	e.Configure(off, nil)
	c.add(time.Minute)
	e.poll(ctx, off, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("while off: %+v", w)
	}
	e.Configure(cfg, nil)
	c.add(time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("after: %+v", w)
	}
}

// The plan "Max" of an older state.json is the same as Magpie's "max":
// no plan change, and the alerts keep their baseline.
func TestOldClaudeMaxPlanIsNoChange(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, _, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(time.Hour), 40))
	ctx := context.Background()
	e.state.PlanFor("3").Plan = "claude_max"
	e.poll(ctx, e.config(), c.t, "", false)
	card := claudeCard("3", c.t.Add(time.Minute), c.t.Add(time.Hour), 40)
	card.Plan = "max"
	c.add(time.Minute)
	e.takeKept(ctx, card, true)
	if p := e.state.PlanFor("3"); p.Plan != "max" || p.Notice != nil {
		t.Fatalf("plan %+v", p)
	}
	for key, g := range e.state.Groups {
		if strings.HasPrefix(key, "claude:3:") {
			for id, ws := range g.Windows {
				if ws != nil && ws.Rebase {
					t.Fatalf("window %s of %s rebased", id, key)
				}
			}
		}
	}
	for _, ev := range e.events {
		if ev.Kind == "plan_change" {
			t.Fatalf("plan change %+v", ev)
		}
	}
	if len(sender.sent) != 0 {
		t.Fatalf("sent %+v", sender.sent)
	}
}

// The rate-limit headers of an ignition's response confirm nothing: only
// a kept card read after the request does.
func TestClaudeIgnitionIgnoresResponseHeaders(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t.Add(-4*time.Hour), c.t.Add(-time.Minute), 10))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	answer := h.execute
	h.execute = func(req host.ModelRequest) (host.ModelResponse, error) {
		resp, err := answer(req)
		// Magpie's kept card stays as it was.
		return resp, err
	}
	var chosen target
	for _, t := range e.collectTargets(e.config()) {
		if t.group.AuthIndex == "3" {
			chosen = t
		}
	}
	err := e.igniteTarget(ctx, e.config(), chosen, false)
	if !errors.Is(err, ignite.ErrNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
	if len(h.executed) != 1 || h.executed[0].Account != "3" {
		t.Fatalf("executed %+v", h.executed)
	}
}
