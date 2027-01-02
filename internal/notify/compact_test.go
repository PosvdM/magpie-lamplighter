package notify

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func checkCompact(t *testing.T, s BarkSummary, title, body string) {
	t.Helper()
	got, text := CompactBark(s)
	if got != title || text != body {
		t.Errorf("got  %q / %q\nwant %q / %q", got, text, title, body)
	}
	if strings.Contains(got, "\n") || strings.Count(text, "\n") > 1 {
		t.Errorf("too many lines: %q / %q", got, text)
	}
}

func barkTestItem(kind, id string, pct float64, at time.Time) Item {
	return Item{Type: kind, Scope: config.ScopeAccount, Window: id, RemainingPercent: &pct, ResetAt: formatReset(at)}
}

func barkTestEstimate(at time.Time) *store.RecoveryEstimate {
	return &store.RecoveryEstimate{Steps: []store.RecoveryStep{{At: formatReset(at), RemainingPercent: 100}}, OtherWindows: []store.WindowRemaining{{Window: "unrelated", RemainingPercent: 42}}}
}

func TestCompactBarkAccount(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 40, 0, 0, time.UTC)
	later := now.Add(260 * time.Minute)
	item := barkTestItem(config.TypeExhausted, quota.WindowSevenDay, 0, now.Add(time.Hour))
	item.Recovery = barkTestEstimate(later)
	s := BarkSummary{Now: now, Location: time.FixedZone("+08", 8*3600), Label: "Claude#e1", Items: []Item{item}}
	checkCompact(t, s, "🔴 Claude#e1 · 周额度耗尽", "预计明天 01:00 恢复（4 小时 20 分钟后）")
	s.English = true
	checkCompact(t, s, "🔴 Claude#e1 · weekly quota exhausted", "Expected recovery: tomorrow 01:00 (in 4h 20m)")
	s.English = false
	s.Now = now.Add(2 * time.Minute)
	s.Label = "Claude#e2"
	s.Items[0].Window = quota.WindowFiveHour
	s.Items[0].Recovery = barkTestEstimate(now.Add(80 * time.Minute))
	checkCompact(t, s, "🔴 Claude#e2 · 5h 额度耗尽", "预计今天 22:00 恢复（1 小时 18 分钟后）")
	// 重置时间不代表账号恢复时间。
	for _, r := range []*store.RecoveryEstimate{nil, {Incomplete: true}, barkTestEstimate(s.Now), barkTestEstimate(now), {Steps: []store.RecoveryStep{{At: "invalid", RemainingPercent: 100}}}} {
		s.Items[0].Recovery = r
		checkCompact(t, s, "🔴 Claude#e2 · 5h 额度耗尽", "预计恢复时间未知")
	}
}

func TestCompactBarkPool(t *testing.T) {
	now := time.Date(2027, 1, 2, 20, 42, 0, 0, time.UTC)
	steps := []BarkStep{{now.Add(78 * time.Minute), 1}, {now.Add(258 * time.Minute), 2}}
	a := &BarkAvailability{AllDown: true, Total: 2, Account: "Claude#e2", Window: quota.WindowFiveHour, Steps: slices.Clone(steps)}
	s := BarkSummary{Now: now, Label: "Claude", Availability: a, Items: []Item{{Scope: config.ScopeTotal, Type: config.TypeExhausted, Window: "availability", Account: "not selected"}}}
	const title = "🔴 Claude · 全部账号不可用"
	const forecast = "预计今天 22:00 恢复 1 个，明天 01:00 全部恢复"
	checkCompact(t, s, title, "Claude#e2 的 5h 额度已耗尽\n"+forecast)
	s.English = true
	checkCompact(t, s, "🔴 Claude · All accounts unavailable", "Claude#e2: 5h quota exhausted\nExpected recovery: 1 back today 22:00, all back tomorrow 01:00")
	s.English = false
	a.Account = ""
	checkCompact(t, s, title, forecast)
	if !slices.Equal(steps, a.Steps) || s.Items[0].Account != "not selected" {
		t.Fatal("input changed")
	}
	a.Steps, a.Incomplete = steps[:1], true
	checkCompact(t, s, title, "预计今天 22:00 恢复 1 个，其余时间未知")
	for _, bad := range [][]BarkStep{nil, {{now, 1}}, {{now.Add(time.Hour), 3}}, {{now.Add(time.Hour), 2}}} {
		a.Steps = bad
		checkCompact(t, s, title, "预计恢复时间未知")
	}
	a.AllDown, a.Back, a.Incomplete = false, true, false
	a.Available, a.Steps = 1, steps[1:]
	checkCompact(t, s, "🟢 Claude · 已有账号恢复可用", "当前可用账号 1/2\n预计明天 01:00 全部恢复（4 小时 18 分钟后）")
	for _, n := range []int{-1, 0, 3} {
		a.Available = n
		checkCompact(t, s, "", "")
	}
}

func TestCompactBarkClock(t *testing.T) {
	now := time.Date(2027, 12, 31, 23, 59, 35, 0, time.UTC)
	a := &BarkAvailability{AllDown: true, Total: 4, Steps: []BarkStep{{now.Add(30 * time.Second), 1}, {now.Add(40 * time.Second), 2}, {now.Add(25 * time.Hour), 4}}}
	s := BarkSummary{Label: "GPT", Now: now, Availability: a}
	const title = "🔴 GPT · 全部账号不可用"
	checkCompact(t, s, title, "预计明天 00:00:05 恢复 1 个，00:00:15 累计 2 个可用，2028/01/02 00:59:35 全部恢复")
	a.Steps = append([]BarkStep{{now.Add(time.Second), 1}}, a.Steps...)
	a.Steps[1].Available, a.Steps[2].Available = 2, 3
	checkCompact(t, s, title, "预计今天 23:59:36 恢复 1 个，另有 2 阶段，2028/01/02 00:59:35 全部恢复")
	a.Steps = []BarkStep{{now.Add(30 * time.Second), 4}}
	checkCompact(t, s, title, "预计明天 00:00:05 全部恢复（不到 1 分钟后）")
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	s.Location = loc
	s.Now = time.Date(2027, 3, 14, 1, 30, 0, 0, loc)
	a.Steps = []BarkStep{{s.Now.Add(time.Hour), 4}}
	checkCompact(t, s, title, "预计今天 03:30 全部恢复（1 小时后）")
	a.Steps = []BarkStep{{s.Now.Add(23 * time.Hour), 4}}
	checkCompact(t, s, title, "预计明天 01:30 全部恢复（23 小时后）")
	s.Now = time.Date(2027, 11, 7, 0, 30, 0, 0, loc)
	a.Steps = []BarkStep{{s.Now.Add(time.Hour), 1}, {s.Now.Add(2 * time.Hour), 4}}
	checkCompact(t, s, title, "预计今天 01:30 -04:00 恢复 1 个，01:30 -05:00 全部恢复")
}

func TestCompactBarkWeighted(t *testing.T) {
	now := time.Date(2027, 1, 2, 20, 0, 0, 0, time.UTC)
	item := barkTestItem(config.TypeExhausted, "3p-5h", 0, time.Time{})
	item.Scope, item.Account = config.ScopeTotal, "ignored"
	r := &store.RecoveryEstimate{Steps: []store.RecoveryStep{{At: formatReset(now.Add(time.Hour)), RemainingPercent: 25}, {At: formatReset(now.Add(5 * time.Hour)), RemainingPercent: 100}}}
	item.Recovery = r
	s := BarkSummary{Label: "Claude / GPT", Now: now, Items: []Item{item}}
	const title = "🔴 Claude / GPT · 5h 合计额度耗尽"
	checkCompact(t, s, title, "预计今天 21:00 恢复至 25%，明天 01:00 恢复至 100%")
	r.Incomplete = true
	r.Steps[0].RemainingPercent, r.Steps[1].RemainingPercent = 0.1, 99.99
	checkCompact(t, s, title, "预计今天 21:00 恢复至 <1%，明天 01:00 恢复至 >99%，其余时间未知")
	for _, v := range []float64{math.NaN(), math.Inf(1), 0, -1, 101} {
		r.Steps[0].RemainingPercent = v
		checkCompact(t, s, title, "预计恢复时间未知")
	}
}

func TestCompactBarkThresholds(t *testing.T) {
	now := time.Date(2027, 1, 2, 20, 40, 0, 0, time.UTC)
	at := now.Add(150 * time.Minute)
	s := BarkSummary{Now: now, Label: "Claude#e1", Items: []Item{barkTestItem(config.TypeNotice, quota.WindowFiveHour, 50, at)}}
	checkCompact(t, s, "🟡 Claude#e1 · 5h 剩余 50%", "今天 23:10 重置")
	s.English = true
	checkCompact(t, s, "🟡 Claude#e1 · 5h 50% left", "Resets today 23:10")
	s.English = false
	s.Items[0].Type = config.TypeReminder
	checkCompact(t, s, "⏰ Claude#e1 · 5h 即将重置", "剩余 50% · 今天 23:10 重置")
	s.Items[0] = barkTestItem(config.TypeCritical, quota.WindowFiveHour, 8, at)
	s.Items[0].Scope = config.ScopeTotal
	s.Label = "Claude"
	s.Depletes = now.Add(35 * time.Minute)
	const title = "🔴 Claude · 5h 合计剩余 8%"
	checkCompact(t, s, title, "预计 35 分钟后耗尽")
	s.English = true
	checkCompact(t, s, "🔴 Claude · 5h total 8% left", "Expected to run out in 35m")
	s.English = false
	for _, d := range []time.Time{{}, now, at.Add(time.Second)} {
		s.Depletes = d
		checkCompact(t, s, title, "下个账号重置：今天 23:10")
	}
	s.Items[0].Type = config.TypeReminder
	s.Items[0].ResetAt = ""
	checkCompact(t, s, "⏰ Claude · 5h 有账号即将重置", "合计剩余 8%")
}

func TestCompactBarkRecovery(t *testing.T) {
	now := time.Date(2027, 1, 2, 20, 40, 0, 0, time.UTC)
	a := &BarkAvailability{Available: 1, Total: 2}
	s := BarkSummary{Now: now, Label: "Claude#e2", Availability: a, Items: []Item{barkTestItem(config.TypeRecovery, quota.WindowFiveHour, 100, now.Add(time.Hour))}}
	const title = "🟢 Claude#e2 · 5h 已恢复至 100%"
	checkCompact(t, s, title, "当前可用账号 1/2")
	s.English = true
	checkCompact(t, s, "🟢 Claude#e2 · 5h recovered to 100%", "Available accounts: 1/2")
	s.Items[0].RemainingPercent = new(0.0)
	checkCompact(t, s, "⚪ Claude#e2 · new cycle · 5h 0%", "Available accounts: 1/2")
	s.English = false
	checkCompact(t, s, "⚪ Claude#e2 · 周期更新 · 5h 0%", "当前可用账号 1/2")
	s.Items[0].RemainingPercent = nil
	checkCompact(t, s, "⚪ Claude#e2 · 周期更新 · 5h 未知", "当前可用账号 1/2")
	s.English = true
	checkCompact(t, s, "⚪ Claude#e2 · new cycle · 5h unknown", "Available accounts: 1/2")
	s.English = false
	s.Items[0].RemainingPercent = new(100.0)
	a.Available = 0
	checkCompact(t, s, "⚪ Claude#e2 · 5h 回升至 100%", "仍无可用账号")
	s.English = true
	checkCompact(t, s, "⚪ Claude#e2 · 5h rose to 100%", "No accounts available yet")
	s.English = false
	a.Available = -1
	checkCompact(t, s, title, "今天 21:40 重置")
	for _, v := range []float64{-1, 101, math.Inf(1), math.NaN()} {
		s.Items[0].RemainingPercent = &v
		checkCompact(t, s, "⚪ Claude#e2 · 周期更新 · 5h 未知", "今天 21:40 重置")
	}
}

func TestCompactBarkWindows(t *testing.T) {
	now := time.Date(2027, 1, 2, 20, 40, 0, 0, time.UTC)
	at := now.Add(80 * time.Minute)
	s := BarkSummary{Now: now, Label: "Claude#e1", Items: []Item{barkTestItem(config.TypeLow, quota.WindowFiveHour, 20, at), barkTestItem(config.TypeNotice, quota.WindowSevenDay, 45, at)}}
	checkCompact(t, s, "🟠 Claude#e1 · 5h 20% / 7d 45%", "今天 22:00 重置")
	s.Items[1].Window = "gemini-5h"
	checkCompact(t, s, "🟠 Claude#e1 · five-hour 20% / gemini-5h 45%", "今天 22:00 重置")
	s.Items[1].Window = quota.WindowSevenDay
	s.Items[0].Type, s.Items[0].Recovery = config.TypeExhausted, barkTestEstimate(now.Add(72*time.Hour))
	checkCompact(t, s, "🔴 Claude#e1 · 5h 耗尽 / 7d 45%", "5h 预计 01/05 20:40 恢复 / 7d 今天 22:00 重置")
	s.Items[1].Type, s.Items[1].Recovery = config.TypeExhausted, s.Items[0].Recovery
	checkCompact(t, s, "🔴 Claude#e1 · 5h、7d 额度耗尽", "预计 01/05 20:40 恢复")
	s.Items = s.Items[:1]
	for id, name := range map[string]string{"seven-day-opus": "Opus 周额度", "seven-day-sonnet": "Sonnet 周额度", quota.WindowFable: "周额度", "3p-weekly": "周额度", "gemini-weekly": "周额度", "window-30d": "30d 额度"} {
		s.Items[0].Window = id
		checkCompact(t, s, "🔴 Claude#e1 · "+name+"耗尽", "预计 01/05 20:40 恢复（3 天后）")
	}
	for _, items := range [][]Item{nil, {{Scope: ScopeGlobal, Type: config.TypeResetCompleted}}, {{Scope: config.ScopeTotal, Type: config.TypeNotice, Window: "unknown"}}, {{Scope: config.ScopeAccount, Type: config.TypeNotice, Window: quota.WindowFiveHour}, {Scope: config.ScopeTotal, Type: config.TypeNotice, Window: quota.WindowSevenDay}}} {
		s.Items = items
		checkCompact(t, s, "", "")
	}
}
