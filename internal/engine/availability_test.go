package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

const bothAvailability = `{"bark_url":"BARK","timezone":"Asia/Shanghai","notification_channels":{"bark":{"scopes":["account","total"],"types":["exhausted","recovery"]},"mcp":{"enabled":true,"scopes":["account","total"],"types":["exhausted","recovery"]}}}`

func TestAvailabilityFlow(t *testing.T) {
	for _, tc := range []struct{ lang, one, out, back string }{
		{"zh", "🔴 Claude#e1 · 周额度耗尽/预计明天 01:00 恢复（4 小时 20 分钟后）", "🔴 Claude · 全部账号不可用/Claude#e2 的 5h 额度已耗尽\n预计今天 22:00 恢复 1 个，明天 01:00 全部恢复", "🟢 Claude#e2 · 5h 已恢复至 100%/当前可用账号 1/2"},
		{"en", "🔴 Claude#e1 · weekly quota exhausted/Expected recovery: tomorrow 01:00 (in 4h 20m)", "🔴 Claude · All accounts unavailable/Claude#e2: 5h quota exhausted\nExpected recovery: 1 back today 22:00, all back tomorrow 01:00", "🟢 Claude#e2 · 5h recovered to 100%/Available accounts: 1/2"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			r := newFlowRig(t, bothAvailability, "e1", "e2")
			r.e.lang, r.e.state.Language, r.e.alerts.Lang = tc.lang, tc.lang, tc.lang
			check := func(got []string, want string) {
				t.Helper()
				t.Log(got[0])
				if got[0] != want {
					t.Errorf("want %s", want)
				}
			}
			r.c.t = time.Date(2026, 12, 1, 20, 39, 0, 0, shanghai)
			a, b := r.accounts[0], r.accounts[1]
			a.five, b.week = 77, 58
			a.reset, b.reset = r.c.t.Add(2*time.Hour), r.c.t.Add(81*time.Minute)
			a.weekReset = r.c.t.Add(261 * time.Minute)
			r.expect(0, 0)
			a.week = 0
			check(r.expect(time.Minute, 1, "exhausted account ***e1 seven-day 0"), tc.one)
			b.five = 0
			bark := r.expect(2*time.Minute, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
			check(bark, tc.out)
			page := getNotifications(t, r.mcp, nil)
			i := page.Notifications[len(page.Notifications)-1]
			if i.TotalAccounts != 2 || i.AvailableAccounts == nil || *i.AvailableAccounts != 0 || i.Account != "" || i.RecoveryEstimate == nil || len(i.RecoveryEstimate.Steps) != 2 || i.RecoveryEstimate.Steps[0].At != "2026-12-01T22:00:00+08:00" {
				t.Fatal(i)
			}
			r.start(bothAvailability)
			r.expect(pollGap, 0)
			b.five, b.reset = 100, b.reset.Add(5*time.Hour)
			check(r.expect(pollGap, 1, "recovery account ***e2 five-hour 100", "recovery total availability 50"), tc.back)
		})
	}
}

func TestAvailabilityLifecycle(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	cfg := r.e.config()
	cfg.AccountWeights = map[string]float64{"b": 2}
	cfg.Timezone = "Asia/Shanghai"
	r.configure(cfg)
	a, b := r.use["a"], r.use["b"]
	a.week, b.five = 0, 80
	r.want(r.round(0))
	b.five = 0
	r.want(r.round(pollGap), "notice five-hour", "exhausted availability")
	if got := r.totalEstimate(); got != `{"steps":[{"at":"2026-12-01T16:00:00+08:00","remaining_percent":50},{"at":"2026-12-04T16:00:00+08:00","remaining_percent":100}],"incomplete":false}` {
		t.Fatal(got)
	}
	a.five = 0
	r.want(r.round(pollGap))
	// The 5h total rises, but the account's week still blocks it.
	a.five = 90
	r.want(r.round(pollGap), "recovery five-hour")
	a.five = 0
	r.want(r.round(pollGap))
	b.five = 90
	r.want(r.round(pollGap), "recovery five-hour", "recovery availability")
}

func TestAvailabilityMixedAndMissing(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	a, b := r.use["a"], r.use["b"]
	a.noFive, a.week = true, 0
	r.want(r.round(0))
	b.five, a.fail = 0, true
	r.want(r.round(pollGap))
	r.restart()
	r.want(r.round(pollGap))
	a.fail = false
	r.want(r.round(pollGap), "exhausted availability")
	r.restart()
	r.want(r.round(pollGap))
	cfg := r.e.config()
	cfg.RecoveryNotify.FiveHour = "off"
	r.configure(cfg)
	b.five = 90
	r.want(r.round(pollGap))
	b.five = 0
	r.want(r.round(pollGap), "exhausted availability")
	a.noFive = false
	r.want(r.round(pollGap))
}

func TestAvailabilityScopeAndRestart(t *testing.T) {
	for _, tc := range []struct {
		scope          string
		total, account bool
	}{
		{`"account"`, false, true}, {`"total"`, true, false}, {`"total","account"`, true, true},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			settings := strings.ReplaceAll(bothAvailability, `"account","total"`, tc.scope)
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.week = 0
			r.expect(0, 0)
			b.five = 0
			m, bark := r.round(pollGap)
			if len(bark) != 1 || strings.Contains(bark[0], "#e2") != tc.account || strings.Contains(bark[0], "全部账号不可用") != tc.total || strings.Contains(strings.Join(m, " "), "availability") != tc.total {
				t.Fatalf("got %q %q", m, bark)
			}
			r.start(settings)
			r.expect(pollGap, 0)
		})
	}
}

func TestAvailabilityWebhookSuccess(t *testing.T) {
	for _, same := range []bool{true, false} {
		settings := strings.Replace(bothAvailability, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
		settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["account","total"],"types":["exhausted","recovery"]},"mcp":`, 1)
		r := newFlowRig(t, settings, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		if same {
			a.five = 0
		} else {
			a.week = 0
		}
		r.expect(0, 0)
		r.barkDown = true
		b.five = 0
		window := "availability"
		if same {
			window = "five-hour"
		}
		r.expect(pollGap, 2, "exhausted account ***e2 five-hour 0", "exhausted total "+window+" 0")
		r.start(settings)
		r.expect(time.Minute, 0)
		r.barkDown = false
		r.expect(pollGap, 0)
	}
}

func TestAvailabilityBarkRetry(t *testing.T) {
	for _, same := range []bool{true, false} {
		r := newFlowRig(t, bothAvailability, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		window, pct := "availability", "50"
		if same {
			a.five = 0
			window = "five-hour"
		} else {
			a.week = 0
		}
		r.expect(0, 0)
		for _, kind := range []string{"exhausted", "recovery"} {
			r.barkDown = true
			value, percent := "0", "0"
			if kind == "exhausted" {
				b.five = 0
			} else {
				b.five, b.reset = 100, b.reset.Add(5*time.Hour)
				value, percent = "100", pct
			}
			r.expect(pollGap, 0, kind+" account ***e2 five-hour "+value, kind+" total "+window+" "+percent)
			r.start(bothAvailability)
			r.barkDown = false
			r.expect(time.Minute, 0)
			got := r.expect(pollGap, 1)
			if !strings.Contains(got[0], "#e2") {
				t.Fatal(got)
			}
			r.expect(pollGap, 0)
		}
	}
}

func TestBarkDepletion(t *testing.T) {
	r := newTotalRig(t, "a", "b")
	keys := []string{"codex:a:codex:main", "codex:b:codex:main"}
	predict := func() time.Time { return r.e.barkDepletion(context.Background(), keys, "five-hour", r.c.t) }
	r.round(0)
	if !predict().IsZero() {
		t.Fatal("no slope in one sample")
	}
	for range 3 {
		r.use["a"].five -= 20
		r.use["b"].five -= 10
		r.round(pollGap)
	}
	if d := predict().Sub(r.c.t); d < 29*time.Minute || d > 31*time.Minute {
		t.Fatalf("last account runs out in %s", d)
	}
	r.use["a"].fail = true
	r.round(pollGap)
	if !predict().IsZero() {
		t.Fatal("account unread")
	}
}

func TestAvailabilityElapsedAndUnknownTime(t *testing.T) {
	r := newTotalRig(t)
	for _, pin := range []string{"a", "b"} {
		r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "claude"})
	}
	start := r.c.t
	read := func(pin string, five, week float64, reset time.Time) host.KeptQuota {
		c := claudeCard(pin, r.c.t, reset, five)
		for i, w := range c.Groups[0].Windows {
			if w.ID == quota.WindowSevenDay {
				c.Groups[0].Windows[i].Remaining = week
				c.Groups[0].Windows[i].Reset = time.Time{}
			}
		}
		return c
	}
	r.h.kept = []host.KeptQuota{read("a", 80, 0, start.Add(4*time.Hour)), read("b", 20, 80, start.Add(time.Hour))}
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept[1] = read("b", 0, 80, start.Add(time.Hour))
	r.want(r.round(0), "exhausted availability")
	if estimate := r.totalEstimate(); !strings.Contains(estimate, `"incomplete":true`) || !strings.Contains(estimate, `"remaining_percent":50`) {
		t.Fatal(estimate)
	}
	r.want(r.round(time.Hour))
	r.restart()
	r.want(r.round(0))
	r.h.kept[1] = read("b", 100, 80, start.Add(5*time.Hour))
	r.want(r.round(0), "recovery availability")
}

func TestAvailabilityDoesNotFollowMembership(t *testing.T) {
	r := newTotalRig(t, "a", "b", "c")
	a, b, c := r.use["a"], r.use["b"], r.use["c"]
	a.week, b.five = 0, 0
	r.want(r.round(0))
	r.off("c", true)
	r.want(r.round(pollGap))
	r.off("c", false)
	r.want(r.round(pollGap))
	cfg := r.e.config()
	cfg.HiddenGroups = []string{"codex|GPT"}
	r.configure(cfg)
	c.five = 0
	r.want(r.round(pollGap))
	cfg.HiddenGroups = nil
	r.configure(cfg)
	r.want(r.round(pollGap))
	c.five = 90
	r.want(r.round(pollGap), "recovery availability")
	all := r.h.auths
	r.h.auths = all[:2]
	r.want(r.round(pollGap))
	r.restart()
	r.want(r.round(pollGap))
	r.h.auths = all
	r.want(r.round(pollGap))
}

func TestAvailabilityIndependentPools(t *testing.T) {
	r := newTotalRig(t)
	for _, pin := range []string{"a", "b"} {
		r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "agy-cli"})
	}
	reset := r.c.t.Add(3 * time.Hour)
	for _, pin := range []string{"a", "b"} {
		card := host.KeptQuota{Pin: pin, ReadAt: r.c.t}
		for _, pool := range []string{"gemini", "claude & gpt"} {
			g, _ := providers.AntigravityPoolOf(pool)
			card.Groups = append(card.Groups, quota.RawGroup{Key: g.Key, SourceLabel: g.SourceLabel, Windows: []quota.Window{
				{ID: g.FiveHour, Label: quota.LabelFiveHour, Period: quota.FiveHours, Remaining: 80, Reset: reset},
				{ID: g.Weekly, Label: quota.LabelSevenDay, Period: quota.SevenDays, Remaining: 80, Reset: reset.Add(24 * time.Hour)},
			}})
		}
		r.h.kept = append(r.h.kept, card)
	}
	r.h.kept[0].Groups[0].Windows[1].Remaining = 0
	r.h.kept[1].Groups[1].Windows[0].Remaining = 0
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept[1].ReadAt = r.c.t
	r.h.kept[1].Groups[0].Windows[0].Remaining = 0
	r.want(r.round(0), "notice gemini-5h", "exhausted availability")
	for _, msg := range r.sender.sent {
		for _, item := range msg.Items {
			if item.Group != "Gemini" {
				t.Fatal(item)
			}
		}
	}
}

func TestAvailabilityInboxRetry(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	for _, kind := range []string{"exhausted", "recovery"} {
		r.e.alerts.Sender.(*notify.Fanout).Inbox.Put = func([]notify.Item) error { return errors.New("disk full") }
		value, pct := "0", "0"
		if kind == "exhausted" {
			b.five = 0
		} else {
			b.five, b.reset = 100, b.reset.Add(5*time.Hour)
			value, pct = "100", "50"
		}
		r.expect(pollGap, 1)
		r.start(bothAvailability)
		r.expect(pollGap, 0, kind+" account ***e2 five-hour "+value, kind+" total availability "+pct)
		r.expect(pollGap, 0)
	}
}

func TestAvailabilityTotalWebhookDoesNotCoverAccount(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
	settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["total"],"types":["exhausted"]},"mcp":`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	r.barkDown = true
	b.five = 0
	got := r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	if strings.Contains(got[0], "#") || !strings.Contains(got[0], "当前可用账号：0/2") {
		t.Fatal(got)
	}
	r.start(settings)
	r.barkDown = false
	got = r.expect(pollGap, 1)
	if !strings.Contains(got[0], "#e2") || strings.Contains(got[0], "hook") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestAvailabilityMixedBatch(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"exhausted","recovery"`, `"exhausted","recovery","low"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	b.five, b.week = 0, 15
	got := r.expect(pollGap, 2, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	if !strings.Contains(got[0], "Claude#e2 的 5h") || !strings.Contains(got[1], "15%") || strings.Contains(got[1], "5h") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

const allQuotaBark = `{"bark_url":"BARK","timezone":"Asia/Shanghai","notification_channels":{"bark":{"scopes":["account","total"]},"mcp":{"enabled":true,"scopes":["account","total"],"types":["notice","low","critical","recovery","exhausted","reminder"]}}}`

func TestBarkOutageCoversWindow(t *testing.T) {
	for _, tc := range []struct {
		name, bark, want string
		account          bool
	}{
		{"all", `"scopes":["account","total"]`, "全部账号不可用", true},
		{"only totals", `"scopes":["total"]`, "全部账号不可用", false},
		{"no exhausted", `"scopes":["account","total"],"types":["notice"]`, "合计剩余", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := strings.Replace(allQuotaBark, `"scopes":["account","total"]`, tc.bark, 1)
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.five, a.week, b.five, b.week = 77, 0, 80, 58
			r.expect(0, 0)
			b.five = 0
			got := r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "notice total five-hour 38.5", "exhausted total availability 0")
			if !strings.Contains(got[0], tc.want) || strings.Contains(got[0], "#e2") != tc.account {
				t.Fatal(got)
			}
			r.start(settings)
			r.expect(pollGap, 0)
		})
	}
}

func TestBarkRiseWhileUnavailable(t *testing.T) {
	for _, scope := range []string{`["account","total"]`, `["total"]`, `["account"]`} {
		settings := strings.Replace(allQuotaBark, `["account","total"]`, scope, 1)
		r := newFlowRig(t, settings, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, a.week, b.five, b.week = 77, 0, 0, 58
		r.expect(0, 0)
		a.five = 0
		r.round(pollGap)
		a.five, a.reset = 99, a.reset.Add(5*time.Hour)
		got := r.expect(pollGap, 1, "recovery account ***e1 five-hour 99", "recovery total five-hour 49.5")
		want := "⚪ Claude#e1 · 5h 回升至 99%/仍无可用账号"
		if scope == `["total"]` {
			want = "⚪ Claude · 5h 合计回升至 50%/仍无可用账号"
		}
		if got[0] != want {
			t.Fatal(got)
		}
		r.expect(pollGap, 0)
	}
}

func TestBarkCoalescedProgress(t *testing.T) {
	for _, inboxFails := range []bool{false, true} {
		settings := strings.Replace(allQuotaBark, `"timezone"`, `"reset_reminder":{"five_hour":"all","seven_day":"off"},"timezone"`, 1)
		r := newFlowRig(t, settings, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, a.week, b.five, b.week = 17, 0, 90, 58
		b.reset = r.c.t.Add(time.Hour + time.Minute)
		r.expect(0, 0)
		r.barkDown = !inboxFails
		if inboxFails {
			r.e.alerts.Sender.(*notify.Fanout).Inbox.Put = func([]notify.Item) error { return errors.New("disk full") }
		}
		b.five = 0
		items := []string{"exhausted account ***e2 five-hour 0", "critical total five-hour 8.5", "exhausted total availability 0", "reminder account ***e2 five-hour 0", "reminder total five-hour 8.5"}
		if inboxFails {
			r.expect(pollGap, 1)
		} else {
			r.expect(pollGap, 0, items...)
		}
		if r.barkAttempts != 1 {
			t.Fatalf("got %d Bark attempts", r.barkAttempts)
		}
		r.start(settings)
		r.barkDown = false
		if inboxFails {
			r.expect(pollGap, 0, items...)
		} else {
			r.expect(time.Minute, 0)
			r.expect(pollGap, 1)
		}
		r.expect(pollGap, 0)
	}
}

func TestBarkNeutralRetry(t *testing.T) {
	r := newFlowRig(t, allQuotaBark, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.five = 0, 0, 0
	r.expect(0, 0)
	r.barkDown = true
	a.five, a.reset = 99, a.reset.Add(5*time.Hour)
	r.expect(pollGap, 0, "recovery account ***e1 five-hour 99", "recovery total five-hour 49.5")
	r.start(allQuotaBark)
	r.barkDown = false
	r.expect(time.Minute, 0)
	got := r.expect(pollGap, 1)
	if !strings.Contains(got[0], "#e1") || !strings.Contains(got[0], "仍无可用账号") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestBarkOutagePartialWebhook(t *testing.T) {
	for _, kind := range []string{"exhausted", "low"} {
		settings := strings.Replace(allQuotaBark, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
		settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["account","total"],"types":["`+kind+`"]},"mcp":`, 1)
		r := newFlowRig(t, settings, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, a.week = 30, 0
		r.expect(0, 0)
		r.barkDown = true
		b.five = 0
		hooks := 1
		if kind == "exhausted" {
			hooks = 2
		}
		r.expect(pollGap, hooks, "exhausted account ***e2 five-hour 0", "low total five-hour 15", "exhausted total availability 0")
		if r.barkAttempts != 1 {
			t.Fatal(r.barkAttempts)
		}
		r.start(settings)
		r.barkDown = false
		got := r.expect(pollGap, 1)
		if strings.Contains(got[0], "hook") || strings.Contains(got[0], "全部账号不可用") != (kind == "low") || strings.Contains(got[0], "15%") != (kind == "exhausted") {
			t.Fatal(got)
		}
		r.expect(pollGap, 0)
	}
}

func TestBarkOutageUnrelatedReminder(t *testing.T) {
	settings := strings.Replace(allQuotaBark, `"timezone"`, `"reset_reminder":{"five_hour":"all","seven_day":"off"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week, a.reset = 0, r.c.t.Add(time.Hour+time.Minute)
	r.expect(0, 0)
	b.five = 0
	got := r.expect(pollGap, 3, "exhausted account ***e2 five-hour 0", "notice total five-hour 45", "exhausted total availability 0", "reminder account ***e1 five-hour 90", "reminder total five-hour 45")
	all := strings.Join(got, "\n")
	if strings.Count(all, "即将重置") != 2 || !strings.Contains(all, "全部账号不可用") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}
