package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNotificationChannelsInheritDefaults(t *testing.T) {
	want := DefaultNotificationChannels()
	for _, raw := range []string{`{}`, `{"notification_channels":{}}`, `{"notification_channels":null}`,
		`{"notification_channels":{"bark":{},"webhook":{"scopes":null},"mcp":{"types":null}}}`} {
		cfg, err := Parse([]byte(raw))
		if err != nil || !reflect.DeepEqual(cfg.NotificationChannels, want) || cfg.MCPNotificationsEnabled() {
			t.Fatalf("%s: %+v %v", raw, cfg.NotificationChannels, err)
		}
	}
	cfg, err := Parse([]byte(`{"mcp_enabled":true,"notification_channels":{"bark":{"scopes":[]},"webhook":{"types":["low"]},"mcp":{"enabled":true}}}`))
	c := cfg.NotificationChannels
	if err != nil || len(c.Bark.Scopes) != 0 || !reflect.DeepEqual(c.Bark.Types, want.Bark.Types) ||
		!reflect.DeepEqual(c.Webhook, NotificationChannel{Scopes: []string{"account"}, Types: []string{"low"}}) ||
		!cfg.MCPNotificationsEnabled() || !reflect.DeepEqual(c.MCP.NotificationChannel, want.MCP.NotificationChannel) {
		t.Fatalf("%+v %v", c, err)
	}
	if cfg, _ := Parse([]byte(`{"mcp_enabled":true}`)); cfg.MCPNotificationsEnabled() {
		t.Fatal("mcp_enabled must not turn the notifications on")
	}
	raw, _ := json.Marshal(c.MCP)
	if !strings.HasPrefix(string(raw), `{"enabled":true,"scopes":["total"],"types":[`) {
		t.Fatalf("mcp JSON %s", raw)
	}
}

func TestPatchChecksNotificationChannels(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	s, _, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	patch := func(value string) error {
		_, err := s.Patch(map[string]json.RawMessage{"notification_channels": json.RawMessage(value)})
		return err
	}
	// Keys this version does not know stay in the file.
	good := `{"future":{"x":1},"mcp":{"enabled":true,"scopes":["account","total"],"extra":2}}`
	if err := patch(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"bark":{"types":["secret-value"]}}`, `{"webhook":{"scopes":["global"]}}`, `{"mcp":{"scopes":["both"]}}`} {
		if err := patch(bad); !errors.Is(err, ErrNotificationChannels) || strings.Contains(err.Error(), "secret-value") {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if err := patch(`{"bark":{"types":"low"}}`); err == nil {
		t.Fatal("a list must be a list")
	}
	var saved struct {
		Channels map[string]map[string]any `json:"notification_channels"`
	}
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &saved); err != nil || saved.Channels["future"]["x"] != 1.0 || saved.Channels["mcp"]["extra"] != 2.0 {
		t.Fatalf("file %s, %v", data, err)
	}
}
