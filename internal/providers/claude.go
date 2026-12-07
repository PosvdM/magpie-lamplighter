package providers

import (
	"net/http"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// FableGroupKey is the raw group key of Claude's Fable window, the same in
// Magpie's kept quota and in response headers.
const FableGroupKey = "claude:" + quota.WindowFable

// claude reads its quota only from Magpie (Kept): Magpie's kept quota, and
// the refreshes Magpie runs with Claude Code's /usage. Lamplighter reads no
// Claude credential and sends Anthropic no request.
var claude = &Provider{
	ID:      "claude",
	Title:   "Claude",
	Monitor: true,
	Ignite:  true,
	Kept:    true,
	Plan:    claudePlan,
	Headers: func(header http.Header, _ time.Time) []quota.RawGroup { return parseClaudeHeaders(header) },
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

// parseClaudeHeaders reads the anthropic-ratelimit-unified-* headers that
// Magpie's gateway writes on the response of a Claude request, from the
// limits it keeps for the account.
func parseClaudeHeaders(header http.Header) []quota.RawGroup {
	var groups []quota.RawGroup
	if main, ok := parseClaudeMainHeaders(header); ok {
		groups = append(groups, main)
	}
	// The Fable-specific 7-day window is reported as 7d_oi.
	if utilization, ok := floatValue(headerValue(header, "Anthropic-Ratelimit-Unified-7d_oi-Utilization")); ok {
		groups = append(groups, quota.RawGroup{Key: FableGroupKey, SourceLabel: "Fable", Windows: []quota.Window{{
			ID:        quota.WindowFable,
			Label:     quota.LabelFable,
			Remaining: clampPercent(100 - utilization*100),
			Reset:     quota.ParseTime(headerValue(header, "Anthropic-Ratelimit-Unified-7d_oi-Reset")),
			Period:    quota.SevenDays,
		}}})
	}
	return groups
}

func parseClaudeMainHeaders(header http.Header) (quota.RawGroup, bool) {
	group := quota.RawGroup{Key: "claude:main", SourceLabel: "Claude"}
	for _, spec := range []struct {
		prefix, id, label string
		period            time.Duration
	}{
		{"Anthropic-Ratelimit-Unified-5h-", quota.WindowFiveHour, quota.LabelFiveHour, quota.FiveHours},
		{"Anthropic-Ratelimit-Unified-7d-", quota.WindowSevenDay, quota.LabelSevenDay, quota.SevenDays},
	} {
		utilization, ok := floatValue(headerValue(header, spec.prefix+"Utilization"))
		if !ok {
			continue
		}
		// The header is a fraction of the window, for example 0.2 for 20%.
		group.Windows = append(group.Windows, quota.Window{
			ID:        spec.id,
			Label:     spec.label,
			Remaining: clampPercent(100 - utilization*100),
			Reset:     quota.ParseTime(headerValue(header, spec.prefix+"Reset")),
			Period:    spec.period,
		})
	}
	return group, len(group.Windows) > 0
}
