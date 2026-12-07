package engine

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover the fourth review of how Lamplighter reads
// and refreshes a Claude account through Magpie.

// twoClaudeEngine is an engine with the Claude accounts 3 and 6, whose
// kept readings are both older than keptRefreshAge, and whose scheduled
// round has run: the loop may refresh one of them.
func twoClaudeEngine(t *testing.T) (*Engine, *fakeHost, *renewHost, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.auths = append(h.auths, authEntry{ID: "claude-b.json", AuthIndex: "6", Name: "claude-b.json", Provider: "claude", Email: "you@example.com"})
	old := c.t.Add(-keptRefreshAge - time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", old, c.t.Add(time.Hour), 40), claudeCard("6", old, c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	e.poll(context.Background(), e.config(), c.t, "", false)
	return e, h, renew, c
}

// The account refreshed is due by Magpie's latest cards, read right
// before: an account Magpie read again since the round read its card takes
// no turn, and leaves it to the next account due; with none due, nothing
// is refreshed and the round keeps its turn.
func TestClaudeRefreshGoesByTheLatestCards(t *testing.T) {
	e, h, renew, c := twoClaudeEngine(t)
	ctx := context.Background()
	cfg := e.config()
	// Account 3 has waited longer, but Magpie has read it meanwhile.
	e.state.KeptRefreshFor("3").Tried = c.t.Add(-20 * time.Hour).Unix()
	e.state.KeptRefreshFor("6").Tried = c.t.Add(-10 * time.Hour).Unix()
	h.kept[0] = claudeCard("3", c.t, c.t.Add(time.Hour), 40)
	e.runKeptRefresh(ctx, cfg, time.Time{})
	if strings.Join(renew.refreshed, ",") != "6" || !e.keptRoundRefreshed {
		t.Fatalf("refreshed %v, round refreshed %v", renew.refreshed, e.keptRoundRefreshed)
	}

	e, h, renew, c = twoClaudeEngine(t)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 40), claudeCard("6", c.t, c.t.Add(time.Hour), 40)}
	e.runKeptRefresh(ctx, cfg, time.Time{})
	if len(renew.refreshed) != 0 || e.keptRoundRefreshed {
		t.Fatalf("refreshed %v, round refreshed %v", renew.refreshed, e.keptRoundRefreshed)
	}
}

// No Claude refresh runs when other work of the loop comes due within
// the time it may take, such as the query of a Codex account right before
// its reset: the refresh is left to a later pass.
func TestClaudeRefreshWaitsForWorkComingDue(t *testing.T) {
	e, _, renew, c := twoClaudeEngine(t)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.Enabled = false
	far := c.t.Add(time.Hour)
	// The Codex account 1 resets in 61 seconds; its query before the
	// reset is due in 31.
	reset := c.t.Add(61 * time.Second)
	e.mu.Lock()
	e.groups["codex:1:codex:main"] = &GroupView{Key: "codex:1:codex:main", Provider: "codex", AuthIndex: "1", Windows: []WindowView{{
		Window:     quota.Window{ID: quota.WindowFiveHour, Remaining: 40, Reset: reset, Period: quota.FiveHours},
		ObservedAt: c.t.Add(-time.Hour), ReadAt: c.t.Add(-time.Hour),
	}}}
	e.mu.Unlock()
	until := e.nextTimedWork(cfg, far, far, far)
	if !until.Equal(reset.Add(-probeOffset)) {
		t.Fatalf("next work at %v, want %v", until, reset.Add(-probeOffset))
	}
	if e.runKeptRefresh(ctx, cfg, until) || len(renew.refreshed) != 0 || !e.keptRefreshWanted {
		t.Fatalf("refreshed %v, wanted %v", renew.refreshed, e.keptRefreshWanted)
	}
	// A scheduled round due as soon holds it too.
	if until := e.nextTimedWork(cfg, c.t.Add(keptRefreshSpan()-time.Second), far, far); e.runKeptRefresh(ctx, cfg, until) || len(renew.refreshed) != 0 {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
	// With the time it may take, a later pass refreshes.
	if !e.runKeptRefresh(ctx, cfg, c.t.Add(keptRefreshSpan())) || len(renew.refreshed) != 1 {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// A scheduled refresh that is not sent, as when state.json cannot be
// saved before it or the host refuses it, is not recorded as tried, adds
// no failure, and leaves the round's turn: the next pass refreshes.
func TestUnsentClaudeRefreshTakesNoTurn(t *testing.T) {
	for _, name := range []string{"save", "host"} {
		t.Run(name, func(t *testing.T) {
			e, _, renew, c := twoClaudeEngine(t)
			ctx := context.Background()
			cfg := e.config()
			sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir}
			e.host = sh
			blocked := e.stateFile.Path + ".tmp"
			if name == "save" {
				if err := os.MkdirAll(blocked, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				sh.unsent = true
			}
			e.runKeptRefresh(ctx, cfg, time.Time{})
			for _, pin := range []string{"3", "6"} {
				if r := e.state.KeptRefreshFor(pin); r.Tried != 0 || r.Failures != 0 || r.Sent != 0 {
					t.Fatalf("account %s: %+v", pin, *r)
				}
			}
			if e.keptRoundRefreshed || claudeError(e) == "" {
				t.Fatalf("round refreshed %v, account error %q", e.keptRoundRefreshed, claudeError(e))
			}
			if err := os.RemoveAll(blocked); err != nil {
				t.Fatal(err)
			}
			sh.unsent = false
			sh.sentAts = nil
			e.poll(ctx, cfg, c.t, "", false)
			e.runKeptRefresh(ctx, cfg, time.Time{})
			if len(sh.sentAts) != 1 || !e.keptRoundRefreshed || e.state.KeptRefreshFor("3").Tried == 0 {
				t.Fatalf("sent %v, round refreshed %v", sh.sentAts, e.keptRoundRefreshed)
			}
		})
	}
}

// A refresh that state.json records as sent later than the time
// Lamplighter starts at counts as sent at that time: the gap holds
// keptSendGap from then, also after the clock was set back, and no
// longer.
func TestFutureClaudeSendTimeCountsFromTheStart(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	dir := t.TempDir()
	e, _ := newTestEngineIn(t, h, c, dir)
	e.state.KeptRefreshFor("3").Sent = c.t.Add(time.Hour).Unix()
	e.state.KeptRefreshFor("6").Sent = c.t.Add(20 * time.Second).Unix()
	e.state.KeptRefreshFor("7").Sent = c.t.Add(-time.Minute).Unix()
	e.dirty = true
	e.saveState()

	e, _ = newTestEngineIn(t, h, c, dir)
	for pin, want := range map[string]int64{"3": c.t.Unix(), "6": c.t.Unix(), "7": c.t.Add(-time.Minute).Unix()} {
		if got := e.state.KeptRefreshFor(pin).Sent; got != want {
			t.Fatalf("account %s sent at %d, want %d", pin, got, want)
		}
	}
	if wait := e.keptSendWait("3", c.t); wait != keptSendGap {
		t.Fatalf("wait %v", wait)
	}
	if wait := e.keptSendWait("6", c.t.Add(keptSendGap)); wait != 0 {
		t.Fatalf("wait %v after the gap", wait)
	}
}

// A full 5-hour window without a reset, read while the reset of the
// window's last reading is still to come, is not applied either when the
// window was removed before, as by a card with only an error; once that
// reset has passed, it is.
func TestFullClaudeWindowOfAnUnknownResetAfterAnErrorCard(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	records := claudeRecords(t, e)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, time.Time{}, 100)}
	c.add(time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("window %+v", w)
	}
	if w := statusWindow(e, "3", quota.WindowSevenDay); w.ID == "" {
		t.Fatal("the 7-day window of the reading is not applied")
	}
	if got := claudeRecords(t, e) - records; got != 1 {
		t.Fatalf("%d records, want the 7-day window's only", got)
	}

	c.add(3 * time.Hour)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, time.Time{}, 100)}
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 {
		t.Fatalf("window %+v", w)
	}
}

// A reading whose full 5-hour window without a reset is left out keeps
// the window shown, and does not observe it again: the ignition target's
// observation, retry time and circuit stay as they were.
func TestKeptFiveHourWindowIsNotObservedAgain(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	target := e.state.Target("claude:3:claude:main")
	if target.ResetObservation == nil {
		t.Fatal("not observed")
	}
	seen := target.ResetObservation.SeenEpoch
	retry := float64(c.t.Add(time.Hour).Unix())
	target.ConsecutiveFailures, target.RetryAtEpoch, target.CircuitOpenUntilEpoch = 2, retry, retry

	card := claudeCard("3", c.t.Add(time.Minute), time.Time{}, 100)
	card.Groups[0].Windows[1].Remaining = 30
	h.kept = []host.KeptQuota{card}
	c.add(2 * time.Minute)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowSevenDay); w.Remaining != 30 {
		t.Fatalf("7-day window %+v", w)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 50 {
		t.Fatalf("5-hour window %+v", w)
	}
	if target.ResetObservation.SeenEpoch != seen || target.ConsecutiveFailures != 2 || target.RetryAtEpoch != retry || target.CircuitOpenUntilEpoch != retry {
		t.Fatalf("target %+v, observation %+v", *target, *target.ResetObservation)
	}
}

// orderSender records the notifications sent in order.
type orderSender struct{ order *[]string }

func (s orderSender) Send(_ context.Context, msg notify.Message) error {
	*s.order = append(*s.order, "notice "+msg.Kind)
	return nil
}

// A manual refresh of one Claude account refreshes it before the pending
// credential notifications are sent again, as these can take the time of
// the refresh.
func TestRefreshOfOneClaudeAccountGoesBeforeTheNotices(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 47)}
	var order []string
	renew.refresh = func(_ context.Context, pin string) error {
		order = append(order, "refresh "+pin)
		h.kept = []host.KeptQuota{keptClaude(pin, c.t, 40)}
		return nil
	}
	e.alerts.Sender = orderSender{order: &order}
	if e.state.Credentials == nil {
		e.state.Credentials = map[string]*store.CredentialState{}
	}
	e.state.Credentials["2"] = &store.CredentialState{Notice: noticeRestored, NoticeAt: c.t.Unix(), Source: sourceQuery}
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	if len(order) < 2 || order[0] != "refresh 3" || !strings.HasPrefix(order[1], "notice ") {
		t.Fatalf("order %v", order)
	}
}
