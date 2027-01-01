package magpie

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// noticeAt is when the tests read limit-notices.json.
var noticeAt = time.Date(2027, 2, 1, 9, 0, 0, 0, time.UTC)

// neonKey is the key of a refusal of gemini-4-neon for c@example.com.
const neonKey = "agy-cli@c@example.com/gemini-4-neon"

// neonNotice is that refusal as Magpie v0.1.8230 writes it, with fields
// changed by change; nil removes one.
func neonNotice(change map[string]any) map[string]any {
	n := map[string]any{
		"key": neonKey, "why": "quota", "status": 429, "error": "agy-cli: secret words of Google for c@example.com",
		"model": "gemini-4-neon", "at": "2027-01-31T10:00:00.5Z", "until": "2027-02-03T14:48:17Z",
		"agent": "plugin:agy-cli", "user": "C@example.com",
	}
	for k, v := range change {
		if v == nil {
			delete(n, k)
		} else {
			n[k] = v
		}
	}
	return n
}

// noticeHost is a Host whose limit-notices.json holds file, encoded unless
// it is a string.
func noticeHost(t *testing.T, file any) *Host {
	t.Helper()
	raw, ok := file.(string)
	if !ok {
		b, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(b)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, limitNoticesFile), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Host{ConfigDir: dir}
}

var noticeAccount = host.Account{Pin: "agy-cli/c", Provider: "agy-cli", User: "C@Example.com"}

// Each account gets the refusals of its own models that still stand,
// ordered by model, with their time in UTC and nothing else of them.
func TestAgyLimitNotices(t *testing.T) {
	of := func(key, model string, change map[string]any) map[string]any {
		n := neonNotice(map[string]any{"key": key, "model": model})
		for k, v := range change {
			n[k] = v
		}
		return n
	}
	h := noticeHost(t, map[string]any{
		neonKey: neonNotice(nil),
		"agy-cli@c@example.com/claude-sonnet-4-6": of("agy-cli@c@example.com/claude-sonnet-4-6", "claude-sonnet-4-6",
			map[string]any{"until": "2027-02-02T08:00:00.25+08:00"}),
		"agy-cli@d@example.com/gemini-4-neon":      of("agy-cli@d@example.com/gemini-4-neon", "gemini-4-neon", map[string]any{"user": "d@example.com"}),
		"agy-cli@cc@example.com/gemini-4-neon":     of("agy-cli@cc@example.com/gemini-4-neon", "gemini-4-neon", map[string]any{"user": "cc@example.com"}),
		"agy-tui@c@example.com/gemini-4-neon":      of("agy-tui@c@example.com/gemini-4-neon", "gemini-4-neon", map[string]any{"agent": "plugin:agy-tui"}),
		"antigravity@c@example.com/gemini-4-argon": of("antigravity@c@example.com/gemini-4-argon", "gemini-4-argon", map[string]any{"agent": "antigravity"}),
	})
	other := host.Account{Pin: "agy-cli/d", Provider: "agy-cli", User: "d@example.com"}
	idle := host.Account{Pin: "agy-cli/e", Provider: "agy-cli", User: "e@example.com"}
	codex := host.Account{Pin: "codex/c", Provider: "codex", User: "c@example.com"}
	got, err := h.AgyLimitNotices([]host.Account{noticeAccount, other, idle, codex}, noticeAt)
	until := time.Date(2027, 2, 3, 14, 48, 17, 0, time.UTC)
	want := map[string][]host.LimitNotice{
		"agy-cli/c": {{Model: "claude-sonnet-4-6", Until: time.Date(2027, 2, 2, 0, 0, 0, 250e6, time.UTC)}, {Model: "gemini-4-neon", Until: until}},
		"agy-cli/d": {{Model: "gemini-4-neon", Until: until}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if b, _ := json.Marshal(got["agy-cli/d"]); string(b) != `[{"model":"gemini-4-neon","until":"2027-02-03T14:48:17Z"}]` {
		t.Fatalf("encoded %s", b)
	}
}

// Only a 429 for a quota used up that still stands counts, whether Magpie
// marks it as a rate or not, and only an entry whose fields agree with its
// key. A bad entry costs only itself.
func TestAgyLimitNoticeEntries(t *testing.T) {
	secret := "sk-" + strings.Repeat("a1", 20)
	for name, c := range map[string]struct {
		key    string
		change map[string]any
		raw    string
		stands bool
	}{
		"as written":             {stands: true},
		"of an older Magpie":     {change: map[string]any{"agent": nil, "user": nil}, stands: true},
		"rate limit":             {change: map[string]any{"why": "rate"}},
		"quota marked as a rate": {change: map[string]any{"rate": true}, stands: true},
		"rate marked as a rate":  {change: map[string]any{"why": "rate", "rate": true}},
		"marked, without a time": {change: map[string]any{"rate": true, "until": nil}},
		"marked, whole account":  {key: "agy-cli@c@example.com", change: map[string]any{"rate": true, "model": nil}},
		"out of credit":          {change: map[string]any{"why": "credit"}},
		"no reason":              {change: map[string]any{"why": nil}},
		"another status":         {change: map[string]any{"status": 403}},
		"no time it lifts":       {change: map[string]any{"until": nil}},
		"lifted":                 {change: map[string]any{"until": "2027-02-01T08:59:59Z"}},
		"lifts now":              {change: map[string]any{"until": "2027-02-01T09:00:00Z"}},
		"lifts too far off":      {change: map[string]any{"until": "2027-06-01T00:00:00Z"}},
		"time without zone":      {change: map[string]any{"until": "2027-02-03 14:48:17"}},
		"time as a number":       {change: map[string]any{"until": 1801666097}},
		"no time of refusal":     {change: map[string]any{"at": nil}},
		"refused in the future":  {change: map[string]any{"at": "2027-02-02T00:00:00Z"}},
		"another user":           {change: map[string]any{"user": "d@example.com"}},
		"another agent":          {change: map[string]any{"agent": "plugin:agy-tui"}},
		"another key":            {change: map[string]any{"key": "agy-cli@d@example.com/gemini-4-neon"}},
		"another model":          {change: map[string]any{"model": "gemini-3.5-flash"}},
		"no model":               {change: map[string]any{"model": nil}},
		"whole account":          {key: "agy-cli@c@example.com", change: map[string]any{"model": nil}},
		"empty model":            {key: "agy-cli@c@example.com/", change: map[string]any{"model": nil}},
		"model with a prefix":    {key: "agy-cli@c@example.com/x/gemini-4-neon", change: map[string]any{"model": "x/gemini-4-neon"}},
		"model with an email":    {key: "agy-cli@c@example.com/gemini-a@b.com", change: map[string]any{"model": "gemini-a@b.com"}},
		"model like a secret":    {key: "agy-cli@c@example.com/" + secret, change: map[string]any{"model": secret}},
		"model with markup":      {key: "agy-cli@c@example.com/gemini<b>", change: map[string]any{"model": "gemini<b>"}},
		"not an object":          {raw: `"quota"`},
		"null":                   {raw: `null`},
	} {
		key := c.key
		if key == "" {
			key = neonKey
		}
		change := map[string]any{"key": key}
		for k, v := range c.change {
			change[k] = v
		}
		var entry any = neonNotice(change)
		if c.raw != "" {
			entry = json.RawMessage(c.raw)
		}
		const good = "agy-cli@c@example.com/gemini-3.5-flash"
		h := noticeHost(t, map[string]any{key: entry, good: neonNotice(map[string]any{"key": good, "model": "gemini-3.5-flash"})})
		got, err := h.AgyLimitNotices([]host.Account{noticeAccount}, noticeAt)
		want := 1
		if c.stands {
			want = 2
		}
		if notices := got["agy-cli/c"]; err != nil || len(notices) != want || notices[0].Model != "gemini-3.5-flash" {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

// A missing file is no refusal and no error. One that is not of the format
// or too large is an error that quotes none of it. Nothing is read without
// an agy-cli account.
func TestAgyLimitNoticesFile(t *testing.T) {
	accounts := []host.Account{noticeAccount}
	for name, h := range map[string]*Host{"missing": {ConfigDir: t.TempDir()}, "no directory": {}, "null": noticeHost(t, "null"), "empty": noticeHost(t, "{}")} {
		if got, err := h.AgyLimitNotices(accounts, noticeAt); err != nil || len(got) != 0 {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	folder := &Host{ConfigDir: t.TempDir()}
	if err := os.Mkdir(filepath.Join(folder.ConfigDir, limitNoticesFile), 0o700); err != nil {
		t.Fatal(err)
	}
	valid, _ := json.Marshal(map[string]any{neonKey: neonNotice(nil)})
	for name, h := range map[string]*Host{
		"a list":    noticeHost(t, `["c@example.com"]`),
		"cut off":   noticeHost(t, string(valid[:len(valid)-5])),
		"no bytes":  noticeHost(t, ""),
		"too large": noticeHost(t, string(valid)+strings.Repeat(" ", maxLimitNotices)),
		"a folder":  folder,
	} {
		got, err := h.AgyLimitNotices(accounts, noticeAt)
		if !errors.Is(err, host.ErrFormat) || len(got) != 0 || strings.Contains(err.Error(), "example.com") {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
		if _, err := h.AgyLimitNotices([]host.Account{{Pin: "codex/c", Provider: "codex", User: "c@example.com"}, {Pin: "agy-cli/x", Provider: "agy-cli"}}, noticeAt); err != nil {
			t.Errorf("%s: read without an agy-cli account: %v", name, err)
		}
	}
	if got, err := noticeHost(t, "\ufeff"+string(valid)).AgyLimitNotices(accounts, noticeAt); err != nil || len(got["agy-cli/c"]) != 1 {
		t.Errorf("with a byte order mark: %+v, %v", got, err)
	}
}

// Only the card of an agy-cli account that agy's usage command refuses
// while agy names a plan for it is UsageRefused, whatever plan it names.
func TestKeptAgyUsageRefused(t *testing.T) {
	const tail = `. magpie reads the quota only through agy's usage command and doesn't start agy's TUI for it (plugins#1824), so the card stays empty`
	for text, want := range map[string]bool{
		agyUsageRefused + tail:                                                                                           true,
		agyUsageRefused + " (Google AI Pro)" + tail:                                                                      true,
		"agy reports that this account is not eligible for Antigravity.":                                                 false,
		"agy usage needs authentication. Run `agy` in a terminal to sign in again.":                                      false,
		"Google has disabled this account's access to Antigravity for violating the Terms of Service":                    false,
		"agy isn't signed in to this account: magpie reads the usage of the account agy is on only":                      false,
		"not read yet: magpie reads allowances only when you ask (for agy-cli, refresh the account); " + agyUsageRefused: false,
		"": false,
	} {
		for _, q := range []keptQuota{{Provider: "agy-cli", Error: text}, {Provider: "agy-cli", ReadError: text}} {
			k, _, err := keptOf(q, "agy-cli/x", noticeAt)
			if err != nil || k.UsageRefused != want || want && !k.Unreadable {
				t.Errorf("%q: %+v, %v", text, k, err)
			}
		}
	}
	if k, _, _ := keptOf(keptQuota{Provider: "claude", Error: agyUsageRefused}, "claude/x", noticeAt); k.UsageRefused {
		t.Errorf("a Claude card: %+v", k)
	}
	used, reset := 20.0, noticeAt.Add(time.Hour)
	k, ok, err := keptOf(keptQuota{Provider: "agy-cli", ReadAt: &noticeAt, ReadError: agyUsageRefused, Windows: []keptWindow{{Name: "5 hours", Pool: "Gemini", Used: &used, ResetsAt: &reset}}}, "agy-cli/x", noticeAt)
	if err != nil || !ok || !k.UsageRefused || len(k.Groups) != 1 {
		t.Errorf("with an earlier reading: %+v, %v, %v", k, ok, err)
	}
}
