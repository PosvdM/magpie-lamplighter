package engine

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover the second review of the scheduled refresh
// in its own goroutine (keptJob): which cards the loop applies after it,
// and how the refresh counts.

// keptFails makes every read of Magpie's kept quotas from now on fail.
func keptFails(jh *jobHost) {
	jh.kept = func(context.Context) ([]host.KeptQuota, error) {
		return nil, errors.New("kept quotas time out")
	}
}

// A scheduled refresh is not sent once the Claude monitoring is switched
// off, also before a round loads the accounts again: the account is still
// loaded, but the engine has the new config.
func TestKeptRefreshIsNotSentOnceTheMonitoringIsOff(t *testing.T) {
	var sent atomic.Int32
	e, _, _, _ := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		sent.Add(1)
		return host.KeptQuota{}, false, errors.New("sent")
	})
	ctx := context.Background()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	cfg := e.config()
	cfg.Providers = maps.Clone(cfg.Providers)
	claude := cfg.Providers["claude"]
	claude.Monitor = false
	cfg.Providers["claude"] = claude
	e.Configure(cfg, nil)
	e.mu.Lock()
	loaded := e.creds["3"] != nil
	e.mu.Unlock()
	if !loaded {
		t.Fatal("the account is no longer loaded")
	}
	out := e.serveKeptJob(ctx, cfg)
	if out.sent || out.err != errRefreshAccountGone || sent.Load() != 0 {
		t.Fatalf("outcome %+v, sent %d", out, sent.Load())
	}
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	if r := state.KeptRefreshFor("3"); r.Sent != 0 || r.Tried != 0 || r.Failures != 0 {
		t.Fatalf("record on disk %+v", *r)
	}
	// No other refresh starts for an account no longer monitored.
	e.keptRefreshWanted = true
	if e.startKeptRefresh(ctx) && e.keptJob != nil {
		t.Fatalf("refresh of %s started", e.keptJob.cred.AuthIndex)
	}
}

// The new reading a scheduled refresh answered is applied, and the
// refresh counts as one that brought a new reading, also when Magpie's
// kept quotas, read again after it, still show the reading before the
// refresh, or cannot be read.
func TestKeptRefreshAppliesTheNewReadingItAnswered(t *testing.T) {
	for _, reread := range []string{"old reading", "read fails"} {
		t.Run(reread, func(t *testing.T) {
			var c *clock
			e, _, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				if err := beforeSend(ctx); err != nil {
					return host.KeptQuota{}, false, err
				}
				return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
			})
			ctx := context.Background()
			e.state.KeptRefreshFor("3").Failures = 2
			if !e.startKeptRefresh(ctx) {
				t.Fatal("not started")
			}
			if reread == "read fails" {
				keptFails(jh)
			}
			out := e.serveKeptJob(ctx, e.config())
			if !out.sent || out.err != nil {
				t.Fatalf("outcome %+v", out)
			}
			if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 || claudeError(e) != "" {
				t.Fatalf("window %+v, error %q", w, claudeError(e))
			}
			if r := e.state.KeptRefreshFor("3"); r.Failures != 0 {
				t.Fatalf("record %+v", *r)
			}
		})
	}
}

// A card a scheduled refresh answered that tells that Magpie failed to
// read the account (refresh_stale with only an error) is applied when the
// kept quotas cannot be read after it: the windows go, the account shows
// the failure, and the reading problem holds off renewal and ignition.
func TestKeptRefreshAppliesTheFailureItAnswered(t *testing.T) {
	e, _, jh, _ := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return host.KeptQuota{Pin: pin, Unreadable: true, Reason: "signed out"}, true,
			&host.Error{Code: refreshStaleCode, Message: "读取失败：signed out"}
	})
	ctx := context.Background()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	keptFails(jh)
	out := e.serveKeptJob(ctx, e.config())
	if !out.sent || out.err == nil {
		t.Fatalf("outcome %+v", out)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID != "" {
		t.Fatalf("window %+v", w)
	}
	if trouble := e.keptTroubleOf("3"); !strings.Contains(trouble, "signed out") || !strings.Contains(claudeError(e), "signed out") {
		t.Fatalf("trouble %q, error %q", trouble, claudeError(e))
	}
	if r := e.state.KeptRefreshFor("3"); r.Failures != 1 || !r.Unreadable {
		t.Fatalf("record %+v", *r)
	}
}

// The card a scheduled refresh answered is not applied once the loop has
// read Magpie's kept quotas since the answer came, also when they cannot
// be read again after the refresh: here the card has only an error, and
// the account recovered before the loop took the result.
func TestKeptRefreshAnswerYieldsToALaterRead(t *testing.T) {
	e, h, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return host.KeptQuota{Pin: pin, Unreadable: true, Reason: "signed out"}, true,
			&host.Error{Code: refreshStaleCode, Message: "读取失败：signed out"}
	})
	ctx := context.Background()
	cfg := e.config()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	c.add(time.Minute)
	h.mu.Lock()
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 70), h.kept[1]}
	h.mu.Unlock()
	e.pollKept(ctx)
	keptFails(jh)
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent {
		t.Fatalf("outcome %+v", out)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 || e.keptTroubleOf("3") != "" {
		t.Fatalf("window %+v, trouble %q", w, e.keptTroubleOf("3"))
	}
}

// rereadHost is renewHost, which is no host.KeptRefresher, with a
// KeptQuotas that runs kept when set.
type rereadHost struct {
	*renewHost
	kept func(ctx context.Context) ([]host.KeptQuota, error)
}

func (h *rereadHost) KeptQuotas(ctx context.Context) ([]host.KeptQuota, error) {
	if h.kept != nil {
		return h.kept(ctx)
	}
	return h.renewHost.KeptQuotas(ctx)
}

// A stop while the loop reads Magpie's kept quotas after a scheduled
// refresh makes the read fail: the refresh is not counted as one that
// brought no new reading for it, and nothing is applied. With a
// host.KeptRefresher, the card it answered is not applied either.
func TestStopWhileRereadingCountsNoFailure(t *testing.T) {
	stopAtReread := func(cancel context.CancelFunc) func(ctx context.Context) ([]host.KeptQuota, error) {
		return func(ctx context.Context) ([]host.KeptQuota, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	check := func(t *testing.T, e *Engine, out keptOutcome) {
		t.Helper()
		if !out.sent || !errors.Is(out.err, context.Canceled) {
			t.Fatalf("outcome %+v", out)
		}
		state, _, err := e.stateFile.Load()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range []int{e.state.KeptRefreshFor("3").Failures, state.KeptRefreshFor("3").Failures} {
			if r != 0 {
				t.Fatalf("failures %d", r)
			}
		}
		if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
			t.Fatalf("window %+v", w)
		}
	}

	t.Run("refresh without a card", func(t *testing.T) {
		e, _, renew, _ := twoClaudeEngine(t)
		rh := &rereadHost{renewHost: renew}
		e.host = rh
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if !e.startKeptRefresh(ctx) {
			t.Fatal("not started")
		}
		rh.kept = stopAtReread(cancel)
		out := e.serveKeptJob(ctx, e.config())
		e.saveState()
		check(t, e, out)
	})

	t.Run("refresh with a card", func(t *testing.T) {
		var c *clock
		e, _, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
			if err := beforeSend(ctx); err != nil {
				return host.KeptQuota{}, false, err
			}
			return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if !e.startKeptRefresh(ctx) {
			t.Fatal("not started")
		}
		jh.kept = stopAtReread(cancel)
		out := e.serveKeptJob(ctx, e.config())
		e.saveState()
		check(t, e, out)
	})
}
