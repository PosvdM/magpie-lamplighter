package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func channelEngine(t *testing.T, yaml string) *Engine {
	t.Helper()
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	e := New(Options{Host: &fakeHost{}, Version: "test", Now: c.now})
	e.Configure(cfg, nil)
	e.applyRuntimeConfig(cfg)
	return e
}

func TestTestNotifyReportsEachChannel(t *testing.T) {
	bark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":200}`))
	}))
	defer bark.Close()
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":19024,"msg":"Key Words Not Found"}`))
	}))
	defer hook.Close()

	e := channelEngine(t, "bark_url: "+bark.URL+"/key\nwebhook:\n  url: "+hook.URL+"\n")
	results, err := e.testNotify(context.Background())
	if err != nil || len(results) != 2 {
		t.Fatalf("results %+v, err %v", results, err)
	}
	if !results[0].OK || results[0].Channel != "Bark" {
		t.Fatalf("bark %+v", results[0])
	}
	// Without success_json a 200 counts, and the page is told so.
	if w := results[1]; !w.OK || !w.Unchecked || !strings.Contains(w.Response, "19024") {
		t.Fatalf("webhook %+v", w)
	}

	e = channelEngine(t, "bark_url: "+bark.URL+"/key\nwebhook:\n  url: "+hook.URL+"\n  success_json:\n    code: 0\n")
	results, _ = e.testNotify(context.Background())
	if w := results[1]; w.OK || w.Unchecked || !strings.Contains(w.Error, "Key Words Not Found") {
		t.Fatalf("webhook with success_json %+v", w)
	}
}

func TestInvalidWebhookIsReported(t *testing.T) {
	e := channelEngine(t, "webhook:\n  url: https://example.com/\n  body: '{{nope}}'\n")
	if status := e.Status(); !strings.Contains(status.NotifyError, "{{nope}}") {
		t.Fatalf("notify_error %q", status.NotifyError)
	}
	results, err := e.testNotify(context.Background())
	if err != nil || len(results) != 1 || results[0].OK || results[0].Channel != "Webhook" {
		t.Fatalf("results %+v, err %v", results, err)
	}

	fixed, _ := config.Parse([]byte("webhook:\n  url: https://example.com/\n  body: '{{text}}'\n"))
	if sameRuntimeConfig(fixed, e.config()) {
		t.Fatal("a webhook change must rebuild the channels")
	}
	e.Configure(fixed, nil)
	e.applyRuntimeConfig(fixed)
	if status := e.Status(); status.NotifyError != "" {
		t.Fatalf("notify_error stays after the fix: %q", status.NotifyError)
	}
}

func TestTestNotifyWithoutChannels(t *testing.T) {
	e := channelEngine(t, "")
	if _, err := e.testNotify(context.Background()); !errors.Is(err, notify.ErrNotConfigured) {
		t.Fatalf("err %v", err)
	}
}

func TestInvalidWebhookFailsAlertsUnlessBarkWorks(t *testing.T) {
	msg := notify.Message{Title: "t", Body: "b"}
	e := channelEngine(t, "webhook:\n  url: https://example.com/\n  body: '{{nope}}'\n")
	if err := e.alerts.Sender.Send(context.Background(), msg); err == nil || errors.Is(err, notify.ErrNotConfigured) {
		t.Fatalf("an invalid webhook alone must fail, not turn notifications off: %v", err)
	}

	bark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"code":200}`))
	}))
	defer bark.Close()
	e = channelEngine(t, "bark_url: "+bark.URL+"/key\nwebhook:\n  url: https://example.com/\n  body: '{{nope}}'\n")
	if err := e.alerts.Sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Bark delivers next to an invalid webhook: %v", err)
	}
}

func TestReminderHoursChangeTheRuntimeConfig(t *testing.T) {
	a, b := config.Default(), config.Default()
	if !sameRuntimeConfig(a, b) {
		t.Fatal("equal configs must compare the same")
	}
	b.ResetReminderHours.SevenDay = []float64{24, 10}
	if sameRuntimeConfig(a, b) {
		t.Fatal("a reset_reminder_hours change must apply to the alerts")
	}
}

// The items of an alert carry the masked account name the MCP tools use,
// and the name of the group without the account.
func TestAlertItemsNameTheAccountMasked(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, sender := newTestEngine(t, h, c)
	e.poll(context.Background(), e.config(), c.t, "", false)
	usage := h.http
	h.http = func(req httpRequest) httpResponse {
		resp := usage(req)
		if req.URL == providers.CodexUsageURL && req.Headers.Get("Authorization") == "Bearer t1" {
			resp.Body = []byte(strings.Replace(string(resp.Body), `"used_percent":40`, `"used_percent":95`, 1))
		}
		return resp
	}
	c.add(5 * time.Minute)
	e.poll(context.Background(), e.config(), c.t, "", false)
	// The 7-day windows also get their reminders, and totals have no account.
	var items []notify.Item
	for _, msg := range sender.sent {
		for _, item := range msg.Items {
			if item.Scope == config.ScopeAccount && item.Type != config.TypeReminder {
				items = append(items, item)
			}
		}
	}
	if len(items) != 1 {
		t.Fatalf("items %+v", items)
	}
	s := e.Status()
	want := ""
	for i, a := range s.Accounts {
		if a.AuthIndex == "1" {
			want = accountLabels(s.Accounts)[i]
		}
	}
	got := items[0]
	if got.Account != want || want == "" || strings.Contains(got.Account, "@") || strings.Contains(got.Account, "alice") {
		t.Fatalf("account %q, want %q", got.Account, want)
	}
	if got.Type != config.TypeCritical || got.Provider != "codex" || got.Group == "" || strings.Contains(got.Group, "#") || got.Window != "five-hour" || *got.RemainingPercent != 5 {
		t.Fatalf("item %+v", got)
	}
}

// Each channel gets its own selection, and the MCP inbox works without any
// push channel, with the push channels' events left out.
func TestChannelsApplyTheirSelection(t *testing.T) {
	titles := make(chan string, 10)
	bark := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		titles <- r.URL.Path
		w.Write([]byte(`{"code":200}`))
	}))
	defer bark.Close()
	total := func(kind string) notify.Message {
		return notify.Message{Kind: notify.KindQuota, Title: kind, Items: []notify.Item{{Type: kind, Scope: config.ScopeTotal, Provider: "codex", Group: "GPT", Window: "seven-day"}}}
	}
	e := channelEngine(t, "bark_url: "+bark.URL+"/key\nnotification_channels:\n  bark:\n    scopes: [total]\n    types: [low]\n")
	if err := e.alerts.Sender.Send(context.Background(), total("critical")); !errors.Is(err, notify.ErrFiltered) {
		t.Fatalf("not selected: %v", err)
	}
	if err := e.alerts.Sender.Send(context.Background(), total("low")); err != nil || len(titles) != 1 {
		t.Fatalf("selected: %v, %d requests", err, len(titles))
	}
	if e.alerts.Sender.(*notify.Fanout).Inbox != nil {
		t.Fatal("MCP notifications are off by default")
	}

	e = channelEngine(t, "notification_channels:\n  mcp:\n    enabled: true\n")
	fanout := e.alerts.Sender.(*notify.Fanout)
	if fanout.Inbox == nil {
		t.Fatal("no inbox")
	}
	put := fanout.Inbox.Put
	var items []notify.Item
	fanout.Inbox.Put = func(batch []notify.Item) error { items = append(items, batch...); return nil }
	sender := recordingSender{e: e, next: fanout}
	for _, kind := range []string{"low", "critical"} {
		if err := sender.Send(context.Background(), total(kind)); !errors.Is(err, notify.ErrNotConfigured) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if len(items) != 1 || items[0].Type != "critical" || len(eventsOf(e, "notify"))+len(eventsOf(e, "notify_failed")) != 0 {
		t.Fatalf("items %+v, events %+v", items, e.Status().Events)
	}

	// Turned off while the loop still runs with the old config.
	off := e.config()
	off.NotificationChannels.MCP.Enabled = false
	if sameRuntimeConfig(off, e.config()) {
		t.Fatal("the selection is part of the channels")
	}
	e.Configure(off, nil)
	if err := put(items); err != nil {
		t.Fatalf("items after the switch was turned off are dropped: %v", err)
	}
}

// The reading of a kept quota that changes only what is done of a
// notification must still save state.json.
func TestAlertBaselineSeesDeliveryProgress(t *testing.T) {
	g := &store.GroupState{Windows: map[string]*store.WindowState{"w": {
		Undelivered:          map[string]store.Delivery{"low": {Pushed: true}},
		UndeliveredReminders: map[string]store.TotalReminderDelivery{"24": {Reset: "2026-10-04T12:00:00Z", Delivery: store.Delivery{Pushed: true}}},
	}}}
	before := alertBaseline(g)
	delete(g.Windows["w"].UndeliveredReminders, "24")
	if reflect.DeepEqual(before, g) {
		t.Fatal("the progress of a reminder changed unseen")
	}
	before = alertBaseline(g)
	delete(g.Windows["w"].Undelivered, "low")
	if reflect.DeepEqual(before, g) {
		t.Fatal("the progress of an alert changed unseen")
	}
}
