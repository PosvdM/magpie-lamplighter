package magpie

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// keptJSON is a GET /v1/magpie/quotas?kept=1 answer in the shape of
// provider.Quota (internal/provider/quotas.go), with the window names
// Magpie gives Codex (quotaDurationName), Claude (claudeKinds) and the
// pools of an agy-cli account (PooledWindows).
const keptJSON = `{"object":"list","data":[
 {"provider":"codex","name":"Codex","kind":"subscription","plan":"team","user":"A@example.com · Team","readAt":"2026-11-21T07:58:00Z","windows":[
   {"name":"5 hours","used":12.5,"remaining":87.5,"resetsAt":"2026-11-21T10:00:00Z"},
   {"name":"7 days","used":40,"remaining":60,"resetsAt":"2026-11-25T00:00:00Z"},
   {"name":"30 days","used":5,"remaining":95,"resetsAt":"2026-12-15T00:00:00Z"},
   {"name":"Allowance","used":1,"remaining":99},
   {"name":"Image generation","used":0,"remaining":100,"text":true,"lane":"images","display":"Unknown"}]},
 {"provider":"claude","name":"Claude Code","kind":"subscription","plan":"max","user":"b@example.com","asOf":"2026-11-21T07:30:00Z","readError":"usage endpoint answered 429","windows":[
   {"name":"5 hours","used":0,"remaining":100},
   {"name":"7 days","used":20,"remaining":80,"resetsAt":"2026-11-26T00:00:00Z"},
   {"name":"7 days · Opus","used":30,"remaining":70,"resetsAt":"2026-11-26T00:00:00Z"},
   {"name":"7 days · Fable","used":50,"remaining":50,"resetsAt":"2026-11-27T00:00:00Z"},
   {"name":"Extra usage","used":100,"remaining":0,"text":true,"display":"In use"}]},
 {"provider":"agy-cli","name":"Antigravity","kind":"subscription","user":"c@example.com","readAt":"2026-11-21T07:58:00Z","windows":[
   {"name":"Gemini · 5 hours","used":10,"remaining":90,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini"}]},
 {"provider":"codex","name":"Codex","kind":"subscription","user":"a@example.com · Team","from":"office","readAt":"2026-11-21T07:58:00Z","windows":[
   {"name":"5 hours","used":99,"remaining":1,"resetsAt":"2026-11-21T10:00:00Z"}]},
 {"provider":"claude","name":"Claude Code","kind":"subscription","user":"nobody@example.com","readAt":"2026-11-21T07:58:00Z","windows":[
   {"name":"7 days","used":1,"remaining":99,"resetsAt":"2026-11-26T00:00:00Z"}]},
 {"provider":"deepseek","name":"DeepSeek","kind":"balance","balance":"¥10","windows":[]}]}`

// accountsOnJSON is accountsJSON with every account switched on.
var accountsOnJSON = strings.ReplaceAll(accountsJSON, `"on":false`, `"on":true`)

func TestKeptQuotas(t *testing.T) {
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": accountsOnJSON,
		"GET /v1/magpie/quotas":   keptJSON,
	})
	got, err := h.KeptQuotas(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }
	want := []host.KeptQuota{
		{Pin: "codex/1a2b3c4d5e6f7a8b", ReadAt: at("2026-11-21T07:58:00Z"), Plan: "team", Groups: []quota.RawGroup{{Key: "codex:main", SourceLabel: "GPT", Windows: []quota.Window{
			{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 87.5, Reset: at("2026-11-21T10:00:00Z"), Period: quota.FiveHours},
			{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: 60, Reset: at("2026-11-25T00:00:00Z"), Period: quota.SevenDays},
			{ID: "window-30d", Label: "30d", Remaining: 95, Reset: at("2026-12-15T00:00:00Z"), Period: 30 * 24 * time.Hour},
		}}}},
		{Pin: "claude/0f0e0d0c0b0a0908", ReadAt: at("2026-11-21T07:30:00Z"), Plan: "max", Unreadable: true, Reason: "usage endpoint answered 429", Groups: []quota.RawGroup{
			{Key: "claude:main", SourceLabel: "Claude", Windows: []quota.Window{
				// A Claude window with no reset and nothing used is full.
				{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Remaining: 100, Period: quota.FiveHours},
				{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Remaining: 80, Reset: at("2026-11-26T00:00:00Z"), Period: quota.SevenDays},
			}},
			{Key: "claude:seven-day-opus", SourceLabel: "Claude", Windows: []quota.Window{
				{ID: "seven-day-opus", Label: "7 Day Opus", Remaining: 70, Reset: at("2026-11-26T00:00:00Z"), Period: quota.SevenDays},
			}},
			{Key: providers.FableGroupKey, SourceLabel: "Fable", Windows: []quota.Window{
				{ID: quota.WindowFable, Label: quota.LabelFable, Remaining: 50, Reset: at("2026-11-27T00:00:00Z"), Period: quota.SevenDays},
			}},
		}},
		{Pin: "agy-cli/ffeeddccbbaa9988", ReadAt: at("2026-11-21T07:58:00Z"), Groups: []quota.RawGroup{
			{Key: "antigravity:gemini-models", SourceLabel: "Gemini", Windows: []quota.Window{
				{ID: "gemini-5h", Label: quota.LabelFiveHour, Remaining: 90, Reset: at("2026-11-21T10:00:00Z"), Period: quota.FiveHours},
			}},
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kept quotas:\n got %+v\nwant %+v", got, want)
	}
}

// The kept groups update the same windows as the readings of earlier
// versions, kept in the history: the Claude usage API and response headers,
// and the Codex usage API. Their keys, IDs and labels are the same.
func TestKeptMatchesHeadersAndFetch(t *testing.T) {
	reset := "2026-11-26T00:00:00Z"
	r, _ := time.Parse(time.RFC3339, reset)
	used := func(v float64) *float64 { return &v }
	kept, err := keptClaude([]keptWindow{
		{Name: "5 hours", Used: used(10), ResetsAt: &r},
		{Name: "7 days", Used: used(20), ResetsAt: &r},
		{Name: "7 days · Opus", Used: used(30), ResetsAt: &r},
		{Name: "7 days · Fable", Used: used(50), ResetsAt: &r},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"claude:main|Claude",
		quota.WindowFiveHour + "|" + quota.LabelFiveHour + "|5h0m0s|90|" + reset,
		quota.WindowSevenDay + "|" + quota.LabelSevenDay + "|168h0m0s|80|" + reset,
		"claude:seven-day-opus|Claude", "seven-day-opus|7 Day Opus|168h0m0s|70|" + reset,
		providers.FableGroupKey + "|Fable", quota.WindowFable + "|" + quota.LabelFable + "|168h0m0s|50|" + reset,
	}
	if !reflect.DeepEqual(shape(kept), want) {
		t.Fatalf("Claude kept %v, want %v", shape(kept), want)
	}
	fetched, err := providers.ParseCodexUsage(map[string]any{"rate_limit": map[string]any{
		"primary_window":   map[string]any{"used_percent": 10.0, "limit_window_seconds": 18000.0, "reset_at": float64(r.Unix())},
		"secondary_window": map[string]any{"used_percent": 20.0, "limit_window_seconds": 2592000.0, "reset_at": float64(r.Unix())},
	}}, r)
	if err != nil {
		t.Fatal(err)
	}
	kept, err = keptCodex([]keptWindow{{Name: "5 hours", Used: used(10), ResetsAt: &r}, {Name: "30 days", Used: used(20), ResetsAt: &r}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(shape(kept), shape(fetched)) {
		t.Fatalf("Codex kept %v, fetched %v", shape(kept), shape(fetched))
	}
}

// A Claude window with no reset and nothing used, as Magpie shows one that
// has not started or whose cycle has renewed since the reading, is full
// with no reset; a Codex window of that shape is left out.
func TestKeptIdleWindows(t *testing.T) {
	zero := 0.0
	idle := []keptWindow{{Name: "5 hours", Used: &zero}, {Name: "7 days", Used: &zero}}
	groups, err := keptClaude(idle)
	if err != nil || len(groups) != 1 || len(groups[0].Windows) != 2 {
		t.Fatalf("claude %+v, %v", groups, err)
	}
	for _, w := range groups[0].Windows {
		if w.Remaining != 100 || !w.Reset.IsZero() {
			t.Fatalf("claude window %+v", w)
		}
	}
	if groups, err := keptCodex(idle); err != nil || len(groups) != 0 {
		t.Fatalf("codex %+v, %v", groups, err)
	}
}

func TestClaudeKeptResetMarker(t *testing.T) {
	reset := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	zero := 0.0
	groups, err := keptClaude([]keptWindow{{Name: "5 hours", Used: &zero, NotReadSince: &reset}})
	if err != nil || len(groups) != 1 || len(groups[0].Windows) != 1 {
		t.Fatalf("Claude groups %+v, %v", groups, err)
	}
	if w := groups[0].Windows[0]; !w.Elapsed.Equal(reset) || w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("elapsed window: %+v", w)
	}
}

// keptOf carries the card's plan, and tells a card whose last reading
// failed or was put off.
func TestKeptOfPlanAndUnreadable(t *testing.T) {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	used := 10.0
	card := keptQuota{Provider: "claude", Kind: "subscription", User: "b@example.com", Plan: " ultra ", ReadAt: &at,
		Windows: []keptWindow{{Name: "7 days", Used: &used, ResetsAt: &at}}}
	k, ok, err := keptOf(card, "claude/x", at)
	if !ok || err != nil || k.Plan != "ultra" || k.Unreadable || k.Reason != "" {
		t.Fatalf("%+v, %v, %v", k, ok, err)
	}
	// A failed reading is Unreadable with its reason, whether or not an
	// earlier reading stands in.
	for _, tc := range []struct {
		change func(*keptQuota)
		reason string
	}{
		{func(q *keptQuota) { q.ReadAt, q.AsOf, q.ReadError = nil, &at, "429" }, "429"},
		{func(q *keptQuota) { q.Error = "signed out of b@example.com" }, "signed out of ***b"},
	} {
		q := card
		tc.change(&q)
		if k, ok, _ := keptOf(q, "claude/x", at); !ok || !k.Unreadable || k.Reason != tc.reason || len(k.Groups) != 1 {
			t.Fatalf("%+v: %+v", q, k)
		}
	}
	// A reading put off is no failure: a saved Claude account Magpie reads
	// only when its card is refreshed.
	for _, change := range []func(*keptQuota){
		func(q *keptQuota) { q.ReadAt, q.AsOf, q.ReadDeferred = nil, &at, true },
		func(q *keptQuota) {
			q.ReadAt, q.AsOf, q.ReadError = nil, &at, "not read yet: refresh this account's card"
		},
	} {
		q := card
		change(&q)
		if k, ok, _ := keptOf(q, "claude/x", at); !ok || k.Unreadable || len(k.Groups) != 1 {
			t.Fatalf("%+v: %+v", q, k)
		}
	}
	// A card that says the reading failed without one standing in, as for
	// an account whose sign-in Claude refused, is Unreadable without
	// groups; one with a reading time and no window Lamplighter reads too.
	// Without a failure, such a card is none, unless it is a Claude card
	// with a reading time.
	for _, q := range []keptQuota{
		{Provider: "claude", Kind: "subscription", Plan: "max", Error: "OAuth token revoked"},
		{Provider: "claude", Kind: "subscription", Plan: "max", ReadAt: &at, ReadError: "OAuth token revoked"},
		{Provider: "codex", Kind: "subscription", Plan: "max", Error: "OAuth token revoked"},
	} {
		k, ok, err := keptOf(q, "claude/x", at)
		if !ok || err != nil || !k.Unreadable || k.Reason != "OAuth token revoked" || len(k.Groups) != 0 || !k.ReadAt.IsZero() || k.Plan != "max" {
			t.Fatalf("%+v: %+v, %v, %v", q, k, ok, err)
		}
	}
	for _, q := range []keptQuota{
		{Provider: "claude", Kind: "subscription"},
		{Provider: "codex", Kind: "subscription", ReadAt: &at},
		{Provider: "claude", Kind: "subscription", Error: "not read yet: magpie reads Claude's usage by running Claude Code's /usage"},
		{Provider: "agy-tui", Kind: "subscription", ReadAt: &at, Windows: []keptWindow{{Name: "Gemini · 5 hours", Pool: "Gemini", Used: &used}}},
		{Provider: "antigravity", Kind: "subscription", Error: "signed out"},
	} {
		if k, ok, err := keptOf(q, "claude/x", at); ok || err != nil {
			t.Fatalf("%+v: %+v, %v", q, k, err)
		}
	}
	// A Claude card read without a failure, none of whose windows
	// Lamplighter reads, is a reading without groups: the account has none
	// of the windows it had.
	for _, q := range []keptQuota{
		{Provider: "claude", Kind: "subscription", Plan: "max", ReadAt: &at},
		{Provider: "claude", Kind: "subscription", Plan: "max", ReadAt: &at, Windows: []keptWindow{{Name: "7 days · haiku", Used: &used, ResetsAt: &at}}},
		{Provider: "claude", Kind: "subscription", Plan: "max", ReadAt: &at, ReadDeferred: true, ReadError: "deferred", Windows: []keptWindow{{Name: "Extra usage", Used: &used, Text: true}}},
	} {
		k, ok, err := keptOf(q, "claude/x", at)
		if !ok || err != nil || k.Unreadable || len(k.Groups) != 0 || !k.ReadAt.Equal(at) || k.Plan != "max" {
			t.Fatalf("%+v: %+v, %v, %v", q, k, ok, err)
		}
	}
}

// shape lists each group's key and source label, and each window's ID,
// label, period and remaining quota.
func shape(groups []quota.RawGroup) []string {
	var out []string
	for _, g := range groups {
		out = append(out, g.Key+"|"+g.SourceLabel)
		for _, w := range g.Windows {
			out = append(out, w.ID+"|"+w.Label+"|"+w.Period.String()+"|"+strconv.FormatFloat(w.Remaining, 'f', -1, 64)+"|"+w.Reset.UTC().Format(time.RFC3339))
		}
	}
	return out
}

func TestKeptQuotasFormat(t *testing.T) {
	for _, body := range []string{
		`{"object":"list"}`,
		`{"data":{}}`,
	} {
		_, h := newGateway(t, map[string]string{
			"GET /v1/magpie/accounts": accountsJSON,
			"GET /v1/magpie/quotas":   body,
		})
		if _, err := h.KeptQuotas(context.Background()); !errors.Is(err, host.ErrFormat) {
			t.Errorf("%s: err = %v, want ErrFormat", body, err)
		}
	}
}

// A card that does not convert is logged once and left out; the other
// cards still come, the Codex and Claude readings that stand in for
// expired tokens included.
func TestKeptQuotasSkipsABadCard(t *testing.T) {
	const cards = `{"data":[
 {"provider":"agy-cli","kind":"subscription","user":"c@example.com","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"Gemini · 5 hours","pool":"Gemini"}]},
 {"provider":"claude","kind":"subscription","user":"b@example.com","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","resetsAt":"2026-11-21T10:00:00Z"}]},
 {"provider":"codex","kind":"subscription","user":"a@example.com · Team","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","used":10,"resetsAt":"2026-11-21T10:00:00Z"}]}]}`
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": claudeOn,
		"GET /v1/magpie/quotas":   cards,
	})
	var logged strings.Builder
	h.Logger = log.New(&logged, "", 0)
	for range 2 {
		got, err := h.KeptQuotas(context.Background())
		if err != nil || len(got) != 1 || got[0].Pin != "codex/1a2b3c4d5e6f7a8b" {
			t.Fatalf("kept %+v, %v", got, err)
		}
	}
	// The Claude and agy-cli cards, which have no used, are logged once
	// each.
	if lines := strings.Count(logged.String(), "\n"); lines != 2 || !strings.Contains(logged.String(), "claude/0f0e0d0c0b0a0908") || !strings.Contains(logged.String(), "agy-cli/ffeeddccbbaa9988") {
		t.Fatalf("log:\n%s", logged.String())
	}
}

// A card of a provider whose usage Magpie withholds, the withdrawn
// antigravity plugin, is left out before it is decoded, so one that an
// older Magpie gives in a shape that does not decode is not logged either.
func TestKeptQuotasSkipsWithheldCardsBeforeDecoding(t *testing.T) {
	accounts := strings.NewReplacer(`"agy-cli"`, `"antigravity"`, `"agy-cli/`, `"antigravity/`).Replace(accountsOnJSON)
	const cards = `{"data":[
 {"provider":"antigravity","kind":["subscription"],"user":"c@example.com","windows":{}},
 {"provider":"codex","kind":"subscription","user":"a@example.com · Team","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","used":10,"resetsAt":"2026-11-21T10:00:00Z"}]}]}`
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": accounts,
		"GET /v1/magpie/quotas":   cards,
	})
	var logged strings.Builder
	h.Logger = log.New(&logged, "", 0)
	got, err := h.KeptQuotas(context.Background())
	if err != nil || len(got) != 1 || got[0].Pin != "codex/1a2b3c4d5e6f7a8b" {
		t.Fatalf("kept %+v, %v", got, err)
	}
	if logged.Len() != 0 {
		t.Fatalf("log:\n%s", logged.String())
	}
	// The same card still fails to decode as a card of another provider.
	other := strings.NewReplacer(`"antigravity"`, `"agy-cli"`).Replace(cards)
	var resp struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(other), &resp); err != nil {
		t.Fatal(err)
	}
	if _, bad := decodeCards[keptQuota](resp.Data); len(bad) != 1 {
		t.Fatalf("%d bad cards, want 1", len(bad))
	}
}

// agyKeptJSON and agyRefreshJSON are an agy-cli card of GET ?kept=1 and
// of POST /v1/magpie/quotas/refresh: the refresh may answer the plugin's
// window names without the pool, and a reset in seconds.
const agyKeptJSON = `{"provider":"agy-cli","kind":"subscription","user":"c@example.com","plan":"Google AI Pro","readAt":"2026-11-21T07:58:00Z","windows":[
 {"name":"Gemini · 7 days","used":20,"remaining":80,"resetsAt":"2026-11-25T00:00:00Z","pool":"Gemini","aside":true},
 {"name":"Gemini · 5 hours","used":0.000123,"remaining":99.999877,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini","aside":true},
 {"name":"Claude & GPT · 5 hours","used":40,"remaining":60,"resetsAt":"2026-11-21T11:00:00Z","pool":"Claude & GPT","aside":true}]}`

const agyRefreshJSON = `{"provider":"agy-cli","name":"Antigravity","user":"c@example.com","plan":"Google AI Pro","readAt":"2026-11-21T07:58:00Z","windows":[
 {"name":"7 days","used":20,"resetsAt":"2026-11-25T00:00:00Z","pool":"Gemini"},
 {"name":"5 hours","used":0.000123,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini"},
 {"name":"5 hours","used":40,"resetSecs":10800,"pool":"Claude & GPT"}]}`

// An agy-cli card converts into one group per pool, with the keys and
// window IDs of the history, whether GET ?kept=1 or the refresh gives it.
// Lamplighter loads no agy-tui account, and Magpie reads no usage of the
// withdrawn antigravity plugin: a card of either is none.
func TestKeptAgyCards(t *testing.T) {
	answered := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	var kept keptQuota
	if err := json.Unmarshal([]byte(agyKeptJSON), &kept); err != nil {
		t.Fatal(err)
	}
	var refreshed refreshedCard
	if err := json.Unmarshal([]byte(agyRefreshJSON), &refreshed); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"antigravity:gemini-models|Gemini",
		"gemini-5h|" + quota.LabelFiveHour + "|5h0m0s|99.999877|2026-11-21T10:00:00Z",
		"gemini-weekly|" + quota.LabelSevenDay + "|168h0m0s|80|2026-11-25T00:00:00Z",
		"antigravity:claude-and-gpt-models|Claude / GPT",
		"3p-5h|" + quota.LabelFiveHour + "|5h0m0s|60|2026-11-21T11:00:00Z",
	}
	k, ok, err := keptOf(kept, "agy-cli/x", answered)
	if !ok || err != nil || !reflect.DeepEqual(shape(k.Groups), want) || k.Plan != "Google AI Pro" || k.Unreadable || k.NotRead || !k.ReadAt.Equal(time.Date(2026, 11, 21, 7, 58, 0, 0, time.UTC)) {
		t.Fatalf("kept: %v %+v, %v, %v", shape(k.Groups), k, ok, err)
	}
	k, ok, err = refreshed.kept("agy-cli/x", answered)
	if !ok || err != nil || !reflect.DeepEqual(shape(k.Groups), want) {
		t.Fatalf("refreshed: %v, %v, %v", shape(k.Groups), ok, err)
	}
	for _, provider := range []string{"agy-tui", "antigravity"} {
		kept.Provider, refreshed.Provider = provider, provider
		if k, ok, err := keptOf(kept, provider+"/x", answered); ok || err != nil || len(k.Groups) != 0 {
			t.Errorf("%s kept: %+v, %v, %v", provider, k, ok, err)
		}
		if k, ok, err := refreshed.kept(provider+"/x", answered); ok || err != nil || len(k.Groups) != 0 {
			t.Errorf("%s refreshed: %+v, %v, %v", provider, k, ok, err)
		}
	}
}

// A card whose error is Magpie's word that the account has to be signed in
// again is SignInRequired; an error of the moment is only Unreadable.
func TestKeptOfSignInRequired(t *testing.T) {
	at := time.Date(2026, 12, 14, 3, 25, 0, 0, time.UTC)
	used := 10.0
	old := []keptWindow{{Name: "5 hours", Used: &used, ResetsAt: &at}}
	for _, tc := range []struct {
		name   string
		card   keptQuota
		signIn bool
	}{
		{"Magpie's lapse, no reading", keptQuota{Error: "Claude Code could not authenticate this account; sign in again in magpie"}, true},
		{"Claude Code signed out", keptQuota{Error: "Claude Code is no longer signed in; sign in again in magpie"}, true},
		{"legacy logout lapse", keptQuota{Error: "Claude Code's /logout signed it out (it revokes the sign-in it holds); sign in again"}, true},
		{"sign-in gone", keptQuota{Error: "its sign-in is gone; sign in again"}, true},
		{"Claude Code's own words", keptQuota{AsOf: &at, ReadError: "Not logged in · Please run /login · sign in to this account again in magpie", Windows: old}, true},
		{"login expired", keptQuota{AsOf: &at, ReadError: "Login expired · Please run /login", Windows: old}, true},
		{"Anthropic's 401", keptQuota{AsOf: &at, ReadError: `Failed to authenticate. API Error: 401 {"type":"error"}`, Windows: old}, true},
		{"revoked", keptQuota{Error: "OAuth token revoked"}, true},
		{"usage unavailable", keptQuota{AsOf: &at, ReadError: "Claude Code's /usage is temporarily unavailable", Windows: old}, false},
		{"temporary authentication error", keptQuota{AsOf: &at, ReadError: "Authentication error · This may be a temporary network issue, please try again", Windows: old}, false},
		{"rate limited", keptQuota{Error: "usage endpoint answered 429"}, false},
		{"deferred", keptQuota{AsOf: &at, ReadDeferred: true, ReadError: "Not logged in · Please run /login", Windows: old}, false},
	} {
		q := tc.card
		q.Provider, q.Kind = "claude", "subscription"
		k, ok, err := keptOf(q, "claude/x", at)
		if err != nil || !ok && tc.signIn {
			t.Fatalf("%s: %+v, %v, %v", tc.name, k, ok, err)
		}
		if k.SignInRequired != tc.signIn || tc.signIn && !k.Unreadable {
			t.Errorf("%s: SignInRequired %v, Unreadable %v", tc.name, k.SignInRequired, k.Unreadable)
		}
	}
	// Only a Claude card says so: an agy-cli account's sign-in counts as
	// renewed when its fingerprint changes, which the engine checks.
	agy := keptQuota{Provider: "agy-cli", Kind: "subscription", Error: "its sign-in is gone; sign in again"}
	if k, ok, err := keptOf(agy, "agy-cli/x", at); err != nil || !ok || !k.Unreadable || k.SignInRequired {
		t.Fatalf("agy-cli: %+v, %v, %v", k, ok, err)
	}
	// The words are matched without regard to case.
	if !SignInRequired("CLAUDE CODE COULD NOT AUTHENTICATE THIS ACCOUNT; SIGN IN AGAIN IN MAGPIE") {
		t.Fatal("case")
	}
}

// The groups of a Claude card are those providers lists for an account
// Magpie cannot read, with the same source labels.
func TestClaudeKeptGroupsMatchTheProvider(t *testing.T) {
	listed := map[string]string{}
	for _, g := range providers.Lookup("claude").KeptGroups {
		listed[g.Key] = g.SourceLabel
	}
	if providers.Lookup("claude").KeptGroups[0].Key != "claude:main" {
		t.Fatal("the main group comes first")
	}
	seen := map[string]bool{}
	for name, spec := range claudeKept {
		if label, ok := listed[spec.group]; !ok || label != spec.source {
			t.Errorf("%s: group %s %q not listed as %q", name, spec.group, spec.source, label)
		}
		seen[spec.group] = true
	}
	for key := range listed {
		if !seen[key] {
			t.Errorf("listed group %s is no group of a card", key)
		}
	}
}

// The agy-cli cards of GET ?kept=1 as a Magpie of December 2026 gives
// them (testdata/agy-cli-kept.json, from a real Magpie with the accounts
// renamed): one read account whose last reading failed while the reading
// before it stands, and one never read. The first is Unreadable with
// Magpie's reason and its groups: the 5-hour windows with nothing used and
// no reset, one not started and one whose reset passed since the reading
// (notReadSince), are full. The second is NotRead with its plan.
func TestKeptAgyFromMagpie(t *testing.T) {
	raw, err := os.ReadFile("testdata/agy-cli-kept.json")
	if err != nil {
		t.Fatal(err)
	}
	accounts := strings.Replace(accountsOnJSON, `"deepseek","id":"k1"`, `"agy-cli","id":"0011223344556677","pin":"agy-cli/0011223344556677","kind":"account","label":"d@example.com","user":"d@example.com","on":true},
 {"provider":"deepseek","id":"k1"`, 1)
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": accounts,
		"GET /v1/magpie/quotas":   string(raw),
	})
	var logged strings.Builder
	h.Logger = log.New(&logged, "", 0)
	got, err := h.KeptQuotas(context.Background())
	if err != nil || len(got) != 2 || logged.Len() != 0 {
		t.Fatalf("kept %+v, %v; log %s", got, err, logged.String())
	}
	read, unread := got[0], got[1]
	want := []string{
		"antigravity:gemini-models|Gemini",
		"gemini-5h|" + quota.LabelFiveHour + "|5h0m0s|100|0001-01-01T00:00:00Z",
		"gemini-weekly|" + quota.LabelSevenDay + "|168h0m0s|49.886075|2026-12-18T11:56:58Z",
		"antigravity:claude-and-gpt-models|Claude / GPT",
		"3p-5h|" + quota.LabelFiveHour + "|5h0m0s|100|0001-01-01T00:00:00Z",
		"3p-weekly|" + quota.LabelSevenDay + "|168h0m0s|77.30909|2026-12-19T09:21:43Z",
	}
	if read.Pin != "agy-cli/ffeeddccbbaa9988" || !reflect.DeepEqual(shape(read.Groups), want) || !read.Unreadable || read.NotRead ||
		!strings.HasPrefix(read.Reason, "agy's sign-in is due to be renewed.") || read.Plan != "Google AI Pro" || read.ReadAt.Format(time.RFC3339) != "2026-12-13T14:17:05Z" {
		t.Fatalf("read account: %v %+v", shape(read.Groups), read)
	}
	// Magpie gives the Gemini 5-hour window renewed after its reset
	// (notReadSince).
	if five := read.Groups[0].Windows[0]; five.ID != "gemini-5h" || five.Elapsed.Format(time.RFC3339) != "2026-12-13T16:18:14Z" || read.Groups[1].Windows[0].Elapsed != (time.Time{}) {
		t.Fatalf("elapsed: %+v", read.Groups)
	}
	if unread.Pin != "agy-cli/0011223344556677" || !unread.NotRead || unread.Unreadable || len(unread.Groups) != 0 || !unread.ReadAt.IsZero() || unread.Plan != "Google AI Pro" {
		t.Fatalf("unread account: %+v", unread)
	}
}

// An agy-cli card that is not of the format keptAgy reads is an error that
// wraps host.ErrFormat, whatever its other windows: a window without a
// pool, of a pool Lamplighter does not know, of another length or name,
// without used, or given twice. A text row is no reading.
func TestKeptAgyFormat(t *testing.T) {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	used := 10.0
	good := keptWindow{Name: "Gemini · 5 hours", Pool: "Gemini", Used: &used, ResetsAt: &at}
	for name, bad := range map[string]keptWindow{
		"no pool":      {Name: "5 hours", Used: &used, ResetsAt: &at},
		"unknown pool": {Name: "Gemini 4 Argon · 5 hours", Pool: "Gemini 4 Argon", Used: &used, ResetsAt: &at},
		"30 days":      {Name: "Gemini · 30 days", Pool: "Gemini", Used: &used, ResetsAt: &at},
		"model window": {Name: "Gemini 3 Flash", Pool: "Gemini", Used: &used, ResetsAt: &at},
		"other pool":   {Name: "Claude & GPT · 5 hours", Pool: "Gemini", Used: &used, ResetsAt: &at},
		"no used":      {Name: "Gemini · 7 days", Pool: "Gemini", ResetsAt: &at},
		"twice":        good,
		"used since":   {Name: "Gemini · 7 days", Pool: "Gemini", Used: &used, NotReadSince: &at},
		"reset since":  {Name: "Gemini · 7 days", Pool: "Gemini", Used: new(float64), ResetsAt: &at, NotReadSince: &at},
	} {
		q := keptQuota{Provider: "agy-cli", Kind: "subscription", ReadAt: &at, Windows: []keptWindow{good, bad}}
		if k, ok, err := keptOf(q, "agy-cli/x", at); !errors.Is(err, host.ErrFormat) || ok {
			t.Errorf("%s: %+v, %v, %v", name, k, ok, err)
		}
	}
	text := keptWindow{Name: "Claude & GPT · 5 hours", Pool: "Claude & GPT", Used: &used, Text: true}
	q := keptQuota{Provider: "agy-cli", Kind: "subscription", ReadAt: &at, Windows: []keptWindow{good, text}}
	if k, ok, err := keptOf(q, "agy-cli/x", at); err != nil || !ok || len(k.Groups) != 1 || len(k.Groups[0].Windows) != 1 {
		t.Fatalf("text row: %+v, %v, %v", k, ok, err)
	}
	// Rows that are no reading are left out before their pool and name are
	// checked: they may have neither.
	balance := 3.5
	for name, row := range map[string]keptWindow{
		"text":      {Name: "Upgrade for more", Text: true},
		"unlimited": {Name: "Flash", Unlimited: true},
		"lane":      {Name: "Priority", Lane: "priority", Used: &used},
		"wallet":    {Name: "Credits", Balance: &balance},
	} {
		q := keptQuota{Provider: "agy-cli", Kind: "subscription", ReadAt: &at, Windows: []keptWindow{good, row}}
		if k, ok, err := keptOf(q, "agy-cli/x", at); err != nil || !ok || len(k.Groups) != 1 || len(k.Groups[0].Windows) != 1 {
			t.Errorf("%s row without pool: %+v, %v, %v", name, k, ok, err)
		}
	}
}

// An agy-cli card without a reading is NotRead when it says no failure,
// as Magpie words an account it has not been asked to read, and
// Unreadable with its reason when it does, as when agy is signed in to
// another account.
func TestKeptAgyNotRead(t *testing.T) {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	for _, q := range []keptQuota{
		{Provider: "agy-cli", Kind: "subscription", Plan: "Google AI Pro", Error: "not read yet: magpie reads allowances only when you ask (for agy-cli, refresh the account)"},
		{Provider: "agy-cli", Kind: "subscription", Plan: "Google AI Pro", ReadDeferred: true},
	} {
		k, ok, err := keptOf(q, "agy-cli/x", at)
		if !ok || err != nil || !k.NotRead || k.Unreadable || len(k.Groups) != 0 || k.Plan != "Google AI Pro" {
			t.Fatalf("%+v: %+v, %v, %v", q, k, ok, err)
		}
	}
	q := keptQuota{Provider: "agy-cli", Kind: "subscription", Error: "agy isn't signed in to this account: magpie reads the usage of the account agy is on only"}
	if k, ok, err := keptOf(q, "agy-cli/x", at); !ok || err != nil || k.NotRead || !k.Unreadable || !strings.HasPrefix(k.Reason, "agy isn't signed in") {
		t.Fatalf("%+v, %v, %v", k, ok, err)
	}
}

// An agy-cli card with windows but no reading time is not taken for an
// account Magpie has not read: its windows are checked as those of any
// card, and a card with good windows is a format error too, unless it says
// that Magpie failed to read the account.
func TestKeptAgyWindowsWithoutReadingTime(t *testing.T) {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	used := 10.0
	good := keptWindow{Name: "Gemini · 5 hours", Pool: "Gemini", Used: &used, ResetsAt: &at}
	for name, ws := range map[string][]keptWindow{
		"good windows": {good},
		"unknown pool": {{Name: "Gemini 4 Argon · 5 hours", Pool: "Gemini 4 Argon", Used: &used, ResetsAt: &at}},
		"30 days":      {{Name: "Gemini · 30 days", Pool: "Gemini", Used: &used, ResetsAt: &at}},
		"no used":      {{Name: "Gemini · 7 days", Pool: "Gemini", ResetsAt: &at}},
	} {
		q := keptQuota{Provider: "agy-cli", Kind: "subscription", Plan: "Google AI Pro", Windows: ws}
		if k, ok, err := keptOf(q, "agy-cli/x", at); !errors.Is(err, host.ErrFormat) || ok || k.NotRead {
			t.Errorf("%s: %+v, %v, %v", name, k, ok, err)
		}
	}
	bad := keptQuota{Provider: "agy-cli", Kind: "subscription", ReadError: "agy's sign-in is due to be renewed",
		Windows: []keptWindow{{Name: "Gemini · 30 days", Pool: "Gemini", Used: &used, ResetsAt: &at}}}
	if k, ok, err := keptOf(bad, "agy-cli/x", at); !errors.Is(err, host.ErrFormat) || ok {
		t.Errorf("a failed card with a bad window: %+v, %v, %v", k, ok, err)
	}
	failed := keptQuota{Provider: "agy-cli", Kind: "subscription", ReadError: "agy's sign-in is due to be renewed", Windows: []keptWindow{good}}
	if k, ok, err := keptOf(failed, "agy-cli/x", at); err != nil || !ok || k.NotRead || !k.Unreadable || len(k.Groups) != 0 {
		t.Errorf("a failed card: %+v, %v, %v", k, ok, err)
	}

	// From Magpie, such a card is logged and left out, and the other card
	// is returned.
	raw, err := os.ReadFile("testdata/agy-cli-kept.json")
	if err != nil {
		t.Fatal(err)
	}
	card := strings.Replace(string(raw), `"windows":[],`, `"windows":[{"name":"Gemini · 30 days","used":10,"pool":"Gemini"}],`, 1)
	accounts := strings.Replace(accountsOnJSON, `"deepseek","id":"k1"`, `"agy-cli","id":"0011223344556677","pin":"agy-cli/0011223344556677","kind":"account","label":"d@example.com","user":"d@example.com","on":true},
 {"provider":"deepseek","id":"k1"`, 1)
	_, h := newGateway(t, map[string]string{"GET /v1/magpie/accounts": accounts, "GET /v1/magpie/quotas": card})
	var logged strings.Builder
	h.Logger = log.New(&logged, "", 0)
	got, err := h.KeptQuotas(context.Background())
	if err != nil || len(got) != 1 || got[0].Pin != "agy-cli/ffeeddccbbaa9988" || !strings.Contains(logged.String(), "30 days") {
		t.Fatalf("kept %+v, %v; log %s", got, err, logged.String())
	}
}

// The history knows a window of a Claude group other than the main one by
// its ID alone once the group shows no windows (providers.WindowKind,
// providers.WindowLabel): the same kind and label as claudeKept gives it.
func TestClaudeWindowsAreKnownByID(t *testing.T) {
	for name, k := range claudeKept {
		if k.group == "claude:main" {
			continue
		}
		w := quota.Window{ID: k.id, Label: k.label, Period: k.period}
		if providers.WindowKind(k.id) != quota.Kind(w) || providers.WindowLabel(k.id) != k.label {
			t.Errorf("%s: kind %q, label %q", name, providers.WindowKind(k.id), providers.WindowLabel(k.id))
		}
	}
}
