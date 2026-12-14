package magpie

import (
	"context"
	"encoding/json"
	"errors"
	"log"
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
// Magpie gives Codex (quotaDurationName) and Claude (claudeKinds), and a
// card an older Magpie gives an agy-cli account, which is not read.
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
		{Provider: "agy-cli", Kind: "subscription", Error: "signed out"},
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
// expired tokens included. The card of an agy-cli account, whose usage
// Magpie withholds, is not converted at all, nor logged.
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
	// Only the Claude card, which has no used, is logged, once.
	if lines := strings.Count(logged.String(), "\n"); lines != 1 || !strings.Contains(logged.String(), "claude/0f0e0d0c0b0a0908") || strings.Contains(logged.String(), "agy-cli") {
		t.Fatalf("log:\n%s", logged.String())
	}
}

// A card of an Antigravity provider is left out before it is decoded, so
// one that an older Magpie gives in a shape that does not decode is not
// logged either.
func TestKeptQuotasSkipsWithheldCardsBeforeDecoding(t *testing.T) {
	const cards = `{"data":[
 {"provider":"agy-cli","kind":"subscription","user":"c@example.com","readAt":"not a time","windows":[]},
 {"provider":"agy-tui","kind":"subscription","user":"c@example.com","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","used":"ten"}]},
 {"provider":"antigravity","kind":["subscription"],"user":"c@example.com","windows":{}},
 {"provider":"codex","kind":"subscription","user":"a@example.com · Team","readAt":"2026-11-21T07:58:00Z","windows":[{"name":"5 hours","used":10,"resetsAt":"2026-11-21T10:00:00Z"}]}]}`
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts": accountsOnJSON,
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
	// The same cards still fail to decode as cards of another provider.
	other := strings.NewReplacer(`"agy-cli"`, `"claude"`, `"agy-tui"`, `"claude"`, `"antigravity"`, `"claude"`).Replace(cards)
	var resp struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(other), &resp); err != nil {
		t.Fatal(err)
	}
	if _, bad := decodeCards[keptQuota](resp.Data); len(bad) != 3 {
		t.Fatalf("%d bad cards, want 3", len(bad))
	}
}

// agyKeptJSON and agyRefreshJSON are an agy-cli card of GET ?kept=1 and
// of POST /v1/magpie/quotas/refresh, as Magpie gave them before v0.1.5042.
const agyKeptJSON = `{"provider":"agy-cli","kind":"subscription","user":"c@example.com","plan":"Google AI Pro","readAt":"2026-11-21T07:58:00Z","windows":[
 {"name":"Gemini · 5 hours","used":0.000123,"remaining":99.999877,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini"},
 {"name":"Claude & GPT · 5 hours","used":40,"remaining":60,"resetsAt":"2026-11-21T11:00:00Z","pool":"Claude & GPT"}]}`

const agyRefreshJSON = `{"provider":"agy-cli","name":"Antigravity","user":"c@example.com","readAt":"2026-11-21T07:58:00Z","windows":[
 {"name":"5 hours","used":0.000123,"resetsAt":"2026-11-21T10:00:00Z","pool":"Gemini"},
 {"name":"5 hours","used":40,"resetSecs":10800,"pool":"Claude & GPT"}]}`

// Magpie reads no usage of the Antigravity providers
// (providers.UsageWithheld): a card of one, such as an older Magpie still
// gives, converts to no reading, neither 0% nor 100%, and is no error.
func TestKeptWithheldCardsAreNotRead(t *testing.T) {
	answered := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	var kept keptQuota
	if err := json.Unmarshal([]byte(agyKeptJSON), &kept); err != nil {
		t.Fatal(err)
	}
	var refreshed refreshedCard
	if err := json.Unmarshal([]byte(agyRefreshJSON), &refreshed); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"agy-cli", "agy-tui", "antigravity"} {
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
