package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover the fifth review of how Lamplighter reads
// and refreshes a Claude account through Magpie.

// The scheduled refresh asks the host to send it only while the
// account's reading is keptRefreshAge old (host.WithStaleAge). When the
// host finds the card it reads right before younger (host.ErrRefreshNotDue),
// the refresh counts as not sent: no failure or time of sending is
// recorded, the round keeps its turn, and the account shows no error. The
// try is recorded, so that the account makes way for the next one due,
// and the loop is asked for another refresh. A refresh the user asks for
// has no age.
func TestClaudeRefreshNotDueAtTheHostTakesNoTurn(t *testing.T) {
	e, _, renew, _ := twoClaudeEngine(t)
	ctx := context.Background()
	cfg := e.config()
	var ages []time.Duration
	renew.refresh = func(ctx context.Context, pin string) error {
		ages = append(ages, host.StaleAge(ctx))
		return fmt.Errorf("%w: %w", host.ErrRefreshNotDue, host.ErrRefreshUnsent)
	}
	if !e.runKeptRefresh(ctx, cfg, time.Time{}) {
		t.Fatal("Magpie's kept quotas not read")
	}
	if len(ages) != 1 || ages[0] != keptRefreshAge {
		t.Fatalf("ages %v", ages)
	}
	if r := e.state.KeptRefreshFor("3"); r.Tried != e.now().Unix() || r.Failures != 0 || r.Sent != 0 {
		t.Fatalf("account 3: %+v", *r)
	}
	if r := e.state.KeptRefreshFor("6"); r.Tried != 0 || r.Failures != 0 || r.Sent != 0 {
		t.Fatalf("account 6: %+v", *r)
	}
	if e.keptRoundRefreshed || !e.keptRefreshWanted || !e.dirty || claudeError(e) != "" {
		t.Fatalf("round refreshed %v, wanted %v, dirty %v, account error %q", e.keptRoundRefreshed, e.keptRefreshWanted, e.dirty, claudeError(e))
	}

	renew.refresh = func(ctx context.Context, pin string) error {
		ages = append(ages, host.StaleAge(ctx))
		return nil
	}
	_ = manualRefresh(e, "3")
	if len(ages) != 2 || ages[1] != 0 {
		t.Fatalf("ages %v", ages)
	}
}

// An account whose card the host finds too young to refresh, as a card
// the engine could not apply but the host reads a recent time from, does
// not keep the turn from the account due after it: the next refresh goes
// to that account.
func TestClaudeRefreshNotDueMakesWayForTheNextAccount(t *testing.T) {
	e, _, renew, _ := twoClaudeEngine(t)
	ctx := context.Background()
	cfg := e.config()
	renew.refresh = func(ctx context.Context, pin string) error {
		if pin == "3" {
			return fmt.Errorf("%w: %w", host.ErrRefreshNotDue, host.ErrRefreshUnsent)
		}
		return nil
	}
	for range 2 {
		e.runKeptRefresh(ctx, cfg, time.Time{})
	}
	if got := strings.Join(renew.refreshed, ","); got != "3,6" {
		t.Fatalf("refreshed %s", got)
	}
	if r := e.state.KeptRefreshFor("3"); r.Failures != 0 || r.Sent != 0 {
		t.Fatalf("account 3: %+v", *r)
	}
	if !e.keptRoundRefreshed {
		t.Fatal("round not refreshed")
	}
}

// slowSaveHost is renewHost with a RefreshKept whose host.BeforeSend finds
// the save of state.json taking longer than keptSaveLimit, so that the
// refresh is not sent.
type slowSaveHost struct {
	*renewHost
	e *Engine
	c *clock
}

func (h *slowSaveHost) RefreshKept(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
	now := h.e.now
	h.e.now = func() time.Time { h.c.add(keptSaveLimit + time.Second); return h.c.t }
	err := host.BeforeSend(ctx)
	h.e.now = now
	if err == nil {
		return host.KeptQuota{}, false, fmt.Errorf("%w: sent", host.ErrFormat)
	}
	return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, err)
}

// A scheduled refresh not sent after state.json recorded it leaves no
// try in state.json either: the time of trying is taken back before the
// save that takes back the time of sending, both when the save took too
// long and when the host refused the refresh after it.
func TestUnsentClaudeRefreshLeavesNoTryOnDisk(t *testing.T) {
	for _, name := range []string{"slow", "refused"} {
		t.Run(name, func(t *testing.T) {
			e, _, renew, c := twoClaudeEngine(t)
			if name == "slow" {
				e.host = &slowSaveHost{renewHost: renew, e: e, c: c}
			} else {
				e.host = &sendHost{renewHost: renew, c: c, dir: e.dataDir, unsent: true}
			}
			e.runKeptRefresh(context.Background(), e.config(), time.Time{})
			state, _, err := e.stateFile.Load()
			if err != nil {
				t.Fatal(err)
			}
			for _, pin := range []string{"3", "6"} {
				if r := state.KeptRefreshFor(pin); r.Tried != 0 || r.Sent != 0 || r.Failures != 0 {
					t.Fatalf("account %s on disk: %+v", pin, *r)
				}
				if r := e.state.KeptRefreshFor(pin); r.Tried != 0 || r.Sent != 0 {
					t.Fatalf("account %s: %+v", pin, *r)
				}
			}
			if e.keptRoundRefreshed {
				t.Fatal("round refreshed")
			}
		})
	}
}

// The scheduled round does not hold a Claude refresh back: it comes due
// every minute or more, and may wait for the refresh. The loop still
// wakes for it.
func TestScheduledRoundDoesNotHoldClaudeRefresh(t *testing.T) {
	e, _, renew, c := twoClaudeEngine(t)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.Enabled = false
	far := c.t.Add(time.Hour)
	soon := c.t.Add(5 * time.Second)
	if next := e.nextTimedWork(cfg, soon, far, far); !next.Equal(soon) {
		t.Fatalf("the loop wakes at %v, want %v", next, soon)
	}
	until := e.keptRefreshUntil(cfg, far, far)
	if !until.IsZero() && until.Sub(c.t) < keptRefreshSpan() {
		t.Fatalf("until %v", until)
	}
	if !e.runKeptRefresh(ctx, cfg, until) || len(renew.refreshed) != 1 {
		t.Fatalf("refreshed %v", renew.refreshed)
	}
}

// A card whose full 5-hour window without a reset was left out while the
// reset of the window's last reading was to come is applied again, the
// same card, once that reset has passed: the window removed before, as by
// a card with only an error, comes back without a newer reading.
func TestSameClaudeCardRegainsItsFiveHourWindowAfterTheOldReset(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 10, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(3*time.Hour), 50))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "signed out"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, time.Time{}, 100)}
	for _, step := range []time.Duration{time.Minute, time.Hour} {
		c.add(step)
		e.pollKept(ctx)
		if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
			t.Fatalf("before the old reset: window %+v", w)
		}
	}
	if w := statusWindow(e, "3", quota.WindowSevenDay); w.ID == "" {
		t.Fatal("the 7-day window of the reading is not applied")
	}

	c.add(2 * time.Hour)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 100 {
		t.Fatalf("after the old reset: window %+v", w)
	}
	if _, held := e.keptHeld["3"]; held {
		t.Fatal("the card is still held")
	}
}
