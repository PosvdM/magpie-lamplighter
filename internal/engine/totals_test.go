package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// codexUse is what the fake vendor answers for a Codex account.
type codexUse struct {
	five, week   float64 // remaining percentages
	reset        time.Time
	noFive, fail bool
	plan         string
}

// totalRig runs the rounds of an engine with Codex accounts "a", "b" and
// so on.
type totalRig struct {
	t      *testing.T
	c      *clock
	h      *fakeHost
	dir    string
	e      *Engine
	sender *fakeSender
	mu     sync.Mutex
	use    map[string]*codexUse
}

func newTotalRig(t *testing.T, pins ...string) *totalRig {
	r := &totalRig{t: t, c: &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}, dir: t.TempDir(), use: map[string]*codexUse{}}
	r.h = &fakeHost{files: map[string]string{}, credErrs: map[string]error{}, keptOnly: true}
	r.h.http = func(req httpRequest) httpResponse {
		if req.URL != providers.CodexUsageURL {
			return httpResponse{StatusCode: 404}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		u := r.use[strings.TrimPrefix(req.Headers.Get("Authorization"), "Bearer ")]
		if u == nil || u.fail {
			return httpResponse{StatusCode: 500}
		}
		window := func(remaining float64, seconds int, reset time.Time) map[string]any {
			return map[string]any{"used_percent": 100 - remaining, "limit_window_seconds": seconds, "reset_at": reset.Unix()}
		}
		limit := map[string]any{"primary_window": window(u.five, 18000, u.reset), "secondary_window": window(u.week, 604800, u.reset.Add(72*time.Hour))}
		if u.noFive {
			delete(limit, "primary_window")
		}
		body, _ := json.Marshal(map[string]any{"rate_limit": limit, "plan_type": u.plan})
		return httpResponse{StatusCode: 200, Body: body}
	}
	for _, pin := range pins {
		r.add(pin, 90)
	}
	r.start()
	return r
}

func (r *totalRig) add(pin string, five float64) {
	r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "codex", Email: pin + pin + "@example.com"})
	r.h.files[pin] = fmt.Sprintf(`{"access_token":%q}`, pin)
	r.use[pin] = &codexUse{five: five, week: 90, reset: r.c.t.Add(4 * time.Hour), plan: "plus"}
}

func (r *totalRig) start() {
	r.e, r.sender = newTestEngineIn(r.t, r.h, r.c, r.dir)
	cfg := r.e.config()
	cfg.Ignition.Enabled = false
	r.configure(cfg)
}

func (r *totalRig) restart() {
	r.e.saveState()
	r.start()
}

func (r *totalRig) configure(cfg config.Config) {
	r.e.Configure(cfg, nil)
	r.e.alerts.Cfg = cfg
}

// round runs a scheduled round after d and returns the total
// notifications, as "<type> <window>".
func (r *totalRig) round(d time.Duration) []string {
	r.t.Helper()
	r.c.add(d)
	r.sender.sent = nil
	ctx := context.Background()
	r.e.poll(ctx, r.e.config(), r.c.t, "", true)
	r.e.pollKept(ctx)
	r.e.processTotals(ctx, r.e.config(), r.c.t)
	return r.totals()
}

func (r *totalRig) totals() []string {
	r.t.Helper()
	var out []string
	for _, msg := range r.sender.sent {
		for _, item := range msg.Items {
			if item.Scope == "total" {
				out = append(out, item.Type+" "+item.Window)
				if strings.Contains(fmt.Sprintf("%+v", msg), "example.com") {
					r.t.Fatalf("email in %+v", msg)
				}
			}
		}
	}
	return out
}

func (r *totalRig) want(got []string, want ...string) {
	r.t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		r.t.Fatalf("got %v, want %v", got, want)
	}
}

func (r *totalRig) single(pin string) bool {
	return r.e.singleQuotaWindow("codex:"+pin+":codex:main", quota.WindowFiveHour)
}

func (r *totalRig) off(pin string, off bool) {
	for i := range r.h.auths {
		if r.h.auths[i].AuthIndex == pin {
			r.h.auths[i].Disabled = off
		}
	}
}

const pollGap = 5 * time.Minute

func TestTotalOfTwoAccounts(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	if r.single("a") || r.single("b") {
		t.Fatal("two accounts are not single")
	}
	r.use["a"].five, r.use["b"].five = 0, 80
	r.want(r.round(pollGap), "notice five-hour")
	r.use["b"].five = 0
	r.want(r.round(pollGap), "exhausted five-hour")
	// Notified across a restart, and written only when it changed.
	r.restart()
	r.want(r.round(pollGap))
	r.e.saveState()
	r.e.processTotals(context.Background(), r.e.config(), r.c.t)
	if r.e.dirty {
		t.Fatal("an unchanged total is written again")
	}
	// One account resets: half the total is back.
	r.use["a"].five, r.use["a"].reset = 100, r.c.t.Add(5*time.Hour)
	r.want(r.round(pollGap), "recovery five-hour")
	r.use["b"].five, r.use["b"].reset = 100, r.c.t.Add(6*time.Hour)
	r.want(r.round(pollGap))
}

// While one account cannot be read, the other alone is neither the total
// nor a single account, before and after a restart.
func TestTotalWaitsForMissingReading(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.use["b"].five = 80
	r.want(r.round(0))
	r.use["a"].five, r.use["b"].fail = 0, true
	for range 5 {
		r.want(r.round(pollGap))
		if r.single("a") {
			t.Fatal("a is not single while b cannot be read")
		}
	}
	r.restart()
	r.want(r.round(pollGap))
	if r.single("a") || len(r.e.state.Totals) != 2 {
		t.Fatalf("after a restart: single %v, totals %+v", r.single("a"), r.e.state.Totals)
	}
	r.use["b"].fail = false
	r.want(r.round(pollGap), "notice five-hour")
	// A reading whose reset has passed no longer tells anything.
	r.use["a"].five, r.use["b"].five = 0, 1
	r.use["b"].reset = r.c.t.Add(pollGap + time.Minute)
	r.want(r.round(pollGap), "critical five-hour")
	r.use["b"].five = 0
	r.want(r.round(2 * time.Minute))
}

func TestTotalFollowsAccounts(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	r.use["a"].five, r.use["b"].five = 5, 5
	r.want(r.round(pollGap), "critical five-hour")
	// A new account that cannot be read yet, then can: no recovery.
	r.add("c", 100)
	r.h.credErrs["c"] = errors.New("no sign-in")
	r.want(r.round(pollGap))
	delete(r.h.credErrs, "c")
	r.want(r.round(pollGap))
	// Switched off, it leaves at once: no fall.
	r.off("c", true)
	r.want(r.round(pollGap))
	r.use["b"].five = 4
	r.want(r.round(pollGap))
	cfg := r.e.config()
	cfg.AccountWeights = map[string]float64{"b": 20}
	r.use["b"].five = 60
	r.want(r.round(pollGap), "recovery five-hour")
	r.configure(cfg)
	r.want(r.round(pollGap))
	if m := r.e.state.Totals["codex|GPT|five-hour"].Members["codex:b:codex:main"]; m == nil || m.Weight != 20 {
		t.Fatalf("member %+v", m)
	}
	// Another plan brings another default weight.
	r.use["a"].plan, r.use["a"].five = "pro", 100
	r.want(r.round(pollGap))
	// The only account left is single, and has no total.
	r.off("a", true)
	r.want(r.round(pollGap))
	if !r.single("b") || len(r.e.state.Totals) != 0 {
		t.Fatalf("single %v, totals %+v", r.single("b"), r.e.state.Totals)
	}
	r.use["b"].five = 0
	r.want(r.round(pollGap))
	r.off("a", false)
	r.want(r.round(pollGap))
	if r.single("b") {
		t.Fatal("two accounts again")
	}
}

// An account Magpie lists no more may be back with the next list; it
// counts as removed after totalAbsentGrace.
func TestTotalAccountNotListed(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	all := r.h.auths
	r.h.auths = all[:1]
	r.use["a"].five = 0
	r.want(r.round(pollGap))
	if r.single("a") {
		t.Fatal("b may be back")
	}
	r.h.auths = all
	r.want(r.round(pollGap), "notice five-hour")
	r.h.auths = all[:1]
	r.want(r.round(pollGap))
	r.want(r.round(totalAbsentGrace))
	if !r.single("a") || len(r.e.state.Totals) != 0 {
		t.Fatalf("single %v, totals %+v", r.single("a"), r.e.state.Totals)
	}
}

// An account without the window is no part of its total.
func TestTotalWithoutWindow(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.use["b"].noFive = true
	r.want(r.round(0))
	if !r.single("a") || r.e.singleQuotaWindow("codex:a:codex:main", quota.WindowSevenDay) {
		t.Fatal("only a has a 5-hour window, both have a 7-day one")
	}
	// Known across a restart, also while b cannot be read.
	r.use["b"].fail = true
	r.restart()
	r.want(r.round(pollGap))
	if !r.single("a") {
		t.Fatal("b is known to have no 5-hour window")
	}
	if r.e.singleQuotaWindow("codex:a:codex:main", "no-such-window") || r.e.singleQuotaWindow("codex:x:codex:main", quota.WindowFiveHour) {
		t.Fatal("an unknown window or group is not single")
	}
}

func TestTotalOfHiddenGroup(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	shown := r.e.config()
	hidden := shown
	hidden.HiddenGroups = []string{"codex|GPT"}
	r.configure(hidden)
	// Hidden while no total can be told either.
	r.use["a"].five, r.use["b"].five, r.use["b"].fail = 5, 5, true
	r.want(r.round(time.Hour))
	r.configure(shown)
	r.use["b"].fail = false
	r.want(r.round(pollGap))
	r.want(r.round(pollGap))
	r.use["a"].five = 90
	r.want(r.round(pollGap), "recovery five-hour")
}

// Claude accounts: a window known to have reset counts as full, but the
// total recovers with Magpie's next reading; an account Magpie cannot
// read stops the total.
func TestTotalOfClaudeAccounts(t *testing.T) {
	r := newTotalRig(t)
	r.h.auths = []authEntry{{AuthIndex: "a", Name: "a", Provider: "claude"}, {AuthIndex: "b", Name: "b", Provider: "claude"}}
	single := func() bool { return r.e.singleQuotaWindow("claude:a:claude:main", quota.WindowFiveHour) }
	start := r.c.t
	card := func(pin string, remaining float64, reset time.Duration) host.KeptQuota {
		return claudeCard(pin, r.c.t, start.Add(reset), remaining)
	}
	r.h.kept = []host.KeptQuota{card("a", 60, time.Hour), card("b", 60, 3*time.Hour)}
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept = []host.KeptQuota{card("a", 0, time.Hour), card("b", 0, 3*time.Hour)}
	r.want(r.round(0), "exhausted five-hour")
	// The reset of a has passed; nothing has read it since.
	r.want(r.round(time.Hour))
	if w := statusWindow(r.e, "a", quota.WindowFiveHour); w.Remaining != 100 {
		t.Fatalf("window %+v", w)
	}
	r.h.kept[0] = card("a", 90, 6*time.Hour)
	r.want(r.round(0), "recovery five-hour")
	// Magpie cannot read b: its windows are gone, its reading unknown.
	good := r.h.kept[1]
	r.h.kept[1] = host.KeptQuota{Pin: "b", Unreadable: true, Reason: "no answer"}
	r.c.add(pollGap)
	r.h.kept[0] = card("a", 0, 6*time.Hour)
	r.want(r.round(0))
	if single() {
		t.Fatal("b cannot be read for now")
	}
	r.restart()
	r.want(r.round(pollGap))
	if single() {
		t.Fatal("b cannot be read after a restart")
	}
	r.h.kept[1] = good
	r.h.kept[1].ReadAt = r.c.t
	r.want(r.round(pollGap), "exhausted five-hour")
}

func readState(dir string) string {
	raw, _ := os.ReadFile(filepath.Join(dir, "state.json"))
	return string(raw)
}

// The loop itself processes the totals of a passive reading.
func TestLoopProcessesTotals(t *testing.T) {
	was := startupDelay
	startupDelay = 0
	defer func() { startupDelay = was }()
	r := newTotalRig(t, "a", "b")
	r.c.t = time.Now()
	for _, u := range r.use {
		u.reset = r.c.t.Add(4 * time.Hour)
	}
	dir := t.TempDir()
	e := New(Options{Host: r.h, Version: "test", DataDir: dir, Doer: r.h})
	cfg := config.Default()
	e.Configure(cfg, nil)
	e.Start()
	defer e.Stop(5 * time.Second)
	deadline := time.Now().Add(10 * time.Second)
	seen := func(want string) {
		t.Helper()
		for {
			if raw := readState(dir); strings.Contains(raw, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("state has no %s", want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	seen(`"codex|GPT|five-hour"`)
	now := time.Now()
	e.ObservePassive("a", []quota.RawGroup{{Key: "codex:main", SourceLabel: "GPT", Windows: []quota.Window{
		{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 31, Reset: now.Add(4 * time.Hour), Period: quota.FiveHours}}}}, now)
	seen(`"remaining": 60.5`)
}

func TestTotalKeyMatchesItem(t *testing.T) {
	if got := totalKey("antigravity", "Claude / GPT", "3p-5h"); got != "antigravity|Claude / GPT|3p-5h" {
		t.Fatal(got)
	}
	// A stored total without a shown window is found by its key.
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	r.e.mu.Lock()
	r.e.groups = map[string]*GroupView{}
	total := r.e.quotaTotalsLocked(r.e.cfg, r.c.t, "")["codex|GPT|five-hour"]
	r.e.mu.Unlock()
	if total == nil || total.provider != "codex" || total.label != "GPT" || total.window != "five-hour" || !total.missing {
		t.Fatalf("total %+v", total)
	}
}

// An Antigravity account Magpie has not read yet may have quota left: the
// other one is not single, and there is no total.
func TestTotalWithAccountNeverRead(t *testing.T) {
	r := newTotalRig(t)
	r.h.auths = []authEntry{{AuthIndex: "a", Name: "a", Provider: "agy-cli"}, {AuthIndex: "b", Name: "b", Provider: "agy-cli"}}
	card := func(pin string, remaining float64) host.KeptQuota {
		return host.KeptQuota{Pin: pin, ReadAt: r.c.t, Groups: []quota.RawGroup{{Key: "antigravity:gemini-models", SourceLabel: "Gemini", Windows: []quota.Window{
			{ID: "gemini-weekly", Label: quota.LabelSevenDay, Remaining: remaining, Reset: r.c.t.Add(72 * time.Hour), Period: quota.SevenDays}}}}}
	}
	single := func() bool { return r.e.singleQuotaWindow("antigravity:a:antigravity:gemini-models", "gemini-weekly") }
	r.h.kept = []host.KeptQuota{card("a", 60), {Pin: "b", NotRead: true}}
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept[0] = card("a", 0)
	r.want(r.round(0))
	if single() || len(r.e.state.Totals) != 0 {
		t.Fatalf("single %v, totals %+v", single(), r.e.state.Totals)
	}
	// Once read, the total starts; an old reading holds until its reset.
	r.h.kept[1] = card("b", 60)
	r.want(r.round(0))
	r.h.kept[1] = card("b", 30)
	r.h.kept[1].ReadAt = r.c.t.Add(time.Second)
	r.want(r.round(24*time.Hour), "low gemini-weekly")
	// An account whose usage is switched off leaves a single one.
	r.h.auths[1].Disabled = true
	r.want(r.round(pollGap))
	if !single() {
		t.Fatal("a is the only account")
	}
}

// A total delivered to the real inbox or by push alone is not repeated by
// the retries of the other, across restarts hours apart. It is on disk when
// processTotals returns.
func TestTotalDeliveryAcrossRestarts(t *testing.T) {
	for _, pushFails := range []bool{true, false} {
		r := newTotalRig(t, "a", "b")
		var pushed []string
		failing := true
		sender := senderFunc(func(msg notify.Message) error {
			if failing && pushFails {
				return errors.New("down")
			}
			pushed = append(pushed, msg.Items[0].Type)
			return nil
		})
		all := &config.NotificationChannel{Scopes: []string{config.ScopeTotal}, Types: []string{config.TypeCritical, config.TypeRecovery}}
		start := func() {
			// On from the first config: one with MCP off empties the inbox.
			cfg := r.e.config()
			cfg.NotificationChannels.MCP.Enabled = true
			r.e = New(Options{Host: r.h, Version: "test", DataDir: r.dir, Now: r.c.now, Doer: r.h})
			r.e.Configure(cfg, nil)
			if err := r.e.openStores(cfg); err != nil {
				t.Fatal(err)
			}
			r.e.applyRuntimeConfig(cfg)
			r.e.alerts.Sender = &notify.Fanout{Channels: []notify.Channel{{Name: "Bark", Sender: sender, Filter: all}},
				Inbox: &notify.Inbox{Filter: all, Put: func(items []notify.Item) error {
					if failing && !pushFails {
						return errors.New("disk full")
					}
					return r.e.enqueueNotifications(items)
				}}}
		}
		start()
		check := func(finished, other string) {
			t.Helper()
			page, err := r.e.inbox.Page(store.InboxQuery{Limit: 100}, r.c.t)
			if err != nil {
				t.Fatal(err)
			}
			var queued []string
			for _, item := range page.Notifications {
				queued = append(queued, item.Type)
			}
			push, queue := finished, other
			if pushFails {
				push, queue = other, finished
			}
			if got := strings.Join(pushed, " "); got != push {
				t.Fatalf("pushed %q, want %q", got, push)
			}
			if got := strings.Join(queued, " "); got != queue {
				t.Fatalf("queued %q, want %q", got, queue)
			}
		}
		r.round(0)
		r.use["a"].five, r.use["b"].five = 5, 5
		r.round(pollGap)
		check("critical", "")
		for range 3 {
			// Not saved by the rig: a crash right after processTotals.
			start()
			r.use["a"].reset, r.use["b"].reset = r.use["a"].reset.Add(3*time.Hour), r.use["b"].reset.Add(3*time.Hour)
			r.round(3 * time.Hour)
		}
		check("critical", "")
		failing = false
		start()
		r.round(pollGap)
		check("critical", "critical")
		r.use["a"].five, r.use["a"].reset = 100, r.c.t.Add(5*time.Hour)
		failing = true
		r.round(pollGap)
		failing = false
		start()
		r.round(50 * time.Minute)
		r.round(pollGap)
		check("critical recovery", "critical recovery")
	}
}

type senderFunc func(notify.Message) error

func (f senderFunc) Send(_ context.Context, msg notify.Message) error { return f(msg) }
