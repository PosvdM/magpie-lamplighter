package notify

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

var forecastNow = time.Date(2027, 1, 2, 14, 0, 0, 0, time.UTC)

// five and week are windows that reset after d, or without a reset when d is
// zero.
func five(remaining float64, d time.Duration) quota.Window {
	return resetIn(fiveHourWindow(), remaining, d)
}

func week(remaining float64, d time.Duration) quota.Window {
	return resetIn(weekWindow(), remaining, d)
}

func resetIn(w quota.Window, remaining float64, d time.Duration) quota.Window {
	w.Remaining = remaining
	if d != 0 {
		w.Reset = forecastNow.Add(d)
	}
	return w
}

func elapsed(w quota.Window) quota.Window {
	w.Remaining, w.Reset, w.Elapsed = 100, time.Time{}, forecastNow.Add(-time.Hour)
	return w
}

func member(weight float64, w quota.Window, limits ...Limit) TotalMember {
	return TotalMember{Weight: weight, Window: w, Limits: limits}
}

func forecastAlerts(timezone string) *Alerts {
	cfg := config.Default()
	cfg.Timezone = timezone
	return &Alerts{Cfg: cfg, Lang: LangZH}
}

func asJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRecoveryEstimate(t *testing.T) {
	const h = time.Hour
	unknown := `{"steps":[],"incomplete":true}`
	for _, tc := range []struct {
		name    string
		members []TotalMember
		want    string
	}{
		{"one account", []TotalMember{member(1, five(0, 3*h), Limit{Window: week(42, 50*h)})},
			`{"steps":[{"at":"2027-01-02T17:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"equal weights, apart and over midnight", []TotalMember{member(1, five(0, 11*h)), member(1, five(0, 3*h))},
			`{"steps":[{"at":"2027-01-02T17:00:00Z","remaining_percent":50},{"at":"2027-01-03T01:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"1:3, the light one first", []TotalMember{member(1, five(0, h)), member(3, five(0, 2*h))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":25},{"at":"2027-01-02T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"1:3, the heavy one first", []TotalMember{member(1, five(0, 2*h)), member(3, five(0, h))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":75},{"at":"2027-01-02T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"the same second is one step", []TotalMember{member(1, five(0, h)), member(1, five(0, h+300*time.Millisecond)), member(2, five(0, 2*h))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":50},{"at":"2027-01-02T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"the week is used up as well", []TotalMember{member(1, five(0, h), Limit{Window: week(0, 30*h)}), member(1, five(0, 2*h), Limit{Window: week(5, 90*h)})},
			`{"steps":[{"at":"2027-01-02T16:00:00Z","remaining_percent":50},{"at":"2027-01-03T20:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"the week resets before the 5 hours", []TotalMember{member(1, week(0, h), Limit{Window: five(0, 4*h)})},
			`{"steps":[{"at":"2027-01-02T18:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"one time is not known", []TotalMember{member(1, five(0, h)), member(3, five(0, 0))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":25}],"incomplete":true}`},
		{"no reset", []TotalMember{member(1, five(0, 0))}, unknown},
		{"a reset that passed unread", []TotalMember{member(1, five(0, -time.Minute))}, unknown},
		{"another window used up without a reset", []TotalMember{member(1, five(0, h), Limit{Window: week(0, 0)})}, unknown},
		{"another window used up whose reset passed", []TotalMember{member(1, week(0, 50*h), Limit{Window: five(0, -time.Minute)})}, unknown},
		{"another window used up by an old reading", []TotalMember{member(1, five(0, h), Limit{Window: week(0, 50*h), Unread: true})}, unknown},
		{"another window that may be used up", []TotalMember{member(1, five(0, h), Limit{Window: week(60, 50*h), Unread: true})}, unknown},
		{"another window that only passed its reset", []TotalMember{member(1, week(0, 4*h), Limit{Window: elapsed(five(0, 0))})}, unknown},
		// Whatever the 5-hour window has now, it is free before the week is.
		{"and one that passed it long before", []TotalMember{member(1, week(0, 50*h), Limit{Window: elapsed(five(0, 0))})},
			`{"steps":[{"at":"2027-01-04T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"a window of unknown length", []TotalMember{member(1, week(0, 50*h), Limit{Window: quota.Window{ID: "x", Remaining: 100}, Unread: true})}, unknown},
		{"a full window without a reset", []TotalMember{member(1, week(0, 50*h), Limit{Window: five(100, 0)})},
			`{"steps":[{"at":"2027-01-04T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
		{"hardly any weight is missing", []TotalMember{member(1e6, five(0, h)), member(1, five(0, 0))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":99.99}],"incomplete":true}`},
		{"hardly any weight is back, and weights that overflow", []TotalMember{member(1, five(0, h)), member(1.5e308, five(0, 2*h)), member(1.5e308, five(0, 2*h))},
			`{"steps":[{"at":"2027-01-02T15:00:00Z","remaining_percent":0.01},{"at":"2027-01-02T16:00:00Z","remaining_percent":100}],"incomplete":false}`},
	} {
		if got := asJSON(t, forecastAlerts("UTC").recoveryEstimate(tc.members, forecastNow)); got != tc.want {
			t.Errorf("%s:\ngot  %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

// Times carry the offset of the configured zone; one that does not load
// falls back as every other time does (config.Location).
func TestRecoveryEstimateTimezone(t *testing.T) {
	members := []TotalMember{member(1, five(0, 11*time.Hour))}
	if got := forecastAlerts("Asia/Shanghai").recoveryEstimate(members, forecastNow).Steps[0].At; got != "2027-01-03T09:00:00+08:00" {
		t.Fatal(got)
	}
	a := forecastAlerts("No/Such")
	half := 5.5
	a.Cfg.TimezoneOffsetHours = &half
	if got := a.recoveryEstimate(members, forecastNow).Steps[0].At; got != "2027-01-03T06:30:00+05:30" {
		t.Fatal(got)
	}
	a.Cfg.TimezoneOffsetHours = nil
	got := a.recoveryEstimate(members, forecastNow).Steps[0].At
	if at, err := time.Parse(time.RFC3339, got); err != nil || !at.Equal(forecastNow.Add(11*time.Hour)) {
		t.Fatal(got, err)
	}
}

func TestWaitText(t *testing.T) {
	for d, want := range map[time.Duration][2]string{
		time.Second:                        {"1 分钟后", "in 1m"},
		59*time.Minute + time.Second:       {"1 小时后", "in 1h"},
		3*time.Hour + 20*time.Minute:       {"3 小时 20 分钟后", "in 3h 20m"},
		23*time.Hour + 59*time.Minute:      {"23 小时 59 分钟后", "in 23h 59m"},
		24*time.Hour - time.Second:         {"1 天后", "in 1d"},
		51*time.Hour + 10*time.Minute:      {"2 天 4 小时后", "in 2d 4h"},
		6*24*time.Hour + 23*time.Hour + 30: {"7 天后", "in 7d"},
		math.MaxInt64 - time.Hour:          {"106751 天 23 小时后", "in 106751d 23h"},
		math.MaxInt64:                      {"106752 天后", "in 106752d"},
		-time.Hour:                         {"1 分钟后", "in 1m"},
	} {
		if zh, en := waitText(d, LangZH), waitText(d, LangEN); zh != want[0] || en != want[1] {
			t.Errorf("%v: %q, %q", d, zh, en)
		}
	}
}

// A reset too far away for a Duration, which Sub then cuts to the longest.
func TestForecastOfDistantReset(t *testing.T) {
	a := forecastAlerts("UTC")
	lines := a.stepLines(&store.RecoveryEstimate{Steps: []store.RecoveryStep{{At: "2827-01-02T14:00:00Z", RemainingPercent: 100}}}, forecastNow)
	if len(lines) != 1 || !strings.Contains(lines[0], "（106752 天后）") {
		t.Fatalf("lines %q", lines)
	}
}

// exhaust feeds g with its used-up windows, after a reading with quota in
// all of them.
func exhaust(a *Alerts, st *store.State, g Group) {
	before := g
	before.Windows = nil
	for _, w := range g.Windows {
		w.Remaining = 90
		before.Windows = append(before.Windows, w)
	}
	a.ProcessGroup(context.Background(), st, before, forecastNow.Add(-time.Minute))
	a.ProcessGroup(context.Background(), st, g, forecastNow)
}

func forecastGroup(w5, w7 quota.Window) Group {
	return Group{Key: "codex:1:codex:main", Label: "GPT#eg", Provider: "codex", SourceLabel: "GPT", Account: "***eg",
		Windows: []quota.Window{w5, w7},
		Limits:  map[string][]Limit{w5.ID: {{Window: w7}}, w7.ID: {{Window: w5}}}}
}

func TestExhaustedGroupMessage(t *testing.T) {
	sender := &fakeSender{}
	a := forecastAlerts("Asia/Shanghai")
	a.Sender = sender
	exhaust(a, store.NewState(), forecastGroup(five(0, 3*time.Hour), week(42, 50*time.Hour)))
	msg := sender.sent[0]
	if want := "5h：0% | 03h | 01/03 周日 01:00\n7d：42% | 02d | 01/05 周二 00:00\n5h 预计恢复：01/03 周日 01:00（3 小时后）到 100%"; msg.Body != want {
		t.Fatalf("body %q", msg.Body)
	}
	want := `{"type":"exhausted","scope":"account","provider":"codex","group":"GPT","account":"***eg","window":"five-hour","remaining_percent":0,"reset_at":"2027-01-02T17:00:00Z",` +
		`"recovery_estimate":{"steps":[{"at":"2027-01-03T01:00:00+08:00","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":42}]}}`
	if got := asJSON(t, msg.Items[0]); got != want {
		t.Fatalf("item %s", got)
	}

	// The reset of the 5 hours alone brings nothing back: reset_at stays
	// what it was, and the estimate waits for the week.
	sender.sent, a.Lang = nil, LangEN
	exhaust(a, store.NewState(), forecastGroup(five(0, 3*time.Hour), week(0, 50*time.Hour)))
	msg = sender.sent[0]
	if !strings.HasSuffix(msg.Body, "\n5h expected recovery: 01/05 Tue 00:00 (in 2d 2h) to 100%\n7d expected recovery: 01/05 Tue 00:00 (in 2d 2h) to 100%") {
		t.Fatalf("body %q", msg.Body)
	}
	if i := msg.Items[0]; i.ResetAt != "2027-01-02T17:00:00Z" || i.Recovery.Steps[0].At != "2027-01-05T00:00:00+08:00" {
		t.Fatalf("item %s", asJSON(t, i))
	}

	// Unknown, without a word about when.
	sender.sent, a.Lang = nil, LangZH
	g := forecastGroup(five(0, 3*time.Hour), week(42, 50*time.Hour))
	g.Limits["five-hour"][0].Unread = true
	exhaust(a, store.NewState(), g)
	if i := sender.sent[0].Items[0]; !strings.HasSuffix(sender.sent[0].Body, "\n5h 预计恢复时间未知") || asJSON(t, i.Recovery) != `{"steps":[],"incomplete":true}` {
		t.Fatalf("message %+v %s", sender.sent[0], asJSON(t, i))
	}
}

// Only a used-up window has an estimate, and a channel that did not select
// the other window of the reading reads nothing of it.
func TestForecastByChannel(t *testing.T) {
	bark, low, in := &fakeSender{}, &fakeSender{}, &inbox{}
	a := forecastAlerts("UTC")
	a.Sender = &Fanout{Channels: []Channel{
		{Name: "Bark", Sender: bark, Filter: filter("account", "exhausted")},
		{Name: "Webhook", Sender: low, Filter: filter("account", "critical")},
	}, Inbox: in.with(filter("account", "exhausted critical"))}
	exhaust(a, store.NewState(), forecastGroup(five(0, 3*time.Hour), week(8, 50*time.Hour)))
	if got := bark.sent[0].Title + bark.sent[0].Body; !strings.Contains(got, "5h 预计恢复：") || strings.Contains(got, "7d") {
		t.Fatalf("Bark %q", got)
	}
	if got := low.sent[0].Body; strings.Contains(got, "预计恢复") || strings.Contains(got, "5h") {
		t.Fatalf("webhook %q", got)
	}
	if len(in.items) != 2 || in.items[0].Recovery == nil || in.items[1].Recovery != nil {
		t.Fatalf("inbox %+v", in.items)
	}
}

// A window only one account has goes to a channel of totals under the name of
// the total, with the other windows only that account has. The channels of
// accounts read the same as ever, whoever is served first.
func TestExhaustedWindowOfOneAccount(t *testing.T) {
	const fiveLine, weekLine, forecast = "5h：0% | 03h | 01/02 周六 17:00", "\n7d：60% | 02d | 01/04 周一 16:00", "\n5h 预计恢复：01/02 周六 17:00（3 小时后）到 100%"
	const others = `[{"window":"7d","remaining_percent":60}]`
	for _, tc := range []struct {
		name, totalBody, totalOthers string
		single                       map[string]bool
	}{
		{"the week is shared", fiveLine + forecast, "null", map[string]bool{quota.WindowFiveHour: true}},
		{"both windows are its own", fiveLine + weekLine + forecast, others, map[string]bool{quota.WindowFiveHour: true, quota.WindowSevenDay: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bark, hook, all := &fakeSender{}, &fakeSender{}, &fakeSender{fail: true}
			a := forecastAlerts("UTC")
			fanout := &Fanout{Channels: []Channel{
				{Name: "Webhook", Sender: hook, Filter: filter("total", "exhausted")},
				{Name: "Bark", Sender: bark, Filter: filter("account", "exhausted")},
				{Name: "All", Sender: all, Filter: filter("account total", "exhausted")},
			}}
			a.Sender = fanout
			g := forecastGroup(five(0, 3*time.Hour), week(60, 50*time.Hour))
			g.Single = tc.single
			for scopes, want := range map[string][3]string{
				"total": {"total", "", tc.totalOthers}, "account": {"account", "***eg", others}, "total account": {"account", "***eg", others},
			} {
				in := &inbox{}
				fanout.Inbox = in.with(filter(scopes, "exhausted"))
				bark.sent, hook.sent = nil, nil
				st := store.NewState()
				exhaust(a, st, g)
				a.ProcessGroup(context.Background(), st, g, forecastNow.Add(time.Minute))
				if len(in.items) != 1 || len(bark.sent) != 1 || len(hook.sent) != 1 {
					t.Fatalf("%s: inbox %d, Bark %d, webhook %d", scopes, len(in.items), len(bark.sent), len(hook.sent))
				}
				if i := in.items[0]; i.Scope != want[0] || i.Account != want[1] || asJSON(t, i.Recovery.OtherWindows) != want[2] || len(i.Recovery.Steps) != 1 {
					t.Errorf("%s: item %s", scopes, asJSON(t, i))
				}
				if m := bark.sent[0]; m.Title != "🔴 GPT#eg · 5h 0% | 03h" || m.Label != "GPT#eg" || m.Body != fiveLine+weekLine+forecast {
					t.Errorf("account %q %q %q", m.Title, m.Label, m.Body)
				}
				if m := hook.sent[0]; m.Title != "🔴 GPT 合计 · 5h 0% | 03h" || m.Label != "GPT 合计" || m.Body != tc.totalBody {
					t.Errorf("total %q %q %q", m.Title, m.Label, m.Body)
				}
			}
		})
	}
}

func exhaustedTotal(members ...TotalMember) Total {
	t := Total{Key: "codex|GPT|five-hour", Provider: "codex", Group: "GPT", WindowID: quota.WindowFiveHour}
	for i, m := range members {
		m.Key = "codex:" + string(rune('a'+i)) + ":codex:main"
		t.Members = append(t.Members, m)
	}
	return t
}

func TestExhaustedTotalMessage(t *testing.T) {
	a := forecastAlerts("Asia/Shanghai")
	total := exhaustedTotal(member(1, five(0, time.Hour), Limit{Window: week(0, 50*time.Hour)}), member(3, five(0, 3*time.Hour)))
	total.Others = []Total{
		{Members: []TotalMember{member(1, week(0, 50*time.Hour)), member(3, week(56, 60*time.Hour))}},
		{Members: []TotalMember{member(1, elapsed(week(0, 0))), member(3, week(56, 60*time.Hour))}},
	}
	msg := a.totalChangeMessage(total, SeverityExhausted, 0, forecastNow)
	want := "合计剩余：0%（2 个账号加权平均）\n预计恢复（期间没有新用量时）：\n01/03 周日 01:00（3 小时后）到 75%\n01/05 周二 00:00（2 天 2 小时后）到 100%\n其他窗口合计剩余：7d 42%"
	if msg.Body != want {
		t.Fatalf("body %q", msg.Body)
	}
	if got := asJSON(t, msg.Items[0]); got != `{"type":"exhausted","scope":"total","provider":"codex","group":"GPT","window":"five-hour","remaining_percent":0,"recovery_estimate":`+
		`{"steps":[{"at":"2027-01-03T01:00:00+08:00","remaining_percent":75},{"at":"2027-01-05T00:00:00+08:00","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":42}]}}` {
		t.Fatalf("item %s", got)
	}

	a.Lang = LangEN
	total = exhaustedTotal(member(1, five(0, time.Hour)), member(1, five(0, 0)))
	if got := a.totalChangeMessage(total, SeverityExhausted, 0, forecastNow).Body; got != "Total remaining: 0% (weighted average of 2 accounts)\nExpected recovery, without new use:\n01/02 Sat 23:00 (in 1h) to 50%\nThe recovery of some accounts is not known and not counted" {
		t.Fatalf("body %q", got)
	}
	// Without a step the next reset is still told, as what it is.
	total = exhaustedTotal(member(1, five(0, time.Hour), Limit{Window: week(0, 0)}), member(1, five(0, 0)))
	if got := a.totalChangeMessage(total, SeverityExhausted, 0, forecastNow).Body; !strings.HasSuffix(got, "\nNext account reset: 01h | 01/02 Sat 23:00\nExpected recovery: unknown") {
		t.Fatalf("body %q", got)
	}
	// Below the thresholds nothing is estimated.
	if msg := a.totalChangeMessage(total, SeverityCritical, 5, forecastNow); msg.Items[0].Recovery != nil || strings.Contains(msg.Body, "xpected") {
		t.Fatalf("message %+v", msg)
	}
}

// A push shows the earliest steps and how many follow; the item has all.
// Steps of one minute read the same and make one line.
func TestForecastOfManyAccounts(t *testing.T) {
	var members []TotalMember
	for i := range 10 {
		members = append(members, member(1, five(0, time.Duration(10-i)*10*time.Minute)))
	}
	members = append(members, member(1, five(0, 10*time.Minute+20*time.Second)))
	msg := forecastAlerts("UTC").totalChangeMessage(exhaustedTotal(members...), SeverityExhausted, 0, forecastNow)
	lines := strings.Split(msg.Body, "\n")
	if len(lines) != 2+forecastSteps+1 || lines[2] != "01/02 周六 14:10（11 分钟后）到 18%" || lines[len(lines)-1] != "之后还有 6 个恢复阶段" {
		t.Fatalf("body %q", msg.Body)
	}
	if n := len(msg.Items[0].Recovery.Steps); n != 11 {
		t.Fatalf("%d steps", n)
	}
}

// A retry estimates anew, from the time of the retry, and leaves the half
// that is done alone.
func TestForecastIsRetried(t *testing.T) {
	bark, in := &fakeSender{fail: true}, &inbox{}
	a := forecastAlerts("UTC")
	all := filter("account", "exhausted")
	a.Sender = &Fanout{Channels: []Channel{{Name: "Bark", Sender: bark, Filter: all}}, Inbox: in.with(all)}
	st := store.NewState()
	g := forecastGroup(five(0, 3*time.Hour), week(42, 50*time.Hour))
	exhaust(a, st, g)
	bark.fail, st = false, reload(t, st)
	a.ProcessGroup(context.Background(), st, g, forecastNow.Add(time.Hour))
	a.ProcessGroup(context.Background(), st, g, forecastNow.Add(2*time.Hour))
	if len(in.items) != 1 || len(bark.sent) != 1 || !strings.Contains(bark.sent[0].Body, "（2 小时后）到 100%") {
		t.Fatalf("inbox %d, Bark %+v", len(in.items), bark.sent)
	}

	// The same the other way round.
	in.items, in.err, bark.sent, st = nil, errors.New("disk full"), nil, store.NewState()
	exhaust(a, st, g)
	in.err, st = nil, reload(t, st)
	a.ProcessGroup(context.Background(), st, g, forecastNow.Add(time.Hour))
	if len(in.items) != 1 || len(bark.sent) != 1 || in.items[0].Recovery.Steps[0].At != "2027-01-02T17:00:00Z" {
		t.Fatalf("inbox %+v, Bark %d", in.items, len(bark.sent))
	}
}

func TestItemPercent(t *testing.T) {
	for _, tc := range []struct {
		remaining float64
		exhausted bool
		want      float64
	}{{0.001, false, 0.01}, {0.001, true, 0}, {0, false, 0}, {100.0 / 3, false, 33.33}} {
		if got := itemPercent(tc.remaining, tc.exhausted); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("itemPercent(%v, %v) = %v", tc.remaining, tc.exhausted, got)
		}
	}
}
