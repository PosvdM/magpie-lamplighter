package providers

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

func decode(t *testing.T, raw string) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var out map[string]any
	if err := decoder.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestParseCodexUsageClassifiesWindowsByLength(t *testing.T) {
	now := time.Date(2026, 10, 3, 16, 0, 0, 0, time.UTC)
	payload := decode(t, `{"rate_limit":{
		"primary_window":{"used_percent":93,"limit_window_seconds":604800,"reset_at":1791139696},
		"secondary_window":{"used_percent":0,"limit_window_seconds":18000,"reset_after_seconds":18000}}}`)
	groups, err := ParseCodexUsage(payload, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Key != "codex:main" || groups[0].SourceLabel != "GPT" {
		t.Fatalf("unexpected groups %+v", groups)
	}
	w := groups[0].Windows
	if w[0].ID != quota.WindowFiveHour || w[0].Remaining != 100 || !w[0].Reset.Equal(now.Add(5*time.Hour)) {
		t.Fatalf("five-hour window %+v", w[0])
	}
	if w[1].ID != quota.WindowSevenDay || w[1].Remaining != 7 || w[1].Reset.Unix() != 1791139696 {
		t.Fatalf("seven-day window %+v", w[1])
	}
}

func TestParsePassiveCodexHeaders(t *testing.T) {
	now := time.Unix(1791046436, 0)
	header := http.Header{
		"X-Codex-Primary-Used-Percent":          {"0"},
		"X-Codex-Primary-Reset-At":              {"1791064435"},
		"X-Codex-Primary-Window-Minutes":        {"300"},
		"X-Codex-Secondary-Used-Percent":        {"93"},
		"X-Codex-Secondary-Reset-After-Seconds": {"93262"},
		"X-Codex-Secondary-Window-Minutes":      {"10080"},
	}
	groups := codex.Headers(header, now)
	if len(groups) != 1 || len(groups[0].Windows) != 2 {
		t.Fatalf("unexpected %+v", groups)
	}
	group := groups[0]
	if group.Windows[0].ID != quota.WindowFiveHour || group.Windows[0].Reset.Unix() != 1791064435 {
		t.Fatalf("5h %+v", group.Windows[0])
	}
	if group.Windows[1].ID != quota.WindowSevenDay || group.Windows[1].Remaining != 7 || group.Windows[1].Reset.Unix() != now.Unix()+93262 {
		t.Fatalf("7d %+v", group.Windows[1])
	}
}

func TestParsePassiveIgnoresUnrelatedHeaders(t *testing.T) {
	if groups := codex.Headers(http.Header{"Content-Type": {"application/json"}}, time.Now()); len(groups) > 0 {
		t.Fatal("headers without quota fields must be ignored")
	}
	if antigravity.Headers != nil || claude.Headers != nil {
		t.Fatal("antigravity and claude have no passive quota in headers")
	}
}

func TestClampPercentDropsFloatNoise(t *testing.T) {
	for in, want := range map[float64]float64{100 - 0.8*100: 20, 100 - 0.78*100: 22, 99.99985: 99.99985, -1: 0, 101: 100} {
		if got := clampPercent(in); got != want {
			t.Fatalf("clampPercent(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestTriggerPromptIsStrict(t *testing.T) {
	const want = "Reply with only OK. Do not think, do not use tools, do not do anything else."
	if TriggerPrompt != want {
		t.Fatalf("trigger prompt = %q, want %q", TriggerPrompt, want)
	}
}

func TestRequestUsesMinimalBodies(t *testing.T) {
	for _, p := range All() {
		if p.Ignition == nil {
			continue
		}
		entry, raw, err := Request(p, "m")
		if err != nil || entry != p.Ignition.Protocol {
			t.Fatalf("%s: %s %v", p.ID, entry, err)
		}
		var body map[string]any
		json.Unmarshal(raw, &body)
		if body["model"] != "m" || !strings.Contains(string(raw), "Reply with only OK.") {
			t.Fatalf("%s body %s", p.ID, raw)
		}
		if body["stream"] != true {
			t.Fatalf("%s must request streaming", p.ID)
		}
		for _, key := range []string{"max_tokens", "max_output_tokens", "max_completion_tokens", "maxOutputTokens", "max_new_tokens"} {
			if _, exists := body[key]; exists {
				t.Fatalf("%s contains output limit %s", p.ID, key)
			}
		}
		if strings.Contains(string(raw), `"tools":[{`) {
			t.Fatalf("%s must not declare tools", p.ID)
		}
	}
	for id, entry := range map[string]string{"codex": "openai-response", "claude": "claude", "antigravity": "openai"} {
		if got := Lookup(id).Ignition.Protocol; got != entry {
			t.Fatalf("%s protocol %s, want %s", id, got, entry)
		}
	}
}

func TestParseCodexUsageKeepsAWeeklyOnlyPlanWithoutFiveHours(t *testing.T) {
	// A ChatGPT Pro response from the Management Center tests: one weekly
	// window as the primary window.
	payload := decode(t, `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,
		"primary_window":{"used_percent":1,"limit_window_seconds":604800,"reset_after_seconds":601888,"reset_at":1785902974},
		"secondary_window":null}}`)
	groups, err := ParseCodexUsage(payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := groups[0].Windows
	if len(w) != 1 || w[0].ID != quota.WindowSevenDay || w[0].Remaining != 99 || quota.Kind(w[0]) != quota.KindSevenDay {
		t.Fatalf("windows %+v", w)
	}
}

func TestParseCodexUsageKeepsOtherLengthsApart(t *testing.T) {
	payload := decode(t, `{"rate_limit":{
		"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":1791139696},
		"secondary_window":{"used_percent":40,"limit_window_seconds":2592000,"reset_at":1793139696}}}`)
	groups, err := ParseCodexUsage(payload, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	w := groups[0].Windows
	if len(w) != 2 || w[0].ID != quota.WindowFiveHour || w[1].ID != "window-30d" || w[1].Label != "30d" || quota.Kind(w[1]) != "" {
		t.Fatalf("windows %+v", w)
	}
	header := http.Header{
		"X-Codex-Primary-Used-Percent":     {"10"},
		"X-Codex-Primary-Window-Minutes":   {"43200"},
		"X-Codex-Secondary-Used-Percent":   {"5"},
		"X-Codex-Secondary-Window-Minutes": {"300"},
	}
	passive := codex.Headers(header, time.Now())
	if len(passive) != 1 || len(passive[0].Windows) != 2 || passive[0].Windows[0].ID != "window-30d" || passive[0].Windows[1].ID != quota.WindowFiveHour {
		t.Fatalf("passive %+v", passive)
	}
}

type recordingDoer struct {
	body string
	req  quota.Request
}

func (d *recordingDoer) Do(_ context.Context, _ string, req quota.Request) (quota.Response, error) {
	d.req = req
	return quota.Response{Status: 200, Body: []byte(d.body)}, nil
}

type statusDoer struct {
	status int
	body   string
}

func (d statusDoer) Do(context.Context, string, quota.Request) (quota.Response, error) {
	return quota.Response{Status: d.status, Body: []byte(d.body)}, nil
}

// A 401 keeps its response, which can name a disabled account, and still
// matches quota.ErrUnauthorized.
func TestUnauthorizedKeepsTheResponse(t *testing.T) {
	body := `{"error":{"message":"Your OpenAI account has been deactivated.","type":"invalid_request_error","code":"account_deactivated"}}`
	_, err := Fetch(context.Background(), Lookup("codex"), statusDoer{401, body}, Credential{AccessToken: "tok"}, time.Now())
	var httpErr *quota.HTTPError
	if !errors.Is(err, quota.ErrUnauthorized) || !errors.As(err, &httpErr) || httpErr.Status != 401 || httpErr.Body != body {
		t.Fatalf("err %v", err)
	}
	long := strings.Repeat("x", 2*maxErrorBodyLength)
	_, err = Fetch(context.Background(), Lookup("codex"), statusDoer{401, long}, Credential{AccessToken: "tok"}, time.Now())
	if !errors.As(err, &httpErr) || len(httpErr.Body) != maxErrorBodyLength {
		t.Fatalf("body of %d bytes", len(httpErr.Body))
	}
	if _, err = Fetch(context.Background(), Lookup("codex"), statusDoer{403, body}, Credential{AccessToken: "tok"}, time.Now()); errors.Is(err, quota.ErrUnauthorized) {
		t.Fatal("403 matched ErrUnauthorized")
	}
}

// Claude quota comes only from Magpie: Claude has no Fetch and no Headers,
// and Fetch refuses it without sending anything.
func TestClaudeQuotaComesOnlyFromMagpie(t *testing.T) {
	p := Lookup("claude")
	if p.Fetch != nil || !p.Kept || p.Headers != nil || p.Ignition == nil {
		t.Fatalf("claude: Fetch %v, Kept %v, Headers %v", p.Fetch != nil, p.Kept, p.Headers != nil)
	}
	if Lookup("codex").Kept {
		t.Fatal("Codex is not read from Magpie alone")
	}
	doer := &recordingDoer{body: "{}"}
	if _, err := Fetch(context.Background(), p, doer, Credential{AccessToken: "tok"}, time.Now()); err == nil || doer.req.URL != "" {
		t.Fatalf("Fetch of Claude: %v, sent %q", err, doer.req.URL)
	}
}

// Antigravity accounts reach Lamplighter under the agy-cli plugin's
// provider id.
func TestLookupAgyCLI(t *testing.T) {
	for _, name := range []string{"agy-cli", "AGY_CLI", "antigravity"} {
		if p := Lookup(name); p == nil || p.ID != "antigravity" {
			t.Fatalf("Lookup(%q) = %v, want antigravity", name, p)
		}
	}
}

// Antigravity's quota comes only from Magpie, read only when asked, and
// Lamplighter sends Google nothing: Antigravity has no Fetch, Fetch
// refuses it without sending anything, and its quota groups keep the keys
// of the history. Only the withdrawn antigravity plugin is withheld.
func TestAntigravityQuotaIsKept(t *testing.T) {
	p := Lookup("agy-cli")
	if p.Fetch != nil || !p.Kept || !p.ReadWhenAsked || Lookup("codex").Fetch == nil || Lookup("claude").ReadWhenAsked {
		t.Fatal("Antigravity has no quota query, and its kept quota is read only when asked")
	}
	doer := &recordingDoer{body: "{}"}
	if _, err := Fetch(context.Background(), p, doer, Credential{AccessToken: "tok"}, time.Now()); err == nil || doer.req.URL != "" {
		t.Fatalf("Fetch of Antigravity: %v, sent %q", err, doer.req.URL)
	}
	for _, id := range []string{"antigravity", " Antigravity "} {
		if !UsageWithheld(id) {
			t.Errorf("%q: Magpie withholds its usage", id)
		}
	}
	for _, id := range []string{"codex", "claude", "", "agy", "agy-cli", "agy-tui"} {
		if UsageWithheld(id) {
			t.Errorf("%q: Magpie reads its usage", id)
		}
	}
	want := []quota.RawGroup{
		{Key: "antigravity:gemini-models", SourceLabel: "Gemini"},
		{Key: "antigravity:claude-and-gpt-models", SourceLabel: "Claude / GPT"},
	}
	if !reflect.DeepEqual(p.Groups, want) {
		t.Fatalf("groups %+v, want %+v", p.Groups, want)
	}
	// Each pool maps to one of the groups, with the window IDs of the
	// history; another pool is unknown.
	for pool, key := range map[string]string{"Gemini": want[0].Key, " claude  &  GPT ": want[1].Key} {
		g, ok := AntigravityPoolOf(pool)
		if !ok || g.Key != key {
			t.Errorf("pool %q: %+v %v, want %s", pool, g, ok, key)
		}
	}
	if g, _ := AntigravityPoolOf("Claude & GPT"); g.FiveHour != "3p-5h" || g.Weekly != "3p-weekly" || g.SourceLabel != "Claude / GPT" {
		t.Errorf("Claude & GPT: %+v", g)
	}
	if g, _ := AntigravityPoolOf("Gemini"); g.FiveHour != "gemini-5h" || g.Weekly != "gemini-weekly" {
		t.Errorf("Gemini: %+v", g)
	}
	for _, pool := range []string{"", "Gemini 4 Argon", "Claude and GPT"} {
		if _, ok := AntigravityPoolOf(pool); ok {
			t.Errorf("pool %q is unknown", pool)
		}
	}
}

// NaN and infinite numbers are no reading: a header with one is skipped,
// and nothing NaN reaches a window, which state.json could not store.
func TestNonFiniteNumbersAreNoReading(t *testing.T) {
	for _, v := range []any{"NaN", "nan", "Inf", "-Inf", "+Infinity", math.NaN(), math.Inf(1)} {
		if f, ok := floatValue(v); ok {
			t.Errorf("floatValue(%v) = %v, true", v, f)
		}
	}
	header := http.Header{
		"X-Codex-Primary-Used-Percent":   {"NaN"},
		"X-Codex-Primary-Window-Minutes": {"300"},
	}
	if groups := codex.Headers(header, time.Now()); len(groups) != 0 {
		t.Fatalf("NaN header read as %+v", groups)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := clampPercent(v); math.IsNaN(got) || got < 0 || got > 100 {
			t.Errorf("clampPercent(%v) = %v", v, got)
		}
	}
}

// An error body cut at maxErrorBodyLength ends on a whole character.
func TestErrorBodyCutsWholeCharacters(t *testing.T) {
	body := strings.Repeat("a", maxErrorBodyLength-1) + "账号已停用"
	doer := doerFunc(func(context.Context, string, quota.Request) (quota.Response, error) {
		return quota.Response{Status: 403, Body: []byte(body)}, nil
	})
	_, err := send(context.Background(), doer, Credential{}, quota.Request{})
	var httpErr *quota.HTTPError
	if !errors.As(err, &httpErr) || !utf8.ValidString(httpErr.Body) || len(httpErr.Body) != maxErrorBodyLength-1 {
		t.Fatalf("%v", err)
	}
}

type doerFunc func(context.Context, string, quota.Request) (quota.Response, error)

func (f doerFunc) Do(ctx context.Context, proxy string, req quota.Request) (quota.Response, error) {
	return f(ctx, proxy, req)
}

// Only the windows of one Claude model are limited by another group, also if
// another provider had groups of the same names.
func TestLimitingGroup(t *testing.T) {
	for _, tc := range [][3]string{
		{"claude", "claude:seven-day-opus", "claude:main"},
		{"claude", "claude:seven-day-sonnet", "claude:main"},
		{"claude", FableGroupKey, "claude:main"},
		{"claude", "claude:main", ""},
		{"claude", "claude:other", ""},
		{"codex", "codex:main", ""},
		{"codex", FableGroupKey, ""},
		{"antigravity", "antigravity:gemini-models", ""},
	} {
		if got := LimitingGroup(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s %s: %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}
