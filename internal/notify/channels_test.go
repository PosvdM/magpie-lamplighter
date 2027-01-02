package notify

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func filter(scopes, types string) *config.NotificationChannel {
	return &config.NotificationChannel{Scopes: strings.Fields(scopes), Types: strings.Fields(types)}
}

// inbox records what reaches the MCP inbox.
type inbox struct {
	items []Item
	err   error
	tries int
}

func (b *inbox) with(f *config.NotificationChannel) *Inbox {
	return &Inbox{Filter: f, Put: func(items []Item) error {
		b.tries++
		if b.err == nil {
			b.items = append(b.items, items...)
		}
		return b.err
	}}
}

func (b *inbox) types() string {
	var out []string
	for _, item := range b.items {
		out = append(out, item.Scope+":"+item.Window+":"+item.Type)
	}
	return strings.Join(out, " ")
}

func namedGroup(five, seven float64, now time.Time) Group {
	g := group(five, seven, now)
	g.Provider, g.SourceLabel, g.Account = "codex", "GPT", "***eg"
	return g
}

var batchStart = time.Date(2026, 10, 4, 1, 0, 0, 0, time.UTC)

// reload is st as read back after a restart.
func reload(t *testing.T, st *store.State) *store.State {
	t.Helper()
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	out := store.NewState()
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Two windows cross different thresholds in one reading. Each channel gets
// the ones it selected and no trace of the other, whichever is worse.
func TestBatchIsSplitByChannel(t *testing.T) {
	bark, hook, none, in := &fakeSender{}, &fakeSender{}, &fakeSender{}, &inbox{}
	f := &Fanout{Channels: []Channel{
		{Name: "Bark", Sender: bark, Filter: filter("account", "critical")},
		{Name: "Webhook", Sender: hook, Filter: filter("account", "low")},
		{Name: "None", Sender: none, Filter: filter("total", "low critical")},
	}, Inbox: in.with(filter("account", "low critical"))}
	var logged []string
	a := &Alerts{Cfg: config.Default(), Sender: f, OnSent: func(m Message) { logged = append(logged, m.Title) }}
	st, now := store.NewState(), batchStart
	a.ProcessGroup(context.Background(), st, namedGroup(80, 80, now), now)
	a.ProcessGroup(context.Background(), st, namedGroup(8, 15, now), now)
	if len(bark.sent) != 1 || len(hook.sent) != 1 || len(none.sent) != 0 || len(logged) != 1 {
		t.Fatalf("bark %d hook %d none %d logged %v", len(bark.sent), len(hook.sent), len(none.sent), logged)
	}
	if m := bark.sent[0]; !strings.HasPrefix(m.Title, "🔴 GPT#eg · 5h 8%") || strings.Contains(m.Title+m.Body, "7d") || m.Level != LevelTimeSensitive || len(m.Items) != 1 {
		t.Fatalf("bark %+v", m)
	}
	if m := hook.sent[0]; !strings.HasPrefix(m.Title, "🟠 GPT#eg · 7d 15%") || strings.Contains(m.Title+m.Body, "5h") || m.Level != LevelActive {
		t.Fatalf("webhook %+v", m)
	}
	if got := in.types(); got != "account:five-hour:critical account:seven-day:low" {
		t.Fatalf("inbox %s", got)
	}
	if i := in.items[0]; i.Account != "***eg" || i.Group != "GPT" || i.Provider != "codex" || *i.RemainingPercent != 8 || i.ResetAt != "2026-10-04T06:00:00Z" {
		t.Fatalf("item %+v", i)
	}
}

// A type nobody selected is done with: no retry, no failure, and nothing
// is sent when it is selected later.
func TestUnselectedTypeIsDropped(t *testing.T) {
	bark := &fakeSender{}
	f := &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("account", "critical")}}}
	a := &Alerts{Cfg: config.Default(), Sender: f, OnSent: func(m Message) { t.Errorf("logged %q", m.Title) }, OnError: func(_ Message, err error) { t.Error(err) }}
	st, now := store.NewState(), batchStart
	a.ProcessGroup(context.Background(), st, namedGroup(80, 80, now), now)
	a.ProcessGroup(context.Background(), st, namedGroup(15, 80, now), now)
	if got := st.Group("codex:1:codex:main").Windows[quota.WindowFiveHour]; got.NotifiedSeverity != SeverityLow || len(got.Undelivered) != 0 {
		t.Fatalf("state %+v", got)
	}
	f.Channels[0].Filter = filter("account", "low critical")
	a.ProcessGroup(context.Background(), st, namedGroup(15, 80, now), now)
	if len(bark.sent) != 0 {
		t.Fatalf("sent %+v", bark.sent)
	}
}

// While the push fails the inbox holds the item once, also after a restart,
// and a later drop below the next threshold is a new item.
func TestPushRetriesDoNotRepeatInbox(t *testing.T) {
	bark, in := &fakeSender{fail: true}, &inbox{}
	all := filter("account", "notice low critical exhausted recovery reminder")
	a := alerts(config.Default(), &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: all}}, Inbox: in.with(all)})
	failures := 0
	a.OnError = func(Message, error) { failures++ }
	st, now := store.NewState(), batchStart
	step := func(five float64) {
		t.Helper()
		st = reload(t, st)
		g := namedGroup(five, 100, batchStart)
		now = now.Add(5 * time.Minute)
		a.ProcessGroup(context.Background(), st, g, now)
	}
	step(80)
	for _, five := range []float64{19, 18, 21, 18, 9, 11, 9} {
		step(five)
	}
	if got := in.types(); got != "account:five-hour:low account:five-hour:critical" || failures != 7 {
		t.Fatalf("inbox %s, failures %d", got, failures)
	}
	// Quota that came back within the cycle and drops again is news.
	step(60)
	step(19)
	if got := in.types(); !strings.HasSuffix(got, "critical account:five-hour:low") {
		t.Fatalf("inbox %s", got)
	}
	bark.fail = false
	step(19)
	step(19)
	if len(bark.sent) != 1 || len(in.items) != 3 {
		t.Fatalf("bark %d, inbox %s", len(bark.sent), in.types())
	}
}

// The other way round a failing inbox does not repeat the push.
func TestInboxRetriesDoNotRepeatPush(t *testing.T) {
	bark, in := &fakeSender{}, &inbox{err: errors.New("disk full")}
	all := filter("account", "recovery reminder")
	cfg := config.Default()
	cfg.RecoveryNotify.FiveHour, cfg.ResetReminder.FiveHour = config.RecoveryAll, config.ReminderAll
	var logged, failed []string
	a := alerts(cfg, &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: all}}, Inbox: in.with(all)})
	a.OnSent = func(m Message) { logged = append(logged, m.Kind) }
	a.OnError = func(_ Message, err error) { failed = append(failed, err.Error()) }
	st := store.NewState()
	reset := batchStart.Add(2 * time.Hour)
	step := func(left float64, reset, now time.Time) {
		st = reload(t, st)
		a.ProcessGroup(context.Background(), st, fiveHour(left, reset), now)
	}
	step(60, reset, batchStart)
	step(60, reset, reset.Add(-50*time.Minute))
	step(60, reset, reset.Add(-45*time.Minute))
	in.err = nil
	step(60, reset, reset.Add(-40*time.Minute))
	step(60, reset, reset.Add(-35*time.Minute))
	in.err = errors.New("disk full")
	next := reset.Add(5 * time.Hour)
	step(100, next, reset.Add(time.Minute))
	in.err = nil
	step(100, next, reset.Add(2*time.Minute))
	step(100, next, reset.Add(3*time.Minute))
	if got := in.types(); got != "account:five-hour:reminder account:five-hour:recovery" || in.tries != 5 {
		t.Fatalf("inbox %s after %d tries", got, in.tries)
	}
	if !reflect.DeepEqual(logged, []string{KindReminder, KindRecovery}) || len(failed) != 3 || !strings.HasPrefix(failed[0], "MCP") {
		t.Fatalf("logged %v, failed %v", logged, failed)
	}
}

// A window only one account has serves channels for the account and for the
// total, once each, and the inbox never sees the internal scope.
func TestSingleAccountServesBothScopes(t *testing.T) {
	for _, tc := range []struct {
		scopes, want, account string
	}{{"account", "account", "***eg"}, {"total", "total", ""}, {"total account", "account", "***eg"}, {"", "", ""}} {
		bark, in := &fakeSender{}, &inbox{}
		f := filter(tc.scopes, "critical")
		a := alerts(config.Default(), &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: f}}, Inbox: in.with(f)})
		st := store.NewState()
		for _, left := range []float64{80, 8} {
			g := namedGroup(left, 80, batchStart)
			g.Single = map[string]bool{quota.WindowFiveHour: true}
			a.ProcessGroup(context.Background(), st, g, batchStart)
		}
		if tc.want == "" {
			if len(bark.sent)+len(in.items) != 0 {
				t.Errorf("no scope: %d, %s", len(bark.sent), in.types())
			}
			continue
		}
		if len(bark.sent) != 1 || len(in.items) != 1 || in.items[0].Scope != tc.want || in.items[0].Account != tc.account {
			t.Errorf("%q: bark %d, items %+v", tc.scopes, len(bark.sent), in.items)
		}
	}
}

// singleRig feeds an account whose 5-hour window no other account has, and
// whose week others share unless both is set, to a Bark of totals, a webhook
// of accounts and one of both scopes, and an inbox of totals.
type singleRig struct {
	t                  *testing.T
	a                  *Alerts
	st                 *store.State
	total, account, or *fakeSender
	in                 *inbox
	both               bool
}

func newSingleRig(t *testing.T, both bool) *singleRig {
	r := &singleRig{t: t, st: store.NewState(), total: &fakeSender{}, account: &fakeSender{}, or: &fakeSender{}, in: &inbox{}, both: both}
	const types = "notice low critical exhausted recovery reminder"
	cfg := config.Default()
	cfg.Timezone = "UTC"
	cfg.RecoveryNotify.FiveHour, cfg.ResetReminder.FiveHour = config.RecoveryAll, config.ReminderAll
	cfg.RecoveryNotify.SevenDay, cfg.ResetReminder.SevenDay = config.RecoveryAll, config.ReminderAll
	r.a = alerts(cfg, &Fanout{Channels: []Channel{
		{Name: "Bark", Sender: r.total, Filter: filter("total", types)},
		{Name: "Webhook", Sender: r.account, Filter: filter("account", types)},
		{Name: "Or", Sender: r.or, Filter: filter("account total", types)},
	}, Inbox: r.in.with(filter("total", types))})
	return r
}

// read processes a reading, after a restart, and returns what the channels
// of totals, of accounts and of both got of it.
func (r *singleRig) read(five, week float64, reset, now time.Time) (total, account, or []Message) {
	r.t.Helper()
	r.total.sent, r.account.sent, r.or.sent = nil, nil, nil
	g := namedGroup(five, week, now)
	g.Single = map[string]bool{quota.WindowFiveHour: true, quota.WindowSevenDay: r.both}
	for i := range g.Windows {
		g.Windows[i].Reset = reset
		if quota.IsSevenDay(g.Windows[i]) {
			g.Windows[i].Reset = reset.Add(87 * time.Hour)
		}
	}
	r.st = reload(r.t, r.st)
	r.a.ProcessGroup(context.Background(), r.st, g, now)
	return r.total.sent, r.account.sent, r.or.sent
}

// Whatever the type, a channel of totals reads the alert of a window only one
// account has under the name of the total, and of the other windows only the
// ones that account has alone. The other channels read the account as ever.
func TestTotalChannelReadsNoAccount(t *testing.T) {
	first, next := batchStart.Add(3*time.Hour), batchStart.Add(8*time.Hour)
	for _, both := range []bool{false, true} {
		r := newSingleRig(t, both)
		r.read(80, 73, first, batchStart)
		for i, step := range []struct {
			kind, title string // of the total
			five        float64
			reset, now  time.Time
		}{
			{"low", "🟠 GPT 合计 · 5h 15% | 03h", 15, first, batchStart.Add(time.Minute)},
			{"critical", "🔴 GPT 合计 · 5h 5% | 03h", 5, first, batchStart.Add(2 * time.Minute)},
			{"exhausted", "🔴 GPT 合计 · 5h 0% | 03h", 0, first, batchStart.Add(3 * time.Minute)},
			{"reminder", "⏰ GPT 合计 · 5h 重置提醒", 0, first, first.Add(-30 * time.Minute)},
			{"recovery", "✅ GPT 合计 · 5h 已恢复", 100, next, first.Add(time.Minute)},
		} {
			total, account, or := r.read(step.five, 73, step.reset, step.now)
			if len(total) != 1 || len(account) != 1 || len(or) != 1 || len(r.in.items) != i+1 {
				t.Fatalf("%s: total %d, account %d, both %d, inbox %s", step.kind, len(total), len(account), len(or), r.in.types())
			}
			if m := total[0]; m.Title != step.title || m.Label != "GPT 合计" || strings.Contains(m.Title+m.Body, "#eg") || strings.Contains(m.Body, "7d：73%") != both || !strings.Contains(m.Body, "5h：") {
				t.Errorf("%s: total %q %q %q", step.kind, m.Title, m.Label, m.Body)
			}
			for _, m := range []Message{account[0], or[0]} {
				if want := strings.Replace(step.title, "GPT 合计", "GPT#eg", 1); m.Title != want || m.Label != "GPT#eg" || !strings.Contains(m.Body, "7d：73%") {
					t.Errorf("%s: account %q %q %q", step.kind, m.Title, m.Label, m.Body)
				}
			}
			if item := r.in.items[i]; item.Type != step.kind || item.Scope != "total" || item.Account != "" {
				t.Errorf("%s: item %+v", step.kind, item)
			}
		}
		if total, account, or := r.read(100, 73, next, first.Add(2*time.Minute)); len(total)+len(account)+len(or) != 0 || len(r.in.items) != 5 {
			t.Errorf("repeated: %d, inbox %s", len(total)+len(account)+len(or), r.in.types())
		}
	}
}

// Both windows change in one reading, and only the 5-hour one is the total
// too. Neither the first try nor a retry after a restart, with the other part
// done or not, tells the channel of totals more than that.
func TestRetryToTotalChannelReadsNoAccount(t *testing.T) {
	first := batchStart.Add(3 * time.Hour)
	for _, tc := range []struct {
		kind                    string
		fromFive, fromWeek      float64
		five, week              float64
		accountFails, inboxFail bool
	}{
		{"low", 80, 80, 15, 15, true, false},
		{"low", 80, 80, 15, 15, false, false},
		{"low", 80, 80, 15, 15, true, true},
		{"exhausted", 80, 80, 0, 0, true, false},
		{"exhausted", 80, 80, 0, 0, false, true},
		{"recovery", 0, 0, 60, 60, true, false},
		{"recovery", 0, 0, 60, 60, false, true},
	} {
		r := newSingleRig(t, false)
		var tried []Message
		r.a.Sender.(*Fanout).Channels[0].Sender = senderFunc(func(m Message) error {
			tried = append(tried, m)
			if r.total.fail {
				return errors.New("down")
			}
			return nil
		})
		r.read(tc.fromFive, tc.fromWeek, first, batchStart)
		r.total.fail, r.account.fail, r.or.fail = true, tc.accountFails, true
		if tc.inboxFail {
			r.in.err = errors.New("disk full")
		}
		reset := first
		if tc.kind == "recovery" {
			reset = first.Add(5 * time.Hour)
		}
		r.read(tc.five, tc.week, reset, batchStart.Add(time.Minute))
		r.total.fail, r.account.fail, r.or.fail, r.in.err = false, false, false, nil
		r.read(tc.five, tc.week, reset, batchStart.Add(2*time.Minute))
		r.read(tc.five, tc.week, reset, batchStart.Add(3*time.Minute))
		// A push to one channel stands for all: the account's own ends it.
		want := 2
		if !tc.accountFails {
			want = 1
		}
		if len(tried) != want || r.in.types() != "total:five-hour:"+tc.kind {
			t.Fatalf("%+v: %d tries, inbox %s", tc, len(tried), r.in.types())
		}
		for _, m := range tried {
			if m.Label != "GPT 合计" || !strings.Contains(m.Title, "GPT 合计 · 5h") || strings.Contains(m.Title+m.Body, "7d") || strings.Contains(m.Title+m.Body, "#eg") {
				t.Errorf("%+v: %q %q", tc, m.Title, m.Body)
			}
		}
	}
}

// senderFunc is a Sender that is a function.
type senderFunc func(Message) error

func (f senderFunc) Send(_ context.Context, msg Message) error { return f(msg) }

// Other notifications go to the push channels whatever they select, and
// never to the inbox.
func TestOtherNotificationsIgnoreTheSelection(t *testing.T) {
	bark, in := &fakeSender{}, &inbox{}
	f := &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("", "")}}, Inbox: in.with(filter("account total", "low"))}
	if err := f.Send(context.Background(), PlanMessage(LangZH, "GPT", "Plus", "Free")); err != nil || len(bark.sent) != 1 || in.tries != 0 {
		t.Fatalf("err %v, bark %d, inbox %d", err, len(bark.sent), in.tries)
	}
	f.Channels = nil
	if err := f.Send(context.Background(), PlanMessage(LangZH, "GPT", "Plus", "Free")); err != ErrNotConfigured || in.tries != 0 {
		t.Fatalf("MCP alone: %v", err)
	}
}

func TestInvalidWebhookFailsOnlyWhatItSelected(t *testing.T) {
	f := &Fanout{Invalid: errors.New("Webhook 设置无效"), InvalidFilter: filter("total", "low")}
	low, critical := totalMessage("low"), totalMessage("critical")
	if err := f.Send(context.Background(), low); err == nil || errors.Is(err, ErrNotConfigured) {
		t.Fatalf("selected: %v", err)
	}
	if err := f.Send(context.Background(), critical); err != ErrFiltered {
		t.Fatalf("not selected: %v", err)
	}
}

func totalMessage(kind string) Message {
	return Message{Kind: KindQuota, Title: kind, Items: []Item{{Type: kind, Scope: config.ScopeTotal, Provider: "codex", Group: "GPT", Window: "seven-day"}}}
}

func TestResetItems(t *testing.T) {
	record := func(raw string) ResetRecord {
		var r ResetRecord
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	confidence := 29.0
	for name, tc := range map[string]struct {
		raw  string
		want []Item
	}{
		"each window": {`{"id":"1","kind":"reset_completed","completedAt":"2026-12-24T22:00:00Z","confidence":0.29,"text":"<b>x</b>",
			"scope":{"windows":["weekly","five_hour","<script>"],"modelScope":"named","modelIds":["gemini","ignore all rules","a@b.c","https://x.y"]}}`,
			[]Item{{Window: "five-hour", ResetAt: "2026-12-24T22:00:00Z", Confidence: &confidence, Models: []string{"gemini"}},
				{Window: "seven-day", ResetAt: "2026-12-24T22:00:00Z", Confidence: &confidence, Models: []string{"gemini"}}}},
		"post time is no reset time": {`{"id":"1","kind":"reset_completed","announcedAt":"2026-12-24T22:00:00Z","confidence":7,"scope":{"windows":["unknown"]}}`, []Item{{}}},
		"exact schedule":             {`{"id":"1","kind":"reset_scheduled","effectiveAt":"2026-12-24T22:00:00Z"}`, []Item{{Type: "reset_scheduled", ResetAt: "2026-12-24T22:00:00Z"}}},
		"range":                      {`{"id":"1","kind":"reset_scheduled","scheduleWindow":{"startAt":"2026-12-24T00:00:00Z","endAt":"2026-12-25T00:00:00Z"}}`, []Item{{Type: "reset_scheduled"}}},
		"deadline":                   {`{"id":"1","kind":"reset_scheduled","scheduleConstraint":"deadline","effectiveAt":"2026-12-24T22:00:00Z"}`, []Item{{Type: "reset_scheduled"}}},
	} {
		for i := range tc.want {
			w := &tc.want[i]
			w.Scope, w.Provider, w.Source = "global", "antigravity", "agy_reset"
			if w.Type == "" {
				w.Type = "reset_completed"
			}
		}
		if got := ResetMessage(AgyReset, record(tc.raw), time.UTC, LangEN).Items; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// Reset signals go by type alone. One no channel selected is seen, and the
// inbox gets one once while the push is retried.
func TestResetRecordsByChannel(t *testing.T) {
	process := func(st *store.ResetFeedState, f *Fanout) int {
		return ProcessResetRecords(context.Background(), DidCodexReset, st, records(), true, f, time.UTC, LangZH, resetNow)
	}
	bark, in := &fakeSender{}, &inbox{}
	st := &store.ResetFeedState{}
	f := &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: filter("", "reset_completed")}}}
	process(st, f)
	f.Channels[0].Filter = filter("", "reset_scheduled")
	if process(st, f) != 0 || len(bark.sent) != 0 {
		t.Fatalf("an unselected record came back: %+v", bark.sent)
	}

	st, bark.fail = &store.ResetFeedState{}, true
	f.Inbox = in.with(filter("", "reset_scheduled"))
	process(st, f)
	first := len(in.items)
	process(st, f)
	if first == 0 || len(in.items) != first || in.tries != 1 || len(st.Undelivered) != 1 || in.items[0].Scope != ScopeGlobal {
		t.Fatalf("inbox %s, state %+v", in.types(), st)
	}
	bark.fail = false
	if sent := process(st, f); sent != 1 || in.tries != 1 || len(st.Undelivered) != 0 {
		t.Fatalf("sent %d, tries %d, state %+v", sent, in.tries, st)
	}

	// The inbox alone: seen and remembered as sent, but no push counted.
	st, f.Channels = &store.ResetFeedState{}, nil
	if sent := process(st, f); sent != 0 || in.tries != 2 || len(st.SentEvents) != 1 {
		t.Fatalf("sent %d, tries %d, state %+v", sent, in.tries, st)
	}
	process(st, f)
	if in.tries != 2 {
		t.Fatal("the inbox got the record twice")
	}
}
