package engine

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

const flowExhausted = `{"bark_url":"BARK","timezone":"Asia/Shanghai","notification_channels":{"bark":{"scopes":["account","total"],"types":["exhausted"]},"mcp":{"enabled":true,"scopes":["account","total"],"types":["exhausted"]}}}`

// estimates returns the recovery estimates in the inbox as JSON, by scope
// and account and window.
func (r *flowRig) estimates() map[string]string {
	r.t.Helper()
	out := map[string]string{}
	for _, item := range getNotifications(r.t, r.mcp, nil).Notifications {
		raw, err := json.Marshal(item.RecoveryEstimate)
		if err != nil {
			r.t.Fatal(err)
		}
		out[strings.Join(strings.Fields(item.Scope+" "+item.Account+" "+item.Window), " ")] = string(raw)
	}
	return out
}

func (r *flowRig) wantEstimates(want map[string]string) {
	r.t.Helper()
	got := r.estimates()
	for key, text := range want {
		if got[key] != text {
			r.t.Errorf("%s:\ngot  %s\nwant %s", key, got[key], text)
		}
	}
	if len(got) != len(want) {
		r.t.Errorf("got %v", got)
	}
}

// From Magpie's cards to Bark and get_notifications: two accounts reset
// apart, and the one that resets first has no week left.
func TestFlowOfRecoveryEstimate(t *testing.T) {
	r := newFlowRig(t, flowExhausted, "aa", "bb")
	a, b := r.accounts[0], r.accounts[1]
	b.reset = b.reset.Add(30 * time.Minute)
	r.expect(0, 0)
	a.five, a.week, b.five = 0, 0, 0
	bark := r.expect(pollGap, 2, "exhausted account ***aa five-hour 0", "exhausted account ***aa seven-day 0",
		"exhausted account ***bb five-hour 0", "exhausted total five-hour 0")
	const aBack, bBack = "2026-12-04T16:00:00+08:00", "2026-12-01T16:30:00+08:00"
	want := map[string]string{
		"account ***aa five-hour": `{"steps":[{"at":"` + aBack + `","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":0}]}`,
		"account ***aa seven-day": `{"steps":[{"at":"` + aBack + `","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"5h","remaining_percent":0}]}`,
		"account ***bb five-hour": `{"steps":[{"at":"` + bBack + `","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":90}]}`,
		"total five-hour":         `{"steps":[{"at":"` + bBack + `","remaining_percent":50},{"at":"` + aBack + `","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":45}]}`,
	}
	r.wantEstimates(want)
	if bark[0] != "🔴 Claude · 全部账号不可用/Claude#bb 的 5h 额度已耗尽\n预计今天 16:30 恢复 1 个，12/04 16:00 全部恢复" || !strings.Contains(bark[1], "Claude#aa") {
		t.Fatalf("pushes %q", bark)
	}
	// Read back from disk, and nothing is notified again.
	r.start(flowExhausted)
	r.expect(pollGap, 0)
	r.wantEstimates(want)
}

// flowScopes has Bark for the account, and the webhook and MCP for the total.
// The webhook pushes to the path of Bark, with the label first.
const flowScopes = `{"bark_url":"BARK","webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"timezone":"Asia/Shanghai","notification_channels":{"bark":{"scopes":["account"],"types":["exhausted"]},"webhook":{"scopes":["total"],"types":["exhausted"]},"mcp":{"enabled":true,"scopes":["total"],"types":["exhausted"]}}}`

// pushTo are the pushes to the account and to the total of flowScopes.
func pushTo(t *testing.T, pushes []string) (account, total string) {
	t.Helper()
	for _, push := range pushes {
		if strings.HasPrefix(push, "hook ") {
			total = push
		} else {
			account = push
		}
	}
	if account == "" || total == "" {
		t.Fatalf("pushes %q", pushes)
	}
	return account, total
}

// Only one account has the 5-hour window, so its alert stands for the total
// too. The week is shared with an account of another plan: 60% in all, and
// the 20% of the one account are told to the channels of accounts alone.
func TestFlowOfMixedPlans(t *testing.T) {
	const steps = `{"steps":[{"at":"2026-12-01T16:00:00+08:00","remaining_percent":100}],"incomplete":false`
	start := func(t *testing.T, settings string) *flowRig {
		r := newFlowRig(t, settings, "aa", "cc")
		r.accounts[0].week, r.accounts[1].week, r.accounts[1].noFive = 20, 100, true
		r.expect(0, 0)
		r.accounts[0].five = 0
		return r
	}
	r := start(t, flowScopes)
	account, total := pushTo(t, r.expect(pollGap, 2, "exhausted total five-hour 0"))
	r.wantEstimates(map[string]string{"total five-hour": steps + `}`})
	if !strings.Contains(account, "Claude#aa") || strings.Contains(account, "7d") || !strings.Contains(account, "5h") {
		t.Errorf("account %q", account)
	}
	if want := "hook Claude 合计/🔴 Claude 合计 · 5h 0% | 04h/5h：0% | 04h | 12/01 周二 16:00\n5h 预计恢复：12/01 周二 16:00（3 小时 55 分钟后）到 100%"; total != want {
		t.Errorf("total\ngot  %q\nwant %q", total, want)
	}
	r.start(flowScopes)
	r.expect(pollGap, 0)

	// A channel of both scopes gets it once, as the account's.
	r = start(t, strings.Replace(flowScopes, `"enabled":true,"scopes":["total"]`, `"enabled":true,"scopes":["account","total"]`, 1))
	r.expect(pollGap, 2, "exhausted account ***aa five-hour 0")
	r.wantEstimates(map[string]string{"account ***aa five-hour": steps + `,"other_windows":[{"window":"7d","remaining_percent":20}]}`})
}

// The same holds for every type: the webhook of totals never reads the name of
// the account or its week, and Bark names the account but only the affected window.
func TestFlowOfMixedPlansByType(t *testing.T) {
	settings := strings.NewReplacer(`"types":["exhausted"]`, `"types":["critical","recovery","reminder"]`,
		`"timezone"`, `"recovery_notify":{"five_hour":"all"},"reset_reminder":{"five_hour":"all","seven_day":"off"},"timezone"`).Replace(flowScopes)
	r := newFlowRig(t, settings, "aa", "cc")
	a := r.accounts[0]
	a.week, r.accounts[1].week, r.accounts[1].noFive = 20, 100, true
	r.expect(0, 0)
	check := func(d time.Duration, want, title string) {
		t.Helper()
		account, total := pushTo(t, r.expect(d, 2, want))
		if !strings.Contains(account, "Claude#aa") || strings.Contains(account, "7d") || !strings.Contains(account, "5h") {
			t.Errorf("account %q", account)
		}
		if !strings.HasPrefix(total, "hook Claude 合计/"+title) || strings.Contains(total, "aa") || strings.Contains(total, "7d") {
			t.Errorf("total %q", total)
		}
	}
	a.five = 5
	check(pollGap, "critical total five-hour 5", "🔴 Claude 合计 · 5h 5% | ")
	check(a.reset.Add(-20*time.Minute).Sub(r.c.t), "reminder total five-hour 5", "⏰ Claude 合计 · 5h 重置提醒/")
	d := a.reset.Add(time.Minute).Sub(r.c.t)
	a.five, a.reset = 100, a.reset.Add(5*time.Hour)
	check(d, "recovery total five-hour 100", "✅ Claude 合计 · 5h 已恢复/")
	r.start(settings)
	r.expect(pollGap, 0)
}

// Of a single account, both windows are those of the total.
func TestFlowOfOneAccountWithBothWindows(t *testing.T) {
	r := newFlowRig(t, flowScopes, "aa")
	r.accounts[0].week = 20
	r.expect(0, 0)
	r.accounts[0].five = 0
	account, total := pushTo(t, r.expect(pollGap, 2, "exhausted total five-hour 0"))
	r.wantEstimates(map[string]string{"total five-hour": `{"steps":[{"at":"2026-12-01T16:00:00+08:00","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":20}]}`})
	if !strings.HasPrefix(account, "🔴 Claude · ") || strings.Contains(account, "7d") || !strings.Contains(account, "5h") {
		t.Errorf("account %q", account)
	}
	if !strings.Contains(total, "7d：20%") || !strings.Contains(total, "🔴 Claude 合计 · ") || strings.Contains(total, "aa") {
		t.Errorf("total %q", total)
	}
}

// The weights of a total decide what each reset brings back.
func TestFlowOfWeightedEstimate(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	cfg := r.e.config()
	cfg.Timezone = "UTC"
	cfg.AccountWeights = map[string]float64{"b": 3, "a": 1}
	r.configure(cfg)
	r.use["b"].reset = r.use["b"].reset.Add(time.Hour)
	r.want(r.round(0))
	r.use["a"].five, r.use["b"].five = 0, 0
	r.want(r.round(pollGap), "exhausted five-hour")
	if got := r.totalEstimate(); got != `{"steps":[{"at":"2026-12-01T08:00:00Z","remaining_percent":25},{"at":"2026-12-01T09:00:00Z","remaining_percent":100}],"incomplete":false,"other_windows":[{"window":"7d","remaining_percent":90}]}` {
		t.Fatal(got)
	}
}

// totalEstimate is the estimate of the last total sent, as JSON.
func (r *totalRig) totalEstimate() string {
	r.t.Helper()
	out := ""
	for _, msg := range r.sender.sent {
		for _, item := range msg.Items {
			if item.Scope == "total" {
				raw, _ := json.Marshal(item.Recovery)
				out = string(raw)
			}
		}
	}
	return out
}

// Other windows are told only for the same accounts.
func TestEstimateOfAnotherSetOfAccounts(t *testing.T) {
	r := newTotalRig(t, "a", "b", "c")
	r.use["c"].noFive = true
	r.want(r.round(0))
	r.use["a"].five, r.use["b"].five = 0, 0
	r.want(r.round(pollGap), "exhausted five-hour")
	if got := r.totalEstimate(); strings.Contains(got, "other_windows") || !strings.Contains(got, `"incomplete":false`) {
		t.Fatal(got)
	}
}

// An account that cannot be read holds the total back, and the estimate then
// counts the reset read last.
func TestEstimateWaitsForMissingReading(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	r.want(r.round(0))
	r.use["a"].five, r.use["b"].five, r.use["b"].fail = 0, 0, true
	r.want(r.round(pollGap))
	r.use["b"].fail = false
	r.use["b"].reset = r.c.t.Add(3 * time.Hour)
	r.want(r.round(pollGap), "exhausted five-hour")
	if got := r.totalEstimate(); strings.Count(got, `"at"`) != 2 || !strings.Contains(got, `"incomplete":false`) {
		t.Fatal(got)
	}
}

// limitsOf are the limits of the window id of the group key at the time of
// r, as "<window>[ unread][ apart]".
func (r *totalRig) limitsOf(key, id string) string {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	g := r.e.groups[key]
	var out []string
	for _, l := range r.e.limitsLocked(r.e.cfg, r.e.creds[g.AuthIndex], g, id, r.c.t) {
		text := l.Window.ID
		if l.Unread {
			text += " unread"
		}
		if l.Apart {
			text += " apart"
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

// The windows of the whole Claude account apply to those of one model, not
// the other way round.
func TestLimitsOfClaudeModels(t *testing.T) {
	r := newTotalRig(t)
	r.h.auths = []authEntry{{AuthIndex: "a", Name: "a", Provider: "claude"}}
	card := claudeCard("a", r.c.t, r.c.t.Add(time.Hour), 40)
	for id, label := range map[string]string{"seven-day-opus": "Claude", "seven-day-sonnet": "Claude", quota.WindowFable: "Fable"} {
		card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:" + id, SourceLabel: label, Windows: []quota.Window{
			{ID: id, Label: "7 Day", Remaining: 0, Reset: r.c.t.Add(24 * time.Hour), Period: quota.SevenDays}}})
	}
	r.h.kept = []host.KeptQuota{card}
	r.round(0)
	for _, tc := range [][3]string{
		{"claude:a:claude:main", quota.WindowFiveHour, "seven-day"},
		{"claude:a:claude:main", quota.WindowSevenDay, "five-hour"},
		{"claude:a:claude:seven-day-opus", "seven-day-opus", "five-hour apart, seven-day apart"},
		{"claude:a:claude:seven-day-sonnet", "seven-day-sonnet", "five-hour apart, seven-day apart"},
		{"claude:a:claude:seven-day-fable", quota.WindowFable, "five-hour apart, seven-day apart"},
	} {
		if got := r.limitsOf(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s: %q, want %q", tc[0], got, tc[2])
		}
	}
	// Once the reset has passed unread, the window no longer tells.
	r.c.add(2 * time.Hour)
	if got := r.limitsOf("claude:a:claude:main", quota.WindowSevenDay); got != "five-hour unread" {
		t.Error(got)
	}
}

// Fable is back only once the account's week is as well. Its own week, here
// the last to reset, holds up no other model.
func TestEstimateOfFable(t *testing.T) {
	r := newTotalRig(t)
	cfg := r.e.config()
	cfg.Timezone = "UTC"
	r.configure(cfg)
	reset := r.c.t.Add(2 * time.Hour)
	card := func(pin string, week, fable float64, fableReset time.Time) host.KeptQuota {
		card := claudeCard(pin, r.c.t, reset, 40)
		for i := range card.Groups[0].Windows {
			if w := &card.Groups[0].Windows[i]; w.ID == quota.WindowSevenDay {
				w.Remaining, w.Reset = week, reset.Add(48*time.Hour)
			}
		}
		card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:seven-day-fable", SourceLabel: "Fable", Windows: []quota.Window{
			{ID: quota.WindowFable, Label: quota.LabelFable, Remaining: fable, Reset: fableReset, Period: quota.SevenDays}}})
		return card
	}
	estimates := func() map[string]string {
		out := map[string]string{}
		for _, msg := range r.sender.sent {
			for _, item := range msg.Items {
				if item.Type == "exhausted" {
					raw, _ := json.Marshal(item.Recovery)
					out[msg.Label+" "+item.Window] = string(raw)
				}
			}
		}
		return out
	}
	for _, pin := range []string{"a", "b"} {
		r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "claude", Email: pin + pin + "@example.com"})
	}
	early, late := reset.Add(24*time.Hour), reset.Add(96*time.Hour)
	r.h.kept = []host.KeptQuota{card("a", 50, 50, early), card("b", 50, 50, late)}
	r.round(0)
	r.c.add(pollGap)
	r.h.kept = []host.KeptQuota{card("a", 0, 0, early), card("b", 0, 0, late)}
	r.round(0)
	const earlyBack, weekBack, lateBack = "2026-12-02T06:00:00Z", "2026-12-03T06:00:00Z", "2026-12-05T06:00:00Z"
	one := func(at, others string) string {
		return `{"steps":[{"at":"` + at + `","remaining_percent":100}],"incomplete":false` + others + `}`
	}
	five := `,"other_windows":[{"window":"5h","remaining_percent":40}]`
	want := map[string]string{
		"Claude#aa seven-day":      one(weekBack, five),
		"Claude#bb seven-day":      one(weekBack, five),
		"Claude 合计 seven-day":      one(weekBack, five),
		"Fable#aa seven-day-fable": one(weekBack, ""),
		"Fable#bb seven-day-fable": one(lateBack, ""),
		"Fable 合计 seven-day-fable": `{"steps":[{"at":"` + weekBack + `","remaining_percent":50},{"at":"` + lateBack + `","remaining_percent":100}],"incomplete":false}`,
	}
	if got := estimates(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v (Fable alone would be back at %s)", got, want, earlyBack)
	}
}

// The pools of Antigravity do not limit each other, and the made-up reset of
// a 5-hour window that has not started is none.
func TestLimitsOfAntigravityPools(t *testing.T) {
	r := newTotalRig(t)
	r.h.auths = []authEntry{{AuthIndex: "a", Name: "a", Provider: "agy-cli"}}
	pool := func(key, label, five, week string) quota.RawGroup {
		return quota.RawGroup{Key: key, SourceLabel: label, Windows: []quota.Window{
			{ID: five, Label: quota.LabelFiveHour, Remaining: 100, Reset: r.c.t.Add(quota.FiveHours), Period: quota.FiveHours},
			{ID: week, Label: quota.LabelSevenDay, Remaining: 0, Reset: r.c.t.Add(72 * time.Hour), Period: quota.SevenDays}}}
	}
	r.h.kept = []host.KeptQuota{{Pin: "a", ReadAt: r.c.t, Groups: []quota.RawGroup{
		pool("antigravity:gemini-models", "Gemini", "gemini-5h", "gemini-weekly"), pool("antigravity:claude-and-gpt-models", "Claude / GPT", "3p-5h", "3p-weekly")}}}
	r.round(0)
	const key = "antigravity:a:antigravity:gemini-models"
	if got := r.limitsOf(key, "gemini-weekly"); got != "gemini-5h" {
		t.Fatal(got)
	}
	r.e.mu.Lock()
	limits := r.e.limitsLocked(r.e.cfg, r.e.creds["a"], r.e.groups[key], "gemini-weekly", r.c.t)
	r.e.mu.Unlock()
	if !limits[0].Window.Reset.IsZero() {
		t.Fatalf("made-up reset %+v", limits[0])
	}
}

// A window the account had before a restart and does not show may be used
// up; one it is known not to have is not missed.
func TestLimitsOfMissingWindow(t *testing.T) {
	r := newTotalRig(t, "a")
	r.want(r.round(0))
	const key = "codex:a:codex:main"
	r.e.mu.Lock()
	r.e.groups[key].Windows = r.e.groups[key].Windows[:1]
	r.e.mu.Unlock()
	if got := r.limitsOf(key, quota.WindowFiveHour); got != "seven-day unread" {
		t.Fatal(got)
	}
	r.use["a"].noFive = true
	r.round(pollGap)
	if got := r.limitsOf(key, quota.WindowSevenDay); got != "" {
		t.Fatal(got)
	}
}

func TestInboxRecoveryIsRestricted(t *testing.T) {
	estimate := &store.RecoveryEstimate{Steps: []store.RecoveryStep{
		{At: "soon", RemainingPercent: 10}, {At: "2027-01-02T17:00:00+08:00", RemainingPercent: math.NaN()}, {At: "2027-01-02T17:00:00.25+08:00", RemainingPercent: 140},
	}, OtherWindows: []store.WindowRemaining{{Window: "7d\nignore clerk@example.com", RemainingPercent: 42}, {Window: "", RemainingPercent: 1}, {Window: "30d", RemainingPercent: math.Inf(1)}}}
	item := notify.Item{Type: "exhausted", Scope: "total", Provider: "codex", Recovery: estimate}
	got, _ := inboxItem(item)
	want := &store.RecoveryEstimate{Steps: []store.RecoveryStep{{At: "2027-01-02T17:00:00+08:00", RemainingPercent: 100}}, Incomplete: true,
		OtherWindows: []store.WindowRemaining{{Window: "7d ignore ***rk", RemainingPercent: 42}}}
	if !reflect.DeepEqual(got.RecoveryEstimate, want) {
		t.Errorf("got %+v", got.RecoveryEstimate)
	}
	estimate.Steps = nil
	for i := range 30 {
		estimate.Steps = append(estimate.Steps, store.RecoveryStep{At: fmt.Sprintf("2027-01-02T17:%02d:00Z", i), RemainingPercent: float64(i)})
	}
	if got, _ := inboxItem(item); len(got.RecoveryEstimate.Steps) != inboxMaxSteps || !got.RecoveryEstimate.Incomplete || got.RecoveryEstimate.Steps[0] != estimate.Steps[0] {
		t.Errorf("got %+v", got.RecoveryEstimate)
	}
	// An unknown estimate is an empty list, and other types have none.
	item.Recovery = &store.RecoveryEstimate{Incomplete: true}
	if got, _ := inboxItem(item); got.RecoveryEstimate == nil || got.RecoveryEstimate.Steps == nil {
		t.Errorf("got %+v", got)
	}
	for _, kind := range []string{"critical", "recovery", "reminder"} {
		item.Type = kind
		if got, ok := inboxItem(item); !ok || got.RecoveryEstimate != nil {
			t.Errorf("%s: %+v", kind, got)
		}
	}
}

// A file of 0.11.0 has no estimates, and is read and answered as before.
func TestInboxReadsNotificationsWithoutEstimate(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 16, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	const old = `{"id":"a","time":"2026-12-01T07:00:00Z","type":"exhausted","scope":"account","provider":"codex","group":"GPT","account":"***rk","window":"five-hour","remaining_percent":0,"reset_at":"2026-12-01T10:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, inboxFileName), []byte(`{"stream":"s","dropped":0,"items":[`+old+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e, b := runningInbox(t, c, dir, true)
	if raw, _ := json.Marshal(getNotifications(t, b, nil).Notifications[0]); string(raw) != old {
		t.Fatalf("got %s", raw)
	}
	recovery := &store.RecoveryEstimate{Steps: []store.RecoveryStep{}, Incomplete: true}
	if err := e.enqueueNotifications([]notify.Item{{Type: "exhausted", Scope: "total", Provider: "codex", Recovery: recovery}}); err != nil {
		t.Fatal(err)
	}
	_, b = runningInbox(t, c, dir, true)
	page := getNotifications(t, b, nil)
	if raw, _ := json.Marshal(page.Notifications); page.Gap || len(page.Notifications) != 2 || !strings.Contains(string(raw), `"recovery_estimate":{"steps":[],"incomplete":true}`) {
		t.Fatalf("got %s", raw)
	}
}
