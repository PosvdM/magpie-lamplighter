package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover the review of the scheduled refresh in its
// own goroutine (keptJob).

// jobHost is renewHost with a RefreshKept that runs refresh, in the
// goroutine of the scheduled refresh, and a KeptQuotas that runs kept
// when set, and counts its calls.
type jobHost struct {
	*renewHost
	refresh func(ctx context.Context, pin string) (host.KeptQuota, bool, error)
	kept    func(ctx context.Context) ([]host.KeptQuota, error)
	reads   atomic.Int32
}

func (h *jobHost) RefreshKept(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
	return h.refresh(ctx, pin)
}

func (h *jobHost) KeptQuotas(ctx context.Context) ([]host.KeptQuota, error) {
	h.reads.Add(1)
	if h.kept != nil {
		return h.kept(ctx)
	}
	return h.renewHost.KeptQuotas(ctx)
}

// beforeSend runs host.BeforeSend as a host does right before it sends,
// and returns the error of a refresh not sent when it fails.
func beforeSend(ctx context.Context) error {
	if err := host.BeforeSend(ctx); err != nil {
		return fmt.Errorf("%w: %w", host.ErrRefreshUnsent, err)
	}
	return nil
}

// jobEngine is twoClaudeEngine on a jobHost whose refresh is refresh.
func jobEngine(t *testing.T, refresh func(ctx context.Context, pin string) (host.KeptQuota, bool, error)) (*Engine, *fakeHost, *jobHost, *clock) {
	t.Helper()
	e, h, renew, c := twoClaudeEngine(t)
	jh := &jobHost{renewHost: renew, refresh: refresh}
	e.host = jh
	return e, h, jh, c
}

// serveAsk answers the request of the refresh in progress to save
// state.json before it is sent, in the loop's place.
func serveAsk(t *testing.T, e *Engine) {
	t.Helper()
	select {
	case ask := <-e.keptJob.asks:
		e.answerKeptAsk(e.keptJob, ask)
	case <-time.After(5 * time.Second):
		t.Fatal("no request to save")
	}
}

// A card the scheduled refresh brought is not applied over a newer
// reading the loop applied meanwhile: after the refresh, the loop reads
// Magpie's kept quotas itself. Here Magpie answered the refresh with a
// card with only an error, and the account recovered before the loop took
// the result: its windows stay, without the error.
func TestKeptRefreshAppliesNoOlderCard(t *testing.T) {
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return host.KeptQuota{Pin: pin, Unreadable: true, Reason: "signed out"}, true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	if !e.startKeptRefresh(ctx) || e.keptJob == nil {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	// Before the loop takes the result, it reads the recovered account.
	c.add(time.Minute)
	h.mu.Lock()
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 70), h.kept[1]}
	h.mu.Unlock()
	e.pollKept(ctx)
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent {
		t.Fatalf("outcome %+v", out)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Remaining != 70 || claudeError(e) != "" {
		t.Fatalf("window %+v, error %q", w, claudeError(e))
	}
}

// The time of sending of a scheduled refresh in state.json is never
// before the refresh is sent, whenever the loop saves: until the refresh
// returns, the loop keeps the time written ahead before it was sent; then
// the time it returned, when sooner.
func TestKeptRefreshSendTimeOnDiskIsNeverEarly(t *testing.T) {
	passed, send := make(chan struct{}), make(chan struct{})
	var sentAt time.Time
	var c *clock
	e, _, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		close(passed)
		<-send
		sentAt = c.t
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	<-passed
	// The loop saves again before the host gets to send the refresh.
	e.dirty = true
	e.saveState()
	c.add(5 * time.Second)
	close(send)
	r := <-e.keptJob.result
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	if onDisk := state.KeptRefreshFor("3").Sent; onDisk < ceilUnix(sentAt) {
		t.Fatalf("on disk %d, sent at %d", onDisk, sentAt.Unix())
	}
	c.add(time.Second)
	e.finishKeptJob(ctx, e.config(), r)
	if got := e.state.KeptRefreshFor("3").Sent; got < ceilUnix(sentAt) || got > ceilUnix(c.t) {
		t.Fatalf("recorded %d, sent at %d, returned at %d", got, sentAt.Unix(), c.t.Unix())
	}
}

// The goroutine of a scheduled refresh does not send it after the time
// of sending the loop saved (keptAnswer sendBy).
func TestKeptRefreshIsNotSentAfterTheSavedTime(t *testing.T) {
	job := &keptJob{asks: make(chan keptAsk)}
	go func() {
		ask := <-job.asks
		ask.reply <- keptAnswer{sendBy: time.Now().Add(-time.Millisecond)}
	}()
	if err := job.askSave(context.Background()); !errors.Is(err, errKeptSendLate) {
		t.Fatalf("err = %v", err)
	}
}

// A scheduled refresh whose account is no longer monitored by the time it
// is about to be sent, as when the Claude monitoring was switched off, is
// not sent, and leaves no record.
func TestKeptRefreshOfAnAccountGoneIsNotSent(t *testing.T) {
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
	// The loop loads the accounts without it.
	e.mu.Lock()
	delete(e.creds, "3")
	e.mu.Unlock()
	out := e.serveKeptJob(ctx, e.config())
	if out.sent || out.err != errRefreshAccountGone || sent.Load() != 0 {
		t.Fatalf("outcome %+v, sent %d", out, sent.Load())
	}
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*store.KeptRefreshState{e.state.KeptRefreshFor("3"), state.KeptRefreshFor("3")} {
		if r.Sent != 0 || r.Tried != 0 || r.Failures != 0 {
			t.Fatalf("record %+v", *r)
		}
	}
	if e.keptRoundRefreshed {
		t.Fatal("round refreshed")
	}
}

// A scheduled refresh that was sent takes the round's turn, and counts as
// failed when it failed, also when its account is no longer monitored by
// the time it returns: no other account is refreshed in the same round.
func TestSentKeptRefreshOfAnAccountGoneTakesTheTurn(t *testing.T) {
	e, _, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return host.KeptQuota{}, false, errors.New("Magpie failed")
	})
	ctx := context.Background()
	cfg := e.config()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	serveAsk(t, e)
	r := <-e.keptJob.result
	e.mu.Lock()
	delete(e.creds, "3")
	e.mu.Unlock()
	if out := e.finishKeptJob(ctx, cfg, r); !out.sent {
		t.Fatalf("outcome %+v", out)
	}
	if rec := e.state.KeptRefreshFor("3"); rec.Failures != 1 || rec.Tried != c.t.Unix() || rec.Sent == 0 {
		t.Fatalf("record %+v", *rec)
	}
	e.keptRefreshWanted = true
	if e.startKeptRefresh(ctx) || e.keptJob != nil {
		t.Fatal("a second refresh in the round")
	}
}

// hangSender is a notification channel that answers only when its context
// ends, or after 3 seconds.
type hangSender struct{}

func (hangSender) Send(ctx context.Context, _ notify.Message) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return nil
	}
}

// A manual refresh that waits for the scheduled refresh of its account
// ends within its time also when settling the scheduled refresh's result
// takes long, here a plan change notification that does not answer: the
// loop settles it within the manual refresh's context.
func TestManualRefreshSettlesTheKeptRefreshWithinItsTime(t *testing.T) {
	shortManualBudget(t, 800*time.Millisecond, 200*time.Millisecond)
	release := make(chan struct{})
	var c *clock
	e, h, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, ctx.Err())
		}
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
	})
	h.mu.Lock()
	for i := range h.kept {
		h.kept[i].Plan = "max"
	}
	h.mu.Unlock()
	if !e.startKeptRefresh(context.Background()) {
		t.Fatal("not started")
	}
	// Magpie's card after the refresh names another plan.
	h.mu.Lock()
	h.kept[0] = claudeCard("3", c.t, c.t.Add(time.Hour), 70)
	h.kept[0].Plan = "pro"
	h.mu.Unlock()
	e.alerts.Sender = hangSender{}
	time.AfterFunc(100*time.Millisecond, func() { close(release) })
	start := time.Now()
	_ = manualRefresh(e, "3")
	if took := time.Since(start); took > manualRefreshBudget+500*time.Millisecond {
		t.Fatalf("the manual refresh took %v", took)
	}
	if e.keptJob != nil || e.state.KeptRefreshFor("3").Sent == 0 {
		t.Fatalf("job %v, record %+v", e.keptJob, *e.state.KeptRefreshFor("3"))
	}
}

// A panic in the goroutine of a scheduled refresh after the refresh was
// sent leaves the refresh recorded as sent, also on disk: whether it was
// sent is not known.
func TestKeptRefreshPanicAfterTheSendKeepsTheRecord(t *testing.T) {
	e, _, _, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		panic("parse")
	})
	at := c.t.Unix()
	e.runKeptRefresh(context.Background(), e.config())
	state, _, err := e.stateFile.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []*store.KeptRefreshState{e.state.KeptRefreshFor("3"), state.KeptRefreshFor("3")} {
		if r.Sent == 0 || r.Tried != at {
			t.Fatalf("record %+v", *r)
		}
	}
	if r := e.state.KeptRefreshFor("3"); r.Failures != 1 || !e.keptRoundRefreshed {
		t.Fatalf("record %+v, round refreshed %v", *r, e.keptRoundRefreshed)
	}
}

// A panic while the loop settles the result of a scheduled refresh, here
// in a manual refresh that waited for it, leaves no refresh in progress:
// the next one can start, and a stop does not wait for a goroutine that
// has ended.
func TestPanicWhileSettlingTheKeptRefreshEndsIt(t *testing.T) {
	release := make(chan struct{})
	var c *clock
	e, _, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		<-release
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	cfg := e.config()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	jh.kept = func(context.Context) ([]host.KeptQuota, error) { panic("reading") }
	close(release)
	if err := manualRefresh(e, "3"); err == nil || !strings.Contains(err.Error(), "内部错误") {
		t.Fatalf("err = %v", err)
	}
	if e.keptJob != nil {
		t.Fatal("the refresh is still in progress")
	}
	done := make(chan struct{})
	go func() {
		e.stopKeptRefresh(cfg)
		close(done)
	}()
	waitClosed(t, done, "stop")
	jh.kept = nil
	c.add(keptRefreshAge)
	e.keptRoundRefreshed, e.keptRefreshWanted = false, true
	if !e.startKeptRefresh(ctx) || e.keptJob == nil {
		t.Fatal("no refresh started after the panic")
	}
	e.stopKeptRefresh(cfg)
}

// The goroutine of a scheduled refresh ends with the refresh, within
// keptJobTimeout, and reads nothing after it: the loop reads Magpie's
// kept quotas after the refresh itself.
func TestKeptRefreshGoroutineEndsWithTheRefresh(t *testing.T) {
	var deadline time.Time
	var c *clock
	e, _, jh, c := jobEngine(t, func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		deadline, _ = ctx.Deadline()
		if err := beforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		return claudeCard(pin, c.t, c.t.Add(time.Hour), 70), true, nil
	})
	ctx := context.Background()
	start := time.Now()
	if !e.startKeptRefresh(ctx) {
		t.Fatal("not started")
	}
	reads := jh.reads.Load()
	serveAsk(t, e)
	r := <-e.keptJob.result
	if end := time.Now(); deadline.Before(start.Add(keptJobTimeout())) || deadline.After(end.Add(keptJobTimeout())) {
		t.Fatalf("deadline %v after the start, %v after the end", deadline.Sub(start), deadline.Sub(end))
	}
	if got := jh.reads.Load(); got != reads {
		t.Fatalf("the goroutine read Magpie's kept quotas %d times", got-reads)
	}
	if out := e.finishKeptJob(ctx, e.config(), r); out.err != nil || jh.reads.Load() != reads+1 {
		t.Fatalf("outcome %+v, reads %d", out, jh.reads.Load()-reads)
	}
}

// syncClock is a clock the loop and the test can share.
type syncClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *syncClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *syncClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// While a scheduled Claude refresh waits for Magpie, the whole loop, on a
// clock the test moves, runs the query before a Codex reset (probes) and
// the ignition after it, both when they come due.
func TestKeptRefreshLetsProbesAndIgnitionRun(t *testing.T) {
	was := startupDelay
	startupDelay = 0
	t.Cleanup(func() { startupDelay = was })
	start := time.Date(2026, 12, 1, 10, 0, 1, 0, shanghai)
	reset := start.Add(2 * time.Minute)
	c := &syncClock{t: start}
	h := standardHost(&clock{t: start})
	h.now = c.now
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", start.Add(-keptRefreshAge-time.Hour), start.Add(time.Hour), 40)}
	h.http = func(req httpRequest) httpResponse {
		if req.URL != providers.CodexUsageURL {
			return httpResponse{StatusCode: 404}
		}
		body := `{"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":18000,"reset_at":` +
			strconv.FormatInt(reset.Unix(), 10) + `},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_after_seconds":86400}}}`
		return httpResponse{StatusCode: 200, Body: []byte(body)}
	}
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) { return host.ModelResponse{StatusCode: 200}, nil }
	bh := newBlockHost(h, true)
	e := New(Options{Host: bh, Version: "test", DataDir: t.TempDir(), Now: c.now, Doer: h})
	cfg := config.Default()
	cfg.Timezone = "Asia/Shanghai"
	cfg.Ignition.Enabled = true
	e.Configure(cfg, nil)
	e.Start()
	t.Cleanup(func() {
		select {
		case <-bh.release:
		default:
			close(bh.release)
		}
		e.Stop(5 * time.Second)
	})
	waitClosed(t, bh.entered, "scheduled refresh")
	// Once a pass has run, the refresh has been sent and waits.
	waitFor := func(what string, done func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !done() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: timed out", what)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	executed := func() int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.executed)
	}
	queries, ignitions := h.requestsTo(providers.CodexUsageURL), executed()

	// The query before the reset.
	c.set(reset.Add(-probeOffset + time.Second))
	e.wake()
	waitFor("probe", func() bool { return h.requestsTo(providers.CodexUsageURL) > queries })
	// The ignition after it.
	c.set(reset.Add(time.Duration(cfg.Ignition.GraceSeconds+1) * time.Second))
	e.wake()
	waitFor("ignition", func() bool { return executed() > ignitions })
	select {
	case <-bh.returned:
		t.Fatal("the scheduled refresh has ended")
	default:
	}
	if got := bh.refreshes(); len(got) != 1 || got[0] != "3" {
		t.Fatalf("refreshes %v", got)
	}
}
