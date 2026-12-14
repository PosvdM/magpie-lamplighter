package engine

import (
	"context"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover the sixth review of 0.1.17.

// A good card older than the latest one taken is no working query: it
// ends no credential problem. Magpie reads the account at 11:56, then asks
// to sign it in again; a manual confirmation takes the same 11:56 card,
// which ends the failed reading as before. A scheduled query and the kept
// quotas that then give a card read at 11:55 leave the sign-in problem as
// it is, and the query fails.
func TestOlderCardEndsNoSignInProblem(t *testing.T) {
	read := round3At(11, 56, 0, 0)
	e, h, c := signedOutClaude(t, read)
	ctx := context.Background()
	cfg := e.config()
	reason := func() string {
		if st := e.state.Credentials["3"]; st != nil {
			return st.Reason
		}
		return ""
	}
	if reason() == "" {
		t.Fatal("no sign-in problem")
	}
	c.add(time.Minute)
	setKept(h, claudeCard("3", read, c.t.Add(time.Hour), 40))
	if err := e.queryCred(ctx, cfg, e.creds["3"], false); err != nil {
		t.Fatalf("manual confirmation of the same card: %v", err)
	}
	blocked := e.credentialBlocked("3")
	if reason() == "" {
		t.Fatal("the manual confirmation ended the sign-in problem")
	}
	c.add(time.Minute)
	setKept(h, claudeCard("3", read.Add(-time.Minute), c.t.Add(time.Hour), 70))
	if err := e.queryCredWith(ctx, cfg, e.creds["3"], true, nil, queryScheduled); err == nil {
		t.Fatal("the query of the older card succeeded")
	}
	e.pollKept(ctx)
	if reason() == "" || e.credentialBlocked("3") != blocked {
		t.Fatalf("older card: credential %+v, blocked %v, was %v", e.state.Credentials["3"], e.credentialBlocked("3"), blocked)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 40 {
		t.Fatalf("older card: window %+v", w)
	}
}

// Without any trouble, a scheduled refresh whose answer is a card older
// than the latest one taken brought no new reading: it counts as failed,
// as a query of such a card does.
func TestRefreshOfAnOlderCardIsNoNewReading(t *testing.T) {
	var c *clock
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t.Add(-keptRefreshAge-time.Hour), c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	if e.keptTroubleOf("3") != "" {
		t.Fatalf("trouble %q", e.keptTroubleOf("3"))
	}
	e.state.KeptRefreshFor("6").Tried = c.t.Unix()
	e.state.KeptRefreshFor("3").Tried = c.t.Add(-20 * time.Hour).Unix()
	if !e.startKeptRefresh(ctx) || e.keptJob == nil || e.keptJob.cred.AuthIndex != "3" {
		t.Fatal("no refresh of account 3 runs")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent || out.err == nil {
		t.Fatalf("outcome %+v", out)
	}
	if failures := e.state.KeptRefreshFor("3").Failures; failures != 1 {
		t.Fatalf("%d failures", failures)
	}
	h.mu.Lock()
	h.kept[0] = r.card
	h.mu.Unlock()
	if err := e.queryCredWith(ctx, cfg, e.creds["3"], true, nil, queryScheduled); err == nil {
		t.Fatal("the query of the older card succeeded")
	}
}

// After a success that makes agy's full window no placeholder, the next
// target table judges the window first: read at 07:03 with a reset at
// 12:08, a placeholder, the target ignited by hand at 07:04 shows the
// reset 12:08 and the next ignition 12:08:03, as the window does.
func TestAgyTargetFollowsTheWindowAfterASuccess(t *testing.T) {
	at := func(hour, minute, second int) time.Time {
		return time.Date(2026, 12, 14, hour, minute, second, 0, shanghai)
	}
	c := &clock{t: at(7, 3, 30)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	cfg := e.config()
	cfg.Ignition.GraceSeconds = 3
	e.Configure(cfg, nil)
	cfg = e.config()
	setKept(h, agyFiveHour(at(7, 3, 0), 100, at(12, 8, 0)))
	e.pollKept(ctx)
	if v := agyView(t, e); !v.Reset.IsZero() {
		t.Fatalf("placeholder: %+v", v)
	}
	c.t = at(7, 4, 0)
	if err := e.igniteTarget(ctx, cfg, agyTarget(t, e), true); err != nil {
		t.Fatalf("manual ignition: %v", err)
	}
	e.refreshTargets(cfg)
	status := e.Status()
	var view TargetView
	for _, v := range status.Targets {
		if v.Key == agyGemini {
			view = v
		}
	}
	if !view.Reset.Equal(at(12, 8, 0)) || !view.NextDue.Equal(at(12, 8, 3).UTC()) || view.Rolling {
		t.Fatalf("target: reset %v, next due %v, rolling %v", view.Reset.In(shanghai), view.NextDue.In(shanghai), view.Rolling)
	}
	if w := statusWindow(e, "4", "gemini-5h"); !w.Reset.Equal(at(12, 8, 0)) {
		t.Fatalf("window %+v", w)
	}
}
