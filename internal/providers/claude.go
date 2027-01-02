package providers

import (
	"strings"

	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// FableGroupKey is the raw group key of Claude's Fable window in Magpie's
// kept quota.
const FableGroupKey = "claude:" + quota.WindowFable

// claude reads its quota only from Magpie (Kept): Magpie's kept quota,
// which Magpie takes from Claude Code's replies and /usage, and the
// refreshes Lamplighter asks of Magpie. Lamplighter reads no
// Claude credential and sends Anthropic no request. It has no Headers: an
// ignition is confirmed only from Magpie's kept quota. The rate-limit
// headers Magpie's gateway writes on a Claude response come from the limits
// it keeps for the account, which may be those of a window another request
// started.
// claudeWindows holds the labels of the windows of Claude's groups other
// than the main one, by ID, as claudeKept in internal/magpie/kept.go names
// them; all are 7-day windows. The history knows them by ID once a group
// shows no windows, as while Magpie cannot read the account (WindowKind,
// WindowLabel).
var claudeWindows = map[string]string{
	"seven-day-opus":   "7 Day Opus",
	"seven-day-sonnet": "7 Day Sonnet",
	quota.WindowFable:  quota.LabelFable,
}

// WindowLabel returns the label of a window known by its ID alone, one of
// claudeWindows, and "" for another ID.
func WindowLabel(id string) string {
	return claudeWindows[id]
}

// LimitingGroup returns the raw key of the group of the same account whose
// windows also hold up the raw group key of provider, "" for none. Claude's
// account-wide windows count every model, so the weekly window of one model,
// Opus, Sonnet or Fable, is of no use while one of them is used up. It does
// not work the other way round, and paid extra usage is not considered.
func LimitingGroup(provider, key string) string {
	id, ok := strings.CutPrefix(key, "claude:")
	if provider != claude.ID || !ok || claudeWindows[id] == "" {
		return ""
	}
	return "claude:main"
}

var claude = &Provider{
	ID:      "claude",
	Title:   "Claude",
	Monitor: true,
	Ignite:  true,
	Kept:    true,
	Plan:    claudePlan,
	// The groups of claudeKept in internal/magpie/kept.go.
	KeptGroups: []quota.RawGroup{
		{Key: "claude:main", SourceLabel: "Claude"},
		{Key: "claude:seven-day-opus", SourceLabel: "Claude"},
		{Key: "claude:seven-day-sonnet", SourceLabel: "Claude"},
		{Key: FableGroupKey, SourceLabel: "Fable"},
	},
	Ignition: &Ignition{
		Protocol: "claude",
		Body: func(model string) map[string]any {
			return map[string]any{
				"model":    model,
				"stream":   true,
				"messages": []any{map[string]any{"role": "user", "content": TriggerPrompt}},
			}
		},
		Candidates: claudeCandidates,
		Hint:       Text{Zh: "最新的 Haiku", En: "latest Haiku"},
	},
}

// claudeCandidates prefers the newest non-thinking Haiku, then Sonnet.
func claudeCandidates(_ string, available []string) []string {
	noThinking := func(m string) bool { return !strings.Contains(m, "thinking") }
	out := models.Newest(available, func(m string) bool {
		return strings.HasPrefix(m, "claude-") && strings.Contains(m, "haiku") && noThinking(m)
	})
	return append(out, models.Newest(available, func(m string) bool {
		return strings.HasPrefix(m, "claude-") && strings.Contains(m, "sonnet") && noThinking(m)
	})...)
}
