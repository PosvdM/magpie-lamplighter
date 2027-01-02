package engine

import (
	"context"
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
		if r.e.state.Availability["codex:main"].Pair == nil {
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
	settings := strings.Replace(bothAvailability, `"bark_url"`, `"webhook":{"url":"BARK/hook {{label}}/{{title}}/{{body}}","method":"GET"},"bark_url"`, 1)
	settings = strings.Replace(settings, `"mcp":`, `"webhook":{"scopes":["total"],"types":["recovery"]},"mcp":`, 1)
	r := newFlowRig(t, settings, "e1", "e2")
	a, b := r.accounts[0], r.accounts[1]
	a.five, a.week, b.week = 77, 0, 58
	r.expect(0, 0)
	b.five = 0
	r.expect(pollGap, 1, "exhausted account ***e2 five-hour 0", "exhausted total availability 0")
	a.week, a.weekReset = 100, a.reset.Add(10*24*time.Hour)
	got := r.expect(pollGap, 3, "recovery account ***e1 seven-day 100", "recovery total seven-day 79", "recovery total availability 50")
	merged := strings.Join(got, "\n")
	if strings.Count(merged, "hook ") != 2 || !strings.Contains(merged, "当前可用账号：1/2") || !strings.Contains(merged, "79%") || !strings.Contains(merged, "#e1") {
		t.Fatal(got)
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
