package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/engine"
	"github.com/PosvdM/magpie-lamplighter/internal/magpie"
)

// get_notifications answers the same through the tool route of Magpie's
// plugin host and through /mcp, from the same inbox and after a restart.
// Turning the channel off in the settings empties it for both.
func TestNotificationsThroughBothEntrances(t *testing.T) {
	dir, addr := t.TempDir(), freeAddr(t)
	now := time.Now().UTC().Truncate(time.Second)
	items := make([]string, 3)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":"n%d","time":%q,"type":"critical","scope":"total","provider":"codex","group":"GPT","window":"five-hour","remaining_percent":%d}`, i, now.Add(time.Duration(i-5)*time.Minute).Format(time.RFC3339), 9-i)
	}
	for name, content := range map[string]string{
		config.FileName:      fmt.Sprintf(`{"public_listen":%q,"mcp_enabled":true,"mcp_key":"llmcp_k","notification_channels":{"mcp":{"enabled":true}}}`, addr),
		"notifications.json": `{"stream":"s","dropped":0,"items":[` + strings.Join(items, ",") + `]}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file, cfg, err := config.Open(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	s := New(file, cfg, nil, engine.New(engine.Options{Host: &magpie.Host{}, Version: "test", DataDir: dir}), "test", testToken)
	t.Cleanup(s.Shutdown)
	s.Start()

	tool := func(args string) map[string]any {
		t.Helper()
		code, out := do(t, s.Handler(), http.MethodPost, "/api/tools/get_notifications", args)
		result, ok := out["result"].(map[string]any)
		if code != http.StatusOK || !ok {
			t.Fatalf("tool %s: %d %v", args, code, out)
		}
		return result
	}
	mcp := func(args string) map[string]any {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_notifications","arguments":`+args+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer llmcp_k")
		req.Header.Set("Content-Type", "application/json")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Result.IsError || len(out.Result.Content) != 1 {
			t.Fatalf("/mcp %s: %d %+v %v", args, resp.StatusCode, out, err)
		}
		var page map[string]any
		if err := json.Unmarshal([]byte(out.Result.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	ids := func(page map[string]any) string {
		var out []string
		for _, item := range page["notifications"].([]any) {
			out = append(out, item.(map[string]any)["id"].(string))
		}
		return strings.Join(out, " ")
	}

	// The background loop opens the inbox after its startup delay.
	deadline := time.Now().Add(20 * time.Second)
	for tool(`{}`)["ready"] == false {
		if time.Now().After(deadline) {
			t.Fatal("the inbox is not ready")
		}
		time.Sleep(50 * time.Millisecond)
	}
	first := tool(`{"since":"2020-01-01T00:00:00Z","limit":"2"}`)
	cursor := first["cursor"].(string)
	for _, tc := range []struct{ tool, mcp, ids string }{
		{`{}`, `{}`, "n0 n1 n2"},
		{`{"limit":"2"}`, `{"limit":2}`, "n1 n2"},
		{`{"since":"2020-01-01T00:00:00Z","limit":"2"}`, `{"since":"2020-01-01T00:00:00Z","limit":2}`, "n0 n1"},
		{`{"after":"` + cursor + `"}`, `{"after":"` + cursor + `"}`, "n2"},
		{`{"after":"latest"}`, `{"after":"latest"}`, ""},
	} {
		fromTool, fromMCP := tool(tc.tool), mcp(tc.mcp)
		if !reflect.DeepEqual(fromTool, fromMCP) || ids(fromTool) != tc.ids || fromTool["enabled"] != true {
			t.Errorf("%s: tool %v, /mcp %v", tc.tool, fromTool, fromMCP)
		}
	}
	if first["has_more"] != true {
		t.Errorf("has_more %v", first)
	}

	if code, _ := do(t, s.Handler(), http.MethodPatch, "/api/config", `{"notification_channels":{"mcp":{"enabled":true,"types":["news"]}}}`); code != http.StatusBadRequest {
		t.Errorf("an unknown type is saved: %d", code)
	}
	if code, out := do(t, s.Handler(), http.MethodPatch, "/api/config", `{"notification_channels":{"mcp":{"enabled":false}}}`); code != http.StatusOK {
		t.Fatalf("PATCH: %d %v", code, out)
	}
	for _, page := range []map[string]any{tool(`{"after":"` + cursor + `"}`), mcp(`{"after":"` + cursor + `"}`)} {
		if page["enabled"] != false || ids(page) != "" || page["cursor"] == "" {
			t.Errorf("off: %v", page)
		}
	}
}
