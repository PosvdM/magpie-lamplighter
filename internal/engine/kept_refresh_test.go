package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// runKeptRefresh starts the scheduled refresh as the loop does at the end
// of a pass (startKeptRefresh), and serves it in the loop's place until it
// ends. It reports whether Magpie's kept quotas were read and applied for
// it.
func (e *Engine) runKeptRefresh(ctx context.Context, cfg config.Config) bool {
	if !e.startKeptRefresh(ctx) {
		return false
	}
	read := false
	for e.keptJob != nil {
		read = e.serveKeptJob(cfg).read || read
	}
	return read
}

// serveKeptJob serves the refresh in progress in the loop's place until a
// goroutine of it hands over a step, and returns what the loop made of it.
func (e *Engine) serveKeptJob(cfg config.Config) keptOutcome {
	for {
		job := e.keptJob
		select {
		case ask := <-job.asks:
			e.answerKeptAsk(job, ask)
		case step := <-job.results:
			return e.takeKeptStep(cfg, step)
		}
	}
}

// blockHost is a fakeHost whose RefreshKept, of a Claude account, blocks
// until release is closed or its context ends, and then answers a card
// read at that time. With sendFirst it tells that it sends
// (host.BeforeSend) before it blocks, as the refresh of Magpie waits for
// Claude Code's /usage; otherwise it blocks before, and a refresh whose
// context ends is not sent.
type blockHost struct {
	*fakeHost
	sendFirst bool
	release   chan struct{}
	entered   chan struct{}
	returned  chan struct{}

	mu    sync.Mutex
	calls []string
}

func newBlockHost(h *fakeHost, sendFirst bool) *blockHost {
	return &blockHost{fakeHost: h, sendFirst: sendFirst, release: make(chan struct{}), entered: make(chan struct{}), returned: make(chan struct{})}
}

func (h *blockHost) RefreshKept(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
	h.mu.Lock()
	h.calls = append(h.calls, pin)
	first := len(h.calls) == 1
	h.mu.Unlock()
	if first {
		close(h.entered)
		defer close(h.returned)
	}
	if h.sendFirst {
		if err := host.BeforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, err)
		}
	}
	select {
	case <-h.release:
	case <-ctx.Done():
		if h.sendFirst {
			return host.KeptQuota{}, false, ctx.Err()
		}
		return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, ctx.Err())
	}
	if !h.sendFirst {
		if err := host.BeforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, fmt.Errorf("%w: %w", host.ErrRefreshUnsent, err)
		}
	}
	now := h.fakeHost.now()
	return claudeCard(pin, now, now.Add(time.Hour), 70), true, nil
}

func (h *blockHost) refreshes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.calls...)
}

// waitClosed fails the test when ch is not closed within 5 seconds.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: timed out", what)
	}
}

// loopEngine starts the whole loop on the real clock with the Codex
// accounts of standardHost and the Claude account 3, whose kept reading
// is older than keptRefreshAge, so that the first pass starts a scheduled
// refresh of it on host h.
func loopEngine(t *testing.T, sendFirst bool) (*Engine, *fakeHost, *blockHost, string) {
	t.Helper()
	was := startupDelay
	startupDelay = 0
	t.Cleanup(func() { startupDelay = was })
	c := &clock{t: time.Now()}
	h := standardHost(c)
	h.now = time.Now
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-keptRefreshAge-time.Hour), c.t.Add(time.Hour), 40)}
	bh := newBlockHost(h, sendFirst)
	dir := t.TempDir()
	e := New(Options{Host: bh, Version: "test", DataDir: dir, Doer: h})
	cfg := config.Default()
	cfg.Timezone = "Asia/Shanghai"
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
	return e, h, bh, dir
}

// While a scheduled Claude refresh waits for Magpie, the loop goes on:
// it runs a scheduled round that comes due and the commands it is sent.
// A manual refresh of the same account waits for the scheduled refresh
// and answers with its result, without a refresh of its own.
func TestKeptRefreshDoesNotHoldTheLoop(t *testing.T) {
	e, h, bh, dir := loopEngine(t, true)
	waitClosed(t, bh.entered, "scheduled refresh")
	ctx := context.Background()

	queries := h.requestsTo(providers.CodexUsageURL)
	cfg := e.config()
	cfg.PollIntervalSeconds = 120
	e.Configure(cfg, nil)
	deadline := time.Now().Add(5 * time.Second)
	for h.requestsTo(providers.CodexUsageURL) == queries {
		if time.Now().After(deadline) {
			t.Fatal("no scheduled round while the refresh waits")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := e.Refresh(ctx, "1"); err != nil {
		t.Fatalf("manual refresh of a Codex account: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- e.Refresh(ctx, "3") }()
	select {
	case err := <-done:
		t.Fatalf("the manual refresh did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(bh.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("manual refresh of the account refreshed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the manual refresh is still waiting")
	}
	if got := bh.refreshes(); len(got) != 1 {
		t.Fatalf("refreshes %v", got)
	}
	e.Stop(5 * time.Second)
	state, _, err := (&store.StateFile{Path: dir + "/state.json"}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if r := state.KeptRefreshFor("3"); r.Sent == 0 || r.Tried == 0 || r.Failures != 0 {
		t.Fatalf("record on disk %+v", *r)
	}
}

// A stop cancels the scheduled refresh in progress, waits for its
// goroutine to end and then saves state.json, which keeps nothing of a
// refresh that was not sent.
func TestStopEndsTheKeptRefresh(t *testing.T) {
	e, _, bh, dir := loopEngine(t, false)
	waitClosed(t, bh.entered, "scheduled refresh")
	e.Stop(5 * time.Second)
	waitClosed(t, e.doneCh, "loop")
	select {
	case <-bh.returned:
	default:
		t.Fatal("the loop ended before the refresh's goroutine")
	}
	state, _, err := (&store.StateFile{Path: dir + "/state.json"}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if r := state.KeptRefreshFor("3"); r.Sent != 0 || r.Tried != 0 || r.Failures != 0 {
		t.Fatalf("record on disk %+v", *r)
	}
}

// A scheduled refresh whose save before sending the loop does not answer
// within keptAskWait is not sent: it is not recorded as tried, shows no
// error, keeps the round's turn and asks for another refresh.
func TestKeptRefreshNotSentWhenTheLoopIsBusy(t *testing.T) {
	was := keptAskWait
	keptAskWait = 50 * time.Millisecond
	t.Cleanup(func() { keptAskWait = was })
	e, _, renew, c := twoClaudeEngine(t)
	cfg := e.config()
	sh := &sendHost{renewHost: renew, c: c, dir: e.dataDir}
	e.host = sh
	if !e.startKeptRefresh(context.Background()) {
		t.Fatal("not started")
	}
	if out := e.serveKeptJob(cfg); !out.read || e.keptJob == nil {
		t.Fatalf("outcome %+v", out)
	}
	// The loop is busy: the request to save is not taken.
	out := e.takeKeptStep(cfg, <-e.keptJob.results)
	if !out.done || out.sent || !errors.Is(out.err, errKeptLoopBusy) {
		t.Fatalf("outcome %+v", out)
	}
	if len(sh.sentAts) != 0 || e.keptJob != nil {
		t.Fatalf("sent %v", sh.sentAts)
	}
	for _, pin := range []string{"3", "6"} {
		if r := e.state.KeptRefreshFor(pin); r.Tried != 0 || r.Sent != 0 || r.Failures != 0 {
			t.Fatalf("account %s: %+v", pin, *r)
		}
	}
	if e.keptRoundRefreshed || !e.keptRefreshWanted || claudeError(e) != "" {
		t.Fatalf("round refreshed %v, wanted %v, account error %q", e.keptRoundRefreshed, e.keptRefreshWanted, claudeError(e))
	}
	if !e.runKeptRefresh(context.Background(), cfg) || len(sh.sentAts) != 1 || !e.keptRoundRefreshed {
		t.Fatalf("sent %v, round refreshed %v", sh.sentAts, e.keptRoundRefreshed)
	}
}

// A manual refresh that runs out of time while it waits for the scheduled
// refresh of the same account fails with errKeptRefreshPending, without a
// refresh of its own; the scheduled refresh still ends as usual.
func TestManualRefreshWaitsForTheKeptRefreshWithinItsTime(t *testing.T) {
	shortManualBudget(t, 600*time.Millisecond, 200*time.Millisecond)
	e, h, _, _ := twoClaudeEngine(t)
	cfg := e.config()
	bh := newBlockHost(h, false)
	e.host = bh
	if !e.startKeptRefresh(context.Background()) {
		t.Fatal("not started")
	}
	e.serveKeptJob(cfg)
	waitClosed(t, bh.entered, "scheduled refresh")
	err := manualRefresh(e, "3")
	if err == nil || !strings.Contains(err.Error(), errKeptRefreshPending.reason) {
		t.Fatalf("err = %v", err)
	}
	if e.keptJob == nil || len(bh.refreshes()) != 1 {
		t.Fatalf("job %v, refreshes %v", e.keptJob, bh.refreshes())
	}
	close(bh.release)
	if out := e.serveKeptJob(cfg); !out.done || !out.sent || out.err != nil {
		t.Fatalf("outcome %+v", out)
	}
	if r := e.state.KeptRefreshFor("3"); r.Sent == 0 || r.Tried == 0 || !e.keptRoundRefreshed {
		t.Fatalf("record %+v, round refreshed %v", *r, e.keptRoundRefreshed)
	}
}
