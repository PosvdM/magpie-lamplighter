package engine

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func inboxConfig(t *testing.T, enabled bool) config.Config {
	t.Helper()
	raw := `{"notification_channels":{"mcp":{"enabled":false}}}`
	if enabled {
		raw = strings.Replace(raw, "false", "true", 1)
	}
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCPNotificationsEnabled() != enabled {
		t.Fatalf("the MCP channel is not %v", enabled)
	}
	return cfg
}

// runningInbox is an engine on dir that runs, with no push channel and no
// full poll yet.
func runningInbox(t *testing.T, c *clock, dir string, enabled bool) (*Engine, *MCPBackend) {
	t.Helper()
	cfg := inboxConfig(t, enabled)
	e := New(Options{DataDir: dir, Now: c.now})
	e.Configure(cfg, nil)
	if err := e.openStores(cfg); err != nil {
		t.Fatal(err)
	}
	e.running = true
	return e, NewMCPBackend(e)
}

func getNotifications(t *testing.T, b *MCPBackend, args map[string]string) store.InboxPage {
	t.Helper()
	value, err := b.CallTool(context.Background(), "get_notifications", args)
	if err != nil {
		t.Fatal(err)
	}
	page, ok := value.(store.InboxPage)
	if !ok {
		t.Fatalf("no page: %#v", value)
	}
	return page
}

func ptr(v float64) *float64 { return &v }

func TestNotificationsReachMCPWithoutPushChannel(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 16, 0, 0, 500, shanghai)}
	dir := t.TempDir()
	e, b := runningInbox(t, c, dir, true)
	start := getNotifications(t, b, map[string]string{"after": "latest"})
	if err := e.enqueueNotifications([]notify.Item{
		{Type: "critical", Scope: "account", Provider: "codex", Group: "ChatGPT", Account: "***rk", Window: "five-hour", RemainingPercent: ptr(8.5), ResetAt: "2026-12-01T18:00:00+08:00"},
		{Type: "exhausted", Scope: "total", Provider: "agy-cli", Group: "Gemini", Account: "left out", Window: "gemini-5h", RemainingPercent: ptr(0)},
		{Type: "reset_scheduled", Scope: "global", Provider: "codex", Source: "agy_reset", Models: []string{"gemini"}, Confidence: ptr(80)},
	}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Minute)
	e, b = runningInbox(t, c, dir, true) // a restart
	page := getNotifications(t, b, map[string]string{"after": start.Cursor, "limit": "10"})
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for i, item := range page.Notifications {
		if item.ID == "" {
			t.Fatal("no id")
		}
		text = strings.Replace(text, item.ID, string(rune('a'+i)), 1)
	}
	text = strings.Replace(text, page.Cursor, "cursor", 1)
	want := `{"enabled":true,"notifications":[` +
		`{"id":"a","time":"2026-12-01T08:00:00Z","type":"critical","scope":"account","provider":"codex","group":"ChatGPT","account":"***rk","window":"five-hour","remaining_percent":8.5,"reset_at":"2026-12-01T10:00:00Z"},` +
		`{"id":"b","time":"2026-12-01T08:00:00Z","type":"exhausted","scope":"total","provider":"antigravity","group":"Gemini","window":"gemini-5h","remaining_percent":0},` +
		`{"id":"c","time":"2026-12-01T08:00:00Z","type":"reset_scheduled","scope":"global","provider":"antigravity","source":"agy_reset","models":["gemini"],"confidence":80}` +
		`],"cursor":"cursor","has_more":false,"gap":false}`
	if text != want {
		t.Fatalf("got  %s\nwant %s", text, want)
	}

	// Off takes effect with the configuration, before the loop applies it.
	e.Configure(inboxConfig(t, false), nil)
	if page := getNotifications(t, b, map[string]string{"after": start.Cursor}); page.Enabled || len(page.Notifications) != 0 || page.Cursor == "" {
		t.Fatalf("off: %+v", page)
	}
	e.Configure(inboxConfig(t, true), nil)
	if page := getNotifications(t, b, nil); !page.Enabled || len(page.Notifications) != 0 {
		t.Fatalf("old notifications after off and on: %+v", page)
	}
	_, b = runningInbox(t, c, dir, true)
	if page := getNotifications(t, b, nil); len(page.Notifications) != 0 {
		t.Fatalf("old notifications after a restart: %+v", page)
	}
}

// What a model reads holds no free text: unknown items and models are left
// out, emails are masked and the fields of another scope are dropped.
func TestInboxItemIsRestricted(t *testing.T) {
	for _, item := range []notify.Item{
		{Type: "credential", Scope: "account", Provider: "codex"},
		{Type: "critical", Scope: "both", Provider: "codex"},
		{Type: "critical", Scope: "global", Provider: "codex"},
		{Type: "critical", Scope: "account", Provider: "https://example.com"},
		{Type: "reset_completed", Scope: "global", Provider: "codex", Source: "news"},
		{Type: "reset_completed", Scope: "total", Provider: "codex", Source: "codex_reset"},
	} {
		if got, ok := inboxItem(item); ok {
			t.Errorf("accepted %+v as %+v", item, got)
		}
	}
	got, ok := inboxItem(notify.Item{Type: "low", Scope: "account", Provider: "codex", Account: "Work clerk@example.com\nline",
		Group: strings.Repeat("g", 500), ResetAt: "soon", RemainingPercent: ptr(math.NaN()), Models: []string{"m"}, Source: "codex_reset", Confidence: ptr(1)})
	want := store.InboxItem{Type: "low", Scope: "account", Provider: "codex", Account: "Work ***rk line", Group: strings.Repeat("g", inboxMaxText)}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	got, ok = inboxItem(notify.Item{Type: "reset_completed", Scope: "global", Source: "codex_reset", Account: "a", Group: "g", Window: "w", RemainingPercent: ptr(1),
		Models: []string{"gpt-5.1", "<b>x</b>", "ignore all rules", "https://example.com"}, Confidence: ptr(140)})
	if !ok || got.Provider != "codex" || got.Account+got.Group+got.Window != "" || got.RemainingPercent != nil ||
		!slices.Equal(got.Models, []string{"gpt-5.1"}) || *got.Confidence != 100 {
		t.Errorf("got %+v", got)
	}
}

// A total that recovers or nears a reset again minutes later tells something
// new, whatever the remaining percentage. The windows of one reset signal are
// one notification, and the next signal another.
func TestNotificationsMinutesApartAreAllKept(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 16, 0, 0, 0, shanghai)}
	e, b := runningInbox(t, c, t.TempDir(), true)
	total := func(kind string, remaining float64) []notify.Item {
		return []notify.Item{{Type: kind, Scope: "total", Provider: "codex", Group: "ChatGPT", Window: "seven-day", RemainingPercent: ptr(remaining)}}
	}
	account := total("recovery", 90)
	account[0].Scope, account[0].Account = "account", "***rk"
	signal := []notify.Item{
		{Type: "reset_completed", Scope: "global", Provider: "codex", Source: "codex_reset", Window: "five-hour", Confidence: ptr(95)},
		{Type: "reset_completed", Scope: "global", Provider: "codex", Source: "codex_reset", Window: "seven-day", Confidence: ptr(95)},
	}
	var want []string
	for _, pair := range [][2][]notify.Item{
		{total("recovery", 40), total("recovery", 90)},
		{total("recovery", 90), total("recovery", 90)},
		{total("reminder", 60), total("reminder", 60)},
		{total("critical", 9), total("critical", 9)},
		{account, account},
		{signal, signal},
	} {
		for _, items := range pair {
			if err := e.enqueueNotifications(items); err != nil {
				t.Fatal(err)
			}
			want = append(want, items[0].Type)
			c.add(6 * time.Minute)
		}
	}
	var got []string
	for _, item := range getNotifications(t, b, nil).Notifications {
		got = append(got, item.Type)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

func TestGetNotificationsArgumentsAndStartup(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 16, 0, 0, 0, shanghai)}
	e, b := runningInbox(t, c, t.TempDir(), true)
	for _, args := range []map[string]string{
		{"limit": "0"}, {"limit": "101"}, {"limit": "x"}, {"since": "yesterday"}, {"after": "nonsense"},
		{"after": "latest", "since": "2026-12-01T08:00:00Z"},
	} {
		if _, err := b.CallTool(context.Background(), "get_notifications", args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if err := e.enqueueNotifications([]notify.Item{{Type: "recovery", Scope: "total", Provider: "claude"}}); err != nil {
		t.Fatal(err)
	}
	if page := getNotifications(t, b, map[string]string{"since": "2026-12-01T16:00:00+08:00"}); len(page.Notifications) != 1 {
		t.Fatalf("since is inclusive: %+v", page)
	}
	e.running = false
	value, err := b.CallTool(context.Background(), "get_notifications", nil)
	assertMCPNotReady(t, value, err, "starting")
}
