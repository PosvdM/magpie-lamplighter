package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/engine"
	"github.com/PosvdM/magpie-lamplighter/internal/magpie"
)

// GET /api/status gives an agy-cli account whose usage agy refuses the
// limits Magpie keeps in limit-notices.json, the model and the time alone.
// They are gone with the file, are in no MCP answer, and no request but
// Magpie's lists is sent. The engine starts after its startup delay of
// about 5 seconds.
func TestStatusGivesLimitNotices(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var requests []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/magpie/accounts":
			fmt.Fprint(w, `{"data":[{"provider":"agy-cli","id":"x","pin":"agy-cli/x","kind":"account","label":"c@example.com","user":"c@example.com","plan":"Google AI Pro","on":true}]}`)
		case "GET /v1/magpie/quotas":
			fmt.Fprint(w, `{"data":[{"provider":"agy-cli","kind":"subscription","user":"c@example.com","windows":[],"error":"agy's usage command reports that this account is not eligible for Antigravity, while agy acp names a tier for it (Google AI Pro). magpie reads the quota only through agy's usage command"}]}`)
		case "GET /v1/models":
			fmt.Fprint(w, `{"data":[{"id":"agy-cli/gemini-4-neon","owned_by":"agy-cli"}]}`)
		default:
			http.Error(w, `{}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(gateway.Close)

	magpieDir, dir := t.TempDir(), t.TempDir()
	until := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	file, err := json.Marshal(map[string]any{"agy-cli@c@example.com/gemini-4-neon": map[string]any{
		"key": "agy-cli@c@example.com/gemini-4-neon", "why": "quota", "status": 429, "error": "upstream words", "model": "gemini-4-neon",
		"at": time.Now().Add(-time.Hour), "until": until, "agent": "plugin:agy-cli", "user": "c@example.com",
	}})
	if err != nil {
		t.Fatal(err)
	}
	notices := filepath.Join(magpieDir, "limit-notices.json")
	if err := os.WriteFile(notices, file, 0o600); err != nil {
		t.Fatal(err)
	}
	store, cfg, err := config.Open(filepath.Join(dir, config.FileName))
	if err != nil {
		t.Fatal(err)
	}
	cfg.CodexResetUpdates.Enabled, cfg.AgyResetUpdates.Enabled = false, false
	h := &magpie.Host{Addr: strings.TrimPrefix(gateway.URL, "http://"), ConfigDir: magpieDir}
	s := New(store, cfg, nil, engine.New(engine.Options{Host: h, Version: "test", DataDir: dir}), "test", testToken)
	t.Cleanup(s.Shutdown)
	s.Start()

	// groups are the limit notices of the account by group, as JSON, and
	// the account's error.
	groups := func() (map[string]string, string) {
		_, status := do(t, s.Handler(), http.MethodGet, "/api/status", "")
		out := map[string]string{}
		accounts, _ := status["accounts"].([]any)
		if len(accounts) != 1 {
			return out, ""
		}
		account := accounts[0].(map[string]any)
		for _, g := range account["groups"].([]any) {
			group := g.(map[string]any)
			if found, ok := group["limit_notices"]; ok {
				raw, _ := json.Marshal(found)
				out[group["source_label"].(string)] = string(raw)
			}
		}
		text, _ := account["error"].(string)
		return out, text
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, text := groups(); text != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the account was not read")
		}
		time.Sleep(50 * time.Millisecond)
	}
	got, _ := groups()
	want := `[{"model":"gemini-4-neon","until":"` + until.Format(time.RFC3339) + `"}]`
	if len(got) != 1 || got["Gemini"] != want {
		t.Fatalf("limit notices %v, want %s", got, want)
	}
	code, tool := do(t, s.Handler(), http.MethodPost, "/api/tools/list_quotas", "{}")
	if raw, _ := json.Marshal(tool); code != http.StatusOK || tool["result"] == nil || strings.Contains(string(raw), "gemini-4-neon") || strings.Contains(string(raw), "limit_notices") {
		t.Fatalf("list_quotas %d %s", code, raw)
	}
	if err := os.Remove(notices); err != nil {
		t.Fatal(err)
	}
	if got, text := groups(); len(got) != 0 || !strings.Contains(text, "not eligible") {
		t.Fatalf("without the file: %v, error %q", got, text)
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.ContainsFunc(requests, func(r string) bool { return !strings.HasPrefix(r, "GET ") }) {
		t.Fatalf("requests %v", requests)
	}
}
