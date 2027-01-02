package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

func TestDeliveryCrossWindowReturn(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.week = 77, 0, 58
	r.expect(0, 0)
	b.five = 0
	r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	a.week, a.weekReset = 100, a.reset.Add(10*24*time.Hour)
	got := r.expect(pollGap, 1, "recovery account ***e1 seven-day 100", "recovery total availability 50", "recovery total seven-day 79")
	page := getNotifications(t, r.mcp, nil)
	last := page.Notifications[len(page.Notifications)-1]
	if last.Window != notify.AvailabilityWindow || last.AvailableAccounts == nil || *last.AvailableAccounts != 1 || last.TotalAccounts != 2 || last.Account != "" {
		t.Fatal(last)
	}
	if !strings.Contains(got[0], "1/2") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryTwoWindows(t *testing.T) {
	for _, setting := range []string{bothAvailability, strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)} {
		r := newFlowRig(t, setting, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, a.week, b.five, b.week = 0, 0, 80, 0
		r.expect(0, 0)
		a.five, a.week, a.reset = 100, 100, a.reset.Add(7*24*time.Hour)
		m, bark := r.round(pollGap)
		if len(bark) != 1 || !strings.Contains(bark[0], "5h") || !strings.Contains(bark[0], "7d") || !strings.Contains(bark[0], "1/2") {
			t.Errorf("%q %q", m, bark)
		}
	}
}

func TestDeliverySplitLevel(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"exhausted","recovery"`, `"exhausted","low"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	var sent []notify.Message
	r.e.alerts.OnSent = func(m notify.Message) { sent = append(sent, m) }
	b.five, b.week = 0, 15
	r.expect(pollGap, 2, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	if len(sent) != 2 || sent[1].Level != notify.LevelActive || len(sent[1].Items) != 1 || sent[1].Items[0].Window != quota.WindowSevenDay {
		t.Fatal(sent)
	}
}

func TestDeliveryHotReload(t *testing.T) {
	for _, scope := range []string{`["account","total"]`, `["total"]`, `["account"]`, `[]`} {
		r := newFlowRig(t, bothAvailability, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.week = 0
		r.expect(0, 0)
		b.five = 0
		r.c.add(pollGap)
		ctx := context.Background()
		r.e.pollKept(ctx)
		settings := strings.Replace(bothAvailability, `["account","total"]`, scope, 1)
		cfg := r.parse(settings)
		cfg.PollIntervalSeconds += 60
		r.e.Configure(cfg, nil)
		r.e.applyRuntimeConfig(cfg)
		r.e.processTotals(ctx, cfg, r.c.t)
		r.mu.Lock()
		got := strings.Join(r.pushed, "\n")
		r.mu.Unlock()
		if strings.Contains(got, "#e2") != strings.Contains(scope, "account") || strings.Contains(got, "全部账号不可用") != strings.Contains(scope, "total") {
			t.Errorf("%s %s", scope, got)
		}
		r.pull()
		r.expect(pollGap, 0)
	}
}

func TestDeliveryUpgradeRetry(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five = 0
	r.expect(0, 0)
	r.e.state.Availability = nil
	r.barkDown = true
	b.five = 0
	r.expect(pollGap, 0, "exhausted account ***e2 five-hour 0", "exhausted total five-hour 0")
	r.start(bothAvailability)
	r.barkDown = false
	got := r.expect(pollGap, 1)
	if !strings.Contains(got[0], "全部账号不可用") {
		t.Fatal(got)
	}
}

func TestDeliveryPairWaitsForReading(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	r.barkDown = true
	b.five = 0
	r.expect(pollGap, 0, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	r.barkDown = false
	r.c.add(6 * time.Minute)
	r.e.processTotals(context.Background(), r.e.config(), r.c.t)
	r.round(4 * time.Minute)
	if len(r.pushed) != 1 || !strings.Contains(r.pushed[0], "#e2") {
		t.Fatal(r.pushed)
	}
}

func TestDeliveryDerivedPool(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.fable, b.fable = new(70.), new(70.)
	a.five = 0
	r.expect(0, 0)
	b.five = 0
	r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total five-hour 0")
	b.five, b.reset = 100, b.reset.Add(5*time.Hour)
	r.expect(pollGap, 1, "recovery account ***e2 five-hour 100", "recovery total five-hour 50")
}

func TestDeliveryEarlierReminderBackoff(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `"exhausted","recovery"`, `"exhausted","recovery","reminder"`)
	settings = strings.Replace(settings, `"timezone"`, `"reset_reminder":{"five_hour":"all","seven_day":"off"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, b.five = 0, 0
	b.reset = r.c.t.Add(time.Hour + time.Minute)
	r.expect(0, 0)
	r.barkDown = true
	r.expect(2*time.Minute, 0, "reminder account ***e2 five-hour 0", "reminder total five-hour 0")
	r.barkDown = false
	b.five, b.reset = 100, b.reset.Add(5*time.Hour)
	r.expect(time.Minute, 1, "recovery account ***e2 five-hour 100", "recovery total five-hour 50")
	r.start(settings)
	r.expect(pollGap, 0)
}

func TestDeliveryKnownReturnWithElapsed(t *testing.T) {
	r := newTotalRig(t)
	for _, pin := range []string{"a", "b"} {
		r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "claude"})
	}
	start := r.c.t
	a, b := claudeCard("a", start, start.Add(4*time.Hour), 77), claudeCard("b", start, start.Add(4*time.Hour), 5)
	a.Groups[0].Windows[1].Remaining = 0
	a.Groups[0].Windows[1].Reset = start.Add(15 * time.Minute)
	r.h.kept = append(r.h.kept, a, b)
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept[1] = claudeCard("b", r.c.t, start.Add(4*time.Hour), 0)
	r.want(r.round(0), "exhausted availability")
	r.want(r.round(15 * time.Minute))
	r.h.kept[1] = claudeCard("b", r.c.t, start.Add(9*time.Hour), 100)
	r.want(r.round(pollGap), "recovery availability")
	for _, m := range r.sender.sent {
		for _, i := range m.Items {
			if i.Window == notify.AvailabilityWindow && (i.TotalAccounts != 2 || *i.AvailableAccounts != 1 || !strings.Contains(m.Body, "已确认")) {
				t.Fatal(m)
			}
		}
	}
	r.c.add(pollGap)
	r.h.kept[1] = claudeCard("b", r.c.t, start.Add(9*time.Hour), 0)
	r.want(r.round(0), "notice five-hour")
}

func TestDeliveryListOrCredentialProblem(t *testing.T) {
	for _, list := range []bool{true, false} {
		r := newFlowRig(t, bothAvailability, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, b.five = 0, 5
		r.expect(0, 0)
		if list {
			r.listDown = true
			r.expect(pollGap, 0)
			r.listDown = false
		}
		b.five = 0
		r.c.add(time.Minute)
		ctx := context.Background()
		r.e.pollKept(ctx)
		if !list {
			r.e.credProblems["claude/1"] = credentialSnapshot{blocked: true}
		}
		r.e.processTotals(ctx, r.e.config(), r.c.t)
		if len(r.pushed) != 1 || !strings.Contains(r.pushed[0], "#e2") || !strings.Contains(r.pushed[0], "全部账号不可用") {
			t.Fatalf("list=%v: %q", list, r.pushed)
		}
		r.pull()
		r.expect(pollGap, 0)
	}
}

func TestDeliveryLongWindow(t *testing.T) {
	r := newTotalRig(t)
	for _, pin := range []string{"a", "b"} {
		r.h.auths = append(r.h.auths, authEntry{AuthIndex: pin, Name: pin, Provider: "claude"})
	}
	cfg := r.e.config()
	cfg.RecoveryNotify.FiveHour = "off"
	r.configure(cfg)
	start := r.c.t
	a, b := claudeCard("a", start, start.Add(4*time.Hour), 77), claudeCard("b", start, start.Add(4*time.Hour), 0)
	a.Groups[0].Windows[1] = quota.Window{ID: "window-30d", Label: "30d", Period: 30 * 24 * time.Hour, Reset: start.Add(29 * 24 * time.Hour), Remaining: 90}
	r.h.kept = append(r.h.kept, a, b)
	r.want(r.round(0))
	r.c.add(pollGap)
	r.h.kept[0].ReadAt = r.c.t
	r.h.kept[0].Groups[0].Windows[1].Remaining = 0
	r.want(r.round(0), "exhausted availability")
	r.c.add(pollGap)
	r.h.kept[0].ReadAt = r.c.t
	r.h.kept[0].Groups[0].Windows[1].Remaining = 100
	r.h.kept[0].Groups[0].Windows[1].Reset = start.Add(59 * 24 * time.Hour)
	r.want(r.round(0), "recovery availability")
}

type delayedBark struct {
	clock *clock
	sent  []notify.Message
	fail  bool
}

func (b *delayedBark) Send(_ context.Context, m notify.Message) error {
	if b.fail {
		b.clock.add(3 * time.Second)
		return context.DeadlineExceeded
	}
	b.sent = append(b.sent, m)
	return nil
}

func TestDeliveryCodexBetweenPolls(t *testing.T) {
	for _, restart := range []bool{true, false} {
		r := newTotalRig(t, "a", "b")
		a, b := r.use["a"], r.use["b"]
		a.week, b.five = 0, 80
		bark := &delayedBark{clock: r.c, fail: true}
		attach := func() {
			cfg := r.e.config()
			cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
			r.e.alerts.Sender = &notify.Fanout{Batch: &notify.BarkBatch{Now: r.c.now, Language: func() string { return "zh" }}, Channels: []notify.Channel{{Name: "Bark", Sender: bark, Filter: &cfg.NotificationChannels.Bark}}}
		}
		attach()
		r.round(0)
		b.five = 0
		r.round(pollGap)
		if len(r.e.state.Availability["codex:main"].Batches) == 0 {
			t.Fatal("failed pair not saved")
		}
		bark.fail = false
		if restart {
			r.restart()
			attach()
		}
		r.c.add(6 * time.Minute)
		r.e.processTotals(context.Background(), r.e.config(), r.c.t)
		r.round(4 * time.Minute)
		r.round(pollGap)
		if len(bark.sent) != 1 || !strings.Contains(bark.sent[0].Body, "#") {
			t.Fatalf("restart=%t: %v", restart, bark.sent)
		}
	}
}

func TestDeliveryMultiWindowRetry(t *testing.T) {
	setting := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
	r := newFlowRig(t, setting, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.five, b.week = 0, 0, 80, 0
	r.expect(0, 0)
	a.five, a.week, a.reset = 100, 100, a.reset.Add(7*24*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e1 five-hour 100", "recovery account ***e1 seven-day 100", "recovery total five-hour 90", "recovery total seven-day 50")
	if r.barkAttempts != 1 {
		t.Fatal(r.barkAttempts)
	}
	r.start(setting)
	r.barkDown = false
	r.expect(time.Minute, 0)
	got := r.expect(pollGap, 1)
	if !strings.Contains(got[0], "5h") || !strings.Contains(got[0], "7d") || !strings.Contains(got[0], "1/2") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryHotReloadTarget(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	b.five = 0
	r.c.add(pollGap)
	ctx := context.Background()
	r.e.pollKept(ctx)
	r.configure(strings.Replace(bothAvailability, `"BARK"`, `"BARK/second"`, 1))
	r.e.processTotals(ctx, r.e.config(), r.c.t)
	if len(r.pushed) != 1 || !strings.HasPrefix(r.pushed[0], "second/") || !strings.Contains(r.pushed[0], "#e2") {
		t.Fatal(r.pushed)
	}
}

func TestDeliveryTwoWindowsWhileAvailable(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a := r.accounts[0]
	a.five, a.week = 0, 0
	r.expect(0, 0)
	a.five, a.week, a.reset = 100, 100, a.reset.Add(7*24*time.Hour)
	got := r.expect(pollGap, 1, "recovery account ***e1 five-hour 100", "recovery account ***e1 seven-day 100", "recovery total five-hour 95", "recovery total seven-day 95")
	if !strings.Contains(got[0], "5h") || !strings.Contains(got[0], "7d") {
		t.Fatal(got)
	}
}

func TestDeliveryIndependentModelRestrictions(t *testing.T) {
	for _, subset := range []bool{true, false} {
		users := []string{"e1", "e2"}
		if subset {
			users = append(users, "e3")
		}
		r := newFlowRig(t, bothAvailability, users...)
		a, b := r.accounts[0], r.accounts[1]
		a.fable, b.fable = new(70.), new(70.)
		if subset {
			a.five = 0
			r.accounts[2].five = 0
		} else {
			*a.fable = 0
		}
		r.expect(0, 0)
		b.five = 0
		items, pushes := r.round(pollGap)
		if !strings.Contains(strings.Join(pushes, "\n"), "Fable · 全部账号不可用") || !strings.Contains(strings.Join(items, "\n"), "exhausted total availability 0") {
			t.Fatal(subset, items, pushes)
		}
	}
}

func TestDeliveryHotReloadDisabledOrStale(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		r := newFlowRig(t, bothAvailability, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.week = 0
		r.expect(0, 0)
		b.five = 0
		r.c.add(pollGap)
		ctx := context.Background()
		r.e.pollKept(ctx)
		if disabled {
			r.configure(strings.Replace(bothAvailability, `"BARK"`, `""`, 1))
		} else {
			r.c.add(5 * time.Hour)
		}
		r.e.processTotals(ctx, r.e.config(), r.c.t)
		if len(r.pushed) > 0 {
			t.Fatal(disabled, r.pushed)
		}
	}
}

func TestDeliveryCrossWindowWebhook(t *testing.T) {
	for _, scopes := range []string{`["total"]`, `["account","total"]`} {
		settings := strings.Replace(bothAvailability, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
		settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":`+scopes+`,"types":["recovery"]},"mcp":`, 1)
		r := newFlowRig(t, settings, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five, a.week, b.week = 77, 0, 58
		r.expect(0, 0)
		b.five = 0
		r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
		a.week, a.weekReset = 100, a.reset.Add(10*24*time.Hour)
		hooks := 2
		if strings.Contains(scopes, "account") {
			hooks++
		}
		got := r.expect(pollGap, hooks+1, "recovery account ***e1 seven-day 100", "recovery total seven-day 79", "recovery total availability 50")
		merged := strings.Join(got, "\n")
		if strings.Count(merged, "hook ") != hooks || !strings.Contains(merged, "当前可用账号：1/2") || !strings.Contains(merged, "79%") || !strings.Contains(merged, "#e1") {
			t.Fatal(got)
		}
		var account, totals int
		for _, ev := range eventsOf(r.e, "notify") {
			if ev.Params["notify_kind"] != notify.KindRecovery {
				continue
			}
			if ev.Group == "" {
				totals++
				continue
			}
			if !strings.Contains(ev.Group, "claude/1") || ev.Params["windows"] != quota.WindowSevenDay || !strings.Contains(ev.Params["title"], "#e1") {
				t.Fatal(ev)
			}
			account++
		}
		if account != 1 || totals != 2 {
			t.Fatalf("account %d, totals %d", account, totals)
		}
	}
}

func TestDeliveryKnownReturnWithUnreadPeer(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	b.five = 0
	r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	a.failed = true

	b.five, b.reset = 100, b.reset.Add(5*time.Hour)
	got := r.expect(pollGap, 1, "recovery account ***e2 five-hour 100", "recovery total availability 50")
	if !strings.Contains(got[0], "已确认可用账号 1/2") {
		t.Fatal(got)
	}
	b.five = 0
	r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0")
}

func TestDeliveryAlwaysAvailableRetry(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
	for _, tc := range []struct {
		name, scopes                          string
		restart, skipRead, again, disableWeek bool
	}{
		{name: "restart", restart: true}, {name: "between polls", skipRead: true}, {name: "failure twice", restart: true, again: true},
		{name: "total only", restart: true, scopes: `["total"]`}, {name: "account only", restart: true, scopes: `["account"]`},
		{name: "off", restart: true, scopes: `[]`}, {name: "weekly off", restart: true, disableWeek: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.five, a.week, b.five, b.week = 0, 0, 80, 58
			r.expect(0, 0)
			a.five, a.week, a.reset = 100, 100, a.reset.Add(7*24*time.Hour)
			r.barkDown = true
			r.expect(2*time.Minute, 0, "recovery account ***e1 five-hour 100", "recovery account ***e1 seven-day 100", "recovery total five-hour 90", "recovery total seven-day 79")
			saved := r.e.state.Availability["claude:main"].Batches
			if r.barkAttempts != 1 || len(saved) != 1 || len(saved[0].Account) != 2 || len(saved[0].Totals) != 2 {
				t.Fatalf("attempts %d batches %+v", r.barkAttempts, saved)
			}
			next := settings
			if tc.scopes != "" {
				next = strings.Replace(next, `["account","total"]`, tc.scopes, 1)
			}
			if tc.disableWeek {
				next = strings.Replace(next, `"seven_day":"all"`, `"seven_day":"off"`, 1)
			}
			if tc.restart {
				r.start(next)
			}
			r.barkDown = false
			r.expect(2*time.Minute, 0)
			if tc.scopes == `["account"]` {
				r.expect(2*time.Minute, 0)
			}
			if tc.skipRead {
				r.c.add(4 * time.Minute)
				r.e.processTotals(context.Background(), r.e.config(), r.c.t)
				if r.barkAttempts != 1 {
					t.Fatal(r.pushed)
				}
			}
			if tc.again {
				r.barkDown = true
				r.expect(4*time.Minute, 0)
				r.start(next)
				r.barkDown = false
			}
			if tc.scopes == `[]` {
				r.expect(4*time.Minute, 0)
				return
			}
			got := r.expect(6*time.Minute, 1)
			if !strings.Contains(got[0], "5h") || strings.Contains(got[0], "7d") == tc.disableWeek || !strings.Contains(got[0], "2/2") || strings.Contains(got[0], "#e1") == (tc.scopes == `["total"]`) {
				t.Fatal(got)
			}
			if tc.scopes == `["total"]` && (!strings.Contains(got[0], "79%") || !strings.Contains(got[0], "90%")) {
				t.Fatal(got)
			}
			if len(r.e.state.Availability["claude:main"].Batches) > 0 {
				t.Fatal("stale batch")
			}
			r.expect(pollGap, 0)
		})
	}
}

func TestDeliveryConcurrentAccountsRetry(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2", "e3")
	a, b := r.accounts[0], r.accounts[1]
	a.five, b.week = 0, 0
	r.expect(0, 0)
	a.five, b.week, a.reset, b.weekReset = 100, 100, a.reset.Add(5*time.Hour), b.reset.Add(10*24*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e1 five-hour 100", "recovery account ***e2 seven-day 100", "recovery total five-hour 93.33", "recovery total seven-day 93.33")
	if len(r.e.state.Availability["claude:main"].Batches) != 2 {
		t.Fatal("independent retries overwritten")
	}
	r.start(settings)
	r.barkDown = false
	r.expect(time.Minute, 0)
	got := r.expect(pollGap, 2)
	for _, msg := range got {
		if !strings.Contains(msg, "#") || strings.Contains(msg, "#e1") != strings.Contains(msg, "5h") || strings.Contains(msg, "#e2") != strings.Contains(msg, "7d") {
			t.Fatal(got)
		}
	}
	r.expect(pollGap, 0)
}

func TestDeliverySameSecondWake(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	settings = strings.Replace(settings, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
	settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["total"],"types":["recovery"]},"mcp":`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.five, b.week = 77, 0, 80, 58
	r.expect(0, 0)
	b.five = 0
	r.expect(2*time.Minute, 1, "exhausted total availability 0")
	a.week, a.weekReset = 100, a.reset.Add(10*24*time.Hour)
	r.barkDown, r.hookDown = true, true
	r.expect(2*time.Minute, 0, "recovery total seven-day 79", "recovery total availability 50")
	r.barkDown, r.hookDown = false, false
	r.e.processTotals(context.Background(), r.e.config(), r.c.t)
	if r.barkAttempts != 2 || r.hookAttempts != 2 {
		t.Fatalf("same second repeated: Bark %d webhook %d", r.barkAttempts, r.hookAttempts)
	}
	r.start(settings)
	r.expect(6*time.Minute, 3)
	r.expect(pollGap, 0)
}

func TestDeliveryPartialTotalOutage(t *testing.T) {
	for _, fail := range []bool{false, true} {
		r := newTotalRig(t, "a", "b", "c")
		a, b, c := r.use["a"], r.use["b"], r.use["c"]
		a.noFive, a.week, b.five = true, 0, 0
		cfg := r.e.config()
		cfg.NotificationChannels.Bark.Scopes = []string{"account", "total"}
		cfg.NotificationChannels.Bark.Types = []string{"exhausted", "recovery"}
		bark := &delayedBark{clock: r.c}
		hook := &fakeSender{}
		var inbox []notify.Item
		attach := func() {
			r.e.alerts.Sender = &notify.Fanout{Batch: &notify.BarkBatch{Now: r.c.now, Language: func() string { return "zh" }}, Channels: []notify.Channel{{Name: "Bark", Sender: bark, Filter: &cfg.NotificationChannels.Bark}}}
			f := r.e.alerts.Sender.(*notify.Fanout)
			f.Inbox = &notify.Inbox{Filter: &cfg.NotificationChannels.Bark, Put: func(items []notify.Item) error { inbox = append(inbox, items...); return nil }}
			if !fail {
				f.Channels = append(f.Channels, notify.Channel{Name: "Webhook", Sender: hook, Filter: &cfg.NotificationChannels.Bark})
			}
		}
		attach()
		r.round(0)
		bark.fail = fail
		c.five = 0
		r.round(pollGap)
		if fail {
			r.restart()
			attach()
			bark.fail = false
			r.round(6 * time.Minute)
		} else if len(hook.sent) != 3 {
			t.Fatal(hook.sent)
		}
		if len(inbox) != 3 || inbox[1].Window != quota.WindowFiveHour || inbox[2].Window != notify.AvailabilityWindow {
			t.Fatal(inbox)
		}
		if len(bark.sent) != 1 || !strings.Contains(bark.sent[0].Title, "全部账号不可用") {
			t.Errorf("fail=%v: %v", fail, bark.sent)
		}
		c.five, c.reset = 100, c.reset.Add(5*time.Hour)
		r.round(pollGap)
		if len(inbox) != 6 || inbox[4].Window != quota.WindowFiveHour || inbox[5].Window != notify.AvailabilityWindow || *inbox[5].AvailableAccounts != 1 {
			t.Fatal(inbox)
		}
		if len(bark.sent) != 2 || !strings.Contains(bark.sent[1].Body, "1/3") {
			t.Errorf("return %v", bark.sent)
		}
	}
}

func TestDeliveryBackSurvivesWeightedCancellation(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	r := newFlowRig(t, settings, "e1", "e2", "e3")
	for _, a := range r.accounts {
		a.five = 0
	}
	r.expect(0, 0)
	b := r.accounts[1]
	b.five, b.reset = 100, b.reset.Add(5*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery total five-hour 33.33")
	for range 6 {
		r.expect(5*time.Minute, 0)
	}
	r.start(settings)
	b.five = 14
	r.barkDown = false
	got := r.expect(5*time.Minute, 1)
	if !strings.Contains(got[0], "1/3") || !strings.Contains(got[0], "恢复可用") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryBackCancellationProgress(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	for _, tc := range []struct {
		name       string
		age        time.Duration
		after      float64
		inbox, off bool
	}{
		{"inbox only", 35 * time.Minute, 14, true, false}, {"expired", 65 * time.Minute, 14, false, false}, {"disabled", 35 * time.Minute, 14, false, true}, {"blocked again", 35 * time.Minute, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFlowRig(t, settings, "e1", "e2", "e3")
			for _, a := range r.accounts {
				a.five = 0
			}
			r.expect(0, 0)
			b := r.accounts[1]
			b.five, b.reset = 100, b.reset.Add(5*time.Hour)
			r.barkDown = !tc.inbox
			if tc.inbox {
				r.e.alerts.Sender.(*notify.Fanout).Inbox.Put = func([]notify.Item) error { return errors.New("disk full") }
				r.expect(pollGap, 1)
			} else {
				r.expect(pollGap, 0, "recovery total five-hour 33.33")
			}
			next := settings
			if tc.off {
				next = strings.Replace(next, `"timezone"`, `"recovery_notify":{"five_hour":"off","seven_day":"off"},"timezone"`, 1)
			}
			r.start(next)
			b.five = tc.after
			r.barkDown = false
			if tc.inbox {
				r.expect(tc.age, 0, "recovery total availability 33.33")
			} else if tc.after == 0 {
				r.expect(tc.age, 1, "exhausted total five-hour 0")
			} else {
				r.expect(tc.age, 0)
			}
			r.expect(pollGap, 0)
		})
	}
}

func TestDeliveryJointNonzeroReturn(t *testing.T) {
	for _, tc := range []struct {
		af, aw, bf, bw float64
		all            bool
	}{{5, 0, 0, 58, false}, {5, 0, 80, 0, false}, {0, 5, 0, 80, false}, {20, 0, 80, 0, true}} {
		settings := bothAvailability
		if tc.all {
			settings = strings.Replace(settings, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
		}
		for _, retry := range []bool{false, true} {
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.five, a.week, b.five, b.week = tc.af, tc.aw, tc.bf, tc.bw
			r.expect(0, 0)
			a.five, a.week, a.reset = 100, 100, a.reset.Add(7*24*time.Hour)
			r.barkDown = retry
			_, got := r.round(pollGap)
			if r.barkAttempts != 1 {
				t.Fatal(r.barkAttempts)
			}
			if retry {
				r.start(settings)
				r.barkDown = false
				r.expect(time.Minute, 0)
				got = r.expect(pollGap, 1)
			}
			if len(got) != 1 || !strings.Contains(got[0], "5h") || !strings.Contains(got[0], "7d") || !strings.Contains(got[0], "1/2") {
				t.Errorf("%v: %v", tc, got)
			}
		}
	}
}

func TestDeliveryWebhookCompletesAccountWhileWaiting(t *testing.T) {
	for _, kind := range []string{"exhausted", "recovery"} {
		r := newFlowRig(t, bothAvailability, "e1", "e2")
		a, b := r.accounts[0], r.accounts[1]
		a.five = 0
		if kind == "recovery" {
			b.five = 0
		}
		r.expect(0, 0)
		if kind == "recovery" {
			b.five, b.reset = 100, b.reset.Add(5*time.Hour)
		} else {
			b.five = 0
		}
		failInbox := func() {
			r.e.alerts.Sender.(*notify.Fanout).Inbox.Put = func([]notify.Item) error { return errors.New("disk full") }
		}
		r.barkDown = true
		failInbox()
		r.expect(pollGap, 0)
		settings := strings.Replace(bothAvailability, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
		settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["account"],"types":["exhausted","recovery"]},"mcp":`, 1)
		r.start(settings)
		failInbox()
		r.barkDown = false
		got := r.expect(time.Minute, 1)
		if !strings.HasPrefix(got[0], "hook ") {
			t.Fatal(got)
		}
		got = r.expect(pollGap, 1)
		if strings.Contains(got[0], "#") || strings.HasPrefix(got[0], "hook ") {
			t.Fatal(got)
		}
		r.expect(pollGap, 0)
	}
}

func TestDeliveryNewOutageDuringRecoveryRetry(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, b.five = 0, 0
	r.expect(0, 0)
	a.five, b.five, a.reset, b.reset = 100, 100, a.reset.Add(5*time.Hour), b.reset.Add(5*time.Hour)
	r.barkDown = true
	r.round(pollGap)
	saved := r.e.state.Availability["claude:main"].Batches
	if len(saved) != 1 {
		t.Fatal(saved)
	}
	pin := "e1"
	if strings.Contains(saved[0].Group, "claude/1") {
		a.five = 0
	} else {
		pin = "e2"
		b.five = 0
	}
	r.barkDown = false
	r.start(bothAvailability)
	_, got := r.round(time.Minute)
	if !strings.Contains(strings.Join(got, "\n"), "#"+pin+" · 5h 额度耗尽") {
		t.Fatal(got)
	}
}

func TestDeliveryPartialTotalSelection(t *testing.T) {
	for _, available := range []bool{false, true} {
		r := newTotalRig(t, "a", "b", "c")
		a, b, c := r.use["a"], r.use["b"], r.use["c"]
		a.noFive, b.five = true, 0
		if !available {
			a.week = 0
		}
		cfg := r.e.config()
		cfg.NotificationChannels.Bark.Scopes = []string{"total"}
		cfg.NotificationChannels.Bark.Types = []string{"exhausted", "recovery"}
		r.e.alerts.Sender = &notify.Fanout{Batch: &notify.BarkBatch{Now: r.c.now, Language: func() string { return "zh" }}, Channels: []notify.Channel{{Name: "Bark", Sender: r.sender, Filter: &cfg.NotificationChannels.Bark}}}
		r.round(0)
		c.five = 0
		r.round(pollGap)
		if len(r.sender.sent) != 1 || strings.Contains(r.sender.sent[0].Title, "全部账号不可用") == available || strings.Contains(r.sender.sent[0].Body, "#") {
			t.Fatal(r.sender.sent)
		}
		c.five, c.reset = 100, c.reset.Add(5*time.Hour)
		r.round(pollGap)
		if len(r.sender.sent) != 1 || strings.Contains(r.sender.sent[0].Title, "#") || strings.Contains(r.sender.sent[0].Body, "#") {
			t.Fatal(r.sender.sent)
		}
	}
}

func TestDeliveryResetDrift(t *testing.T) {
	for _, kind := range []string{"exhausted", "recovery"} {
		for _, offset := range []time.Duration{-time.Second, time.Second, 59 * time.Second} {
			t.Run(kind+"/"+offset.String(), func(t *testing.T) {
				r := newFlowRig(t, bothAvailability, "e1", "e2")
				a, b := r.accounts[0], r.accounts[1]
				a.five = 0
				if kind == "recovery" {
					b.five = 0
				}
				r.expect(0, 0)
				if kind == "recovery" {
					b.five, b.reset = 100, b.reset.Add(5*time.Hour)
				} else {
					b.five = 0
				}
				r.barkDown = true
				r.round(pollGap)
				if r.barkAttempts != 1 {
					t.Fatal(r.barkAttempts)
				}
				r.start(bothAvailability)
				r.barkDown = false
				b.reset = b.reset.Add(offset)
				r.expect(time.Minute, 0)
				got := r.expect(pollGap, 1)
				if !strings.Contains(got[0], "#e2") {
					t.Fatal(got)
				}
				r.expect(pollGap, 0)
			})
		}
	}
}

func TestDeliveryCarrierUnread(t *testing.T) {
	for _, tc := range []struct {
		name        string
		both, inbox bool
	}{{"push", false, false}, {"inbox", false, true}, {"merged", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			settings := bothAvailability
			if !tc.both {
				settings = strings.ReplaceAll(settings, `["account","total"]`, `["total"]`)
			}
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.five, b.five = 0, 0
			r.expect(0, 0)
			b.five, b.reset = 100, b.reset.Add(5*time.Hour)
			const total = "recovery total five-hour 50"
			if tc.inbox {
				r.e.alerts.Sender.(*notify.Fanout).Inbox.Put = func([]notify.Item) error { return errors.New("disk full") }
				r.expect(pollGap, 1)
			} else {
				r.barkDown = true
				want := []string{total}
				if tc.both {
					want = append(want, "recovery account ***e2 five-hour 100")
				}
				r.expect(pollGap, 0, want...)
			}
			if n := r.e.state.Availability["claude:main"].Pending; n == nil || n.Carrier == "" {
				t.Fatal(n)
			}
			if tc.inbox {
				r.e.applyRuntimeConfig(r.e.config())
			}
			r.barkDown = false
			a.failed = true
			if tc.inbox {
				r.expect(6*time.Minute, 0, "recovery total availability 50")
			} else {
				got := r.expect(6*time.Minute, 1)
				if strings.Contains(got[0], "#e2") != tc.both || !strings.Contains(got[0], "已确认可用账号 1/2") {
					t.Fatal(got)
				}
			}
			r.start(settings)
			a.failed = false
			r.expect(pollGap, 0)
			r.expect(pollGap, 0)
		})
	}
}

func TestDeliveryRetryAcrossPoolTransition(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"seven_day":"all"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.week = 0
	r.expect(0, 0)
	a.week, a.weekReset = 100, a.reset.Add(10*24*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e1 seven-day 100", "recovery total seven-day 95")
	r.barkDown = false
	a.five, b.five = 0, 0
	got := r.expect(time.Minute, 2, "exhausted account ***e1 five-hour 0", "exhausted account ***e2 five-hour 0", "exhausted total five-hour 0")
	if strings.Contains(strings.Join(got, "\n"), "7d") {
		t.Fatal(got)
	}
	r.start(settings)
	got = r.expect(pollGap, 1)
	if !strings.Contains(got[0], "#e1") || !strings.Contains(got[0], "仍无可用账号") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryCarrierHandoffBetweenPolls(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2", "e3")
	for _, a := range r.accounts {
		a.five = 0
	}
	r.expect(0, 0)
	a := r.accounts[0]
	a.five, a.reset = 100, a.reset.Add(5*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e1 five-hour 100", "recovery total five-hour 33.33")
	r.barkDown = false
	a.five = 14
	r.expect(4*time.Minute, 0)
	r.c.add(2 * time.Minute)
	r.e.processTotals(context.Background(), r.e.config(), r.c.t)
	r.e.saveState()
	if r.barkAttempts != 1 {
		t.Fatal(r.pushed)
	}
	r.start(bothAvailability)
	got := r.expect(4*time.Minute, 1)
	if !strings.Contains(got[0], "#e1") || !strings.Contains(got[0], "14%") || !strings.Contains(got[0], "1/3") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryCarrierLongUnread(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	r := newFlowRig(t, settings, "e1", "e2", "e3")
	for _, a := range r.accounts {
		a.five = 0
	}
	r.expect(0, 0)
	a := r.accounts[0]
	a.five, a.reset = 100, a.reset.Add(5*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery total five-hour 33.33")
	r.barkDown = false
	r.accounts[1].failed = true
	got := r.expect(6*time.Minute, 1)
	if !strings.Contains(got[0], "已确认可用账号 1/3") {
		t.Fatal(got)
	}
	for range 13 {
		r.expect(6*time.Minute, 0)
	}
	r.accounts[1].failed = false
	r.expect(pollGap, 0)
}

func TestDeliveryNewCycleDuringBackoff(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["exhausted","recovery"]`, `["exhausted"]`)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five = 0
	b.reset = r.c.t.Add(pollGap + 30*time.Second)
	b.weekReset = b.reset.Add(72 * time.Hour)
	r.expect(0, 0)
	r.barkDown = true
	b.five = 0
	r.expect(pollGap, 0, "exhausted account ***e2 five-hour 0", "exhausted total five-hour 0")
	r.barkDown = false
	b.reset = b.reset.Add(5 * time.Hour)
	got := r.expect(time.Minute, 1, "exhausted account ***e2 five-hour 0")
	if !strings.Contains(got[0], "#e2") || strings.Contains(got[0], "全部账号不可用") {
		t.Fatal(got)
	}
	got = r.expect(pollGap, 1)
	if !strings.Contains(got[0], "全部账号不可用") || strings.Contains(got[0], "#e2") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliveryCarrierRetryAfterHandoff(t *testing.T) {
	r := newFlowRig(t, bothAvailability, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, b.five = 0, 0
	r.expect(0, 0)
	b.five, b.reset = 100, b.reset.Add(5*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e2 five-hour 100", "recovery total five-hour 50")
	a.failed = true
	r.expect(6*time.Minute, 0)
	if r.barkAttempts != 2 {
		t.Fatal(r.barkAttempts)
	}
	r.start(bothAvailability)
	r.barkDown = false
	a.failed = false
	r.expect(time.Minute, 0)
	got := r.expect(pollGap, 1)
	if !strings.Contains(got[0], "#e2") || !strings.Contains(got[0], "1/2") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliverySharedReturnHandoff(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		five, week           float64
		totalOnly, failAgain bool
	}{
		{"both", 0, 0, false, false},
		{"totals", 0, 0, true, false},
		{"five carrier", 0, 90, true, false},
		{"week carrier", 90, 0, false, false},
		{"retry", 0, 0, false, true},
		{"retry totals", 90, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
			if tc.totalOnly {
				settings = strings.Replace(settings, `["account","total"]`, `["total"]`, 1)
			}
			r := newFlowRig(t, settings, "e1", "e2")
			a, b := r.accounts[0], r.accounts[1]
			a.five, a.week, b.five, b.week = tc.five, tc.week, 0, 0
			r.expect(0, 0)
			b.five, b.week, b.reset = 100, 100, b.reset.Add(7*24*time.Hour)
			r.barkDown = true
			five, week := "50", "50"
			if tc.five > 0 {
				five = "95"
			}
			if tc.week > 0 {
				week = "95"
			}
			r.expect(pollGap, 0, "recovery account ***e2 five-hour 100", "recovery account ***e2 seven-day 100", "recovery total five-hour "+five, "recovery total seven-day "+week)
			if r.barkAttempts != 1 {
				t.Fatal(r.barkAttempts)
			}
			a.failed = true
			r.barkDown = tc.failAgain
			if tc.failAgain {
				r.expect(6*time.Minute, 0)
				if r.barkAttempts != 2 {
					t.Fatal(r.barkAttempts)
				}
				r.start(settings)
				a.failed = false
				r.barkDown = false
				r.expect(time.Minute, 0)
				r.expect(pollGap, 1)
			} else {
				got := r.expect(6*time.Minute, 1)
				if !strings.Contains(got[0], "已确认可用账号 1/2") || strings.Contains(got[0], "#e2") == tc.totalOnly {
					t.Fatal(got)
				}
			}
			r.start(settings)
			a.failed = false
			r.expect(pollGap, 0)
			r.expect(pollGap, 0)
		})
	}
}

func TestDeliverySharedReturnInbox(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.five, b.week = 0, 0, 0, 0
	r.expect(0, 0)
	b.five, b.week, b.reset = 100, 100, b.reset.Add(7*24*time.Hour)
	r.barkDown = true
	inbox := r.e.alerts.Sender.(*notify.Fanout).Inbox
	put := inbox.Put
	inbox.Put = func(items []notify.Item) error {
		if items[0].Window == quota.WindowSevenDay {
			return errors.New("disk full")
		}
		return put(items)
	}
	r.expect(pollGap, 0, "recovery total five-hour 50")
	a.failed = true
	r.barkDown = false
	r.expect(6*time.Minute, 1)
	r.start(settings)
	a.failed = false
	r.expect(pollGap, 0, "recovery total seven-day 50")
	r.expect(pollGap, 0)
}

func TestDeliveryIndependentRiseAtHandoff(t *testing.T) {
	settings := strings.Replace(bothAvailability, `"timezone"`, `"recovery_notify":{"five_hour":"all","seven_day":"all"},"timezone"`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, b.five, b.week = 0, 0, 20
	r.expect(0, 0)
	b.five, b.week, b.reset = 100, 100, b.reset.Add(7*24*time.Hour)
	r.barkDown = true
	r.expect(pollGap, 0, "recovery account ***e2 five-hour 100", "recovery account ***e2 seven-day 100", "recovery total five-hour 50", "recovery total seven-day 95")
	a.failed = true
	r.barkDown = false
	r.expect(6*time.Minute, 1)
	r.start(settings)
	a.failed = false
	got := r.expect(pollGap, 1)
	if !strings.Contains(got[0], "7d 合计已恢复至 95%") {
		t.Fatal(got)
	}
	r.expect(pollGap, 0)
}

func TestDeliverySharedReturnWebhook(t *testing.T) {
	settings := strings.ReplaceAll(bothAvailability, `["account","total"]`, `["total"]`)
	settings = strings.Replace(settings, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
	settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["total"],"types":["recovery"]},"mcp":`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.five, b.week = 0, 0, 0, 0
	r.expect(0, 0)
	b.five, b.week, b.reset = 100, 100, b.reset.Add(7*24*time.Hour)
	r.barkDown, r.hookDown = true, true
	r.expect(pollGap, 0, "recovery total five-hour 50", "recovery total seven-day 50")
	if r.hookAttempts != 2 || r.barkAttempts != 1 {
		t.Fatal(r.hookAttempts, r.barkAttempts)
	}
	// Webhook accepted only the pool record. The failed Bark request cannot
	// complete the other window's push on the strength of that webhook.
	a.failed = true
	r.hookDown = false
	got := r.expect(6*time.Minute, 1)
	if !strings.HasPrefix(got[0], "hook ") || !strings.Contains(got[0], "已确认可用账号") {
		t.Fatal(got)
	}
	r.start(settings)
	a.failed = false
	r.barkDown = false
	r.expect(time.Minute, 0)
	got = r.expect(pollGap, 2)
	if !strings.Contains(strings.Join(got, "\n"), "7d 已恢复到 50%") || r.hookAttempts != 4 || r.barkAttempts != 3 {
		t.Fatal(got, r.hookAttempts, r.barkAttempts)
	}
	r.expect(pollGap, 0)
}
