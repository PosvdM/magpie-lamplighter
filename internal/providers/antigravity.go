package providers

import (
	"strings"

	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// Magpie does not read Antigravity's usage (UsageWithheld), and
// Lamplighter sends Google no request, so the provider has no Fetch: its
// accounts are only ignited through Magpie's gateway. Their quota groups
// (Groups) keep the keys of the readings Magpie once gave, so the history,
// the events, the ignition state and the settings (hidden_groups, ignition
// groups) of the groups still match.
var antigravity = &Provider{
	ID: "antigravity",
	// Magpie serves Antigravity accounts through the agy-cli plugin
	// (@magpie-community/opencode-agy-cli-auth), whose provider id they
	// carry.
	Aliases: []string{"agy-cli"},
	Title:   "Antigravity",
	Monitor: true,
	Plan:    antigravityPlan,
	Ignition: &Ignition{
		Protocol: "openai",
		Body: func(model string) map[string]any {
			return chatBody(model, map[string]any{"temperature": 0, "reasoning_effort": "none"})
		},
		Candidates: antigravityCandidates,
		Hint:       Text{Zh: "最新的 Flash", En: "latest Flash"},
		// The settings show the Gemini model, which matches "latest Flash".
		HintGroup: "Gemini",
		Groups:    []string{"Gemini", "Claude / GPT"},
		GroupsHint: Text{
			Zh: "Antigravity 按模型分成多个独立的 5 小时额度组。只有勾选的额度组会自动点火；Claude / GPT 额度组较小，默认不点。",
			En: "Antigravity splits quota into separate 5-hour groups by model. Only checked groups are ignited; the Claude / GPT group is small and off by default.",
		},
		// The Claude / GPT group is much smaller than the Gemini one, so only
		// Gemini is ignited unless groups says otherwise.
		DefaultGroups: []string{"Gemini"},
	},
	Groups: []quota.RawGroup{
		{Key: "antigravity:gemini-models", SourceLabel: "Gemini"},
		{Key: "antigravity:claude-and-gpt-models", SourceLabel: "Claude / GPT"},
	},
}

// antigravityCandidates orders the models of one quota group: Flash first
// for Gemini; Haiku, Sonnet, Opus and GPT-OSS for Claude / GPT.
func antigravityCandidates(groupLabel string, available []string) []string {
	noThinking := func(m string) bool { return !strings.Contains(m, "thinking") }
	group := strings.ToLower(groupLabel)
	var candidates []string
	for _, model := range available {
		if !strings.Contains(strings.ToLower(model), "image") {
			candidates = append(candidates, model)
		}
	}
	var out []string
	if strings.Contains(group, "gemini") {
		gemini := models.Newest(candidates, func(m string) bool { return strings.Contains(m, "gemini") })
		out = append(out, models.Newest(gemini, func(m string) bool { return strings.Contains(m, "flash") })...)
		out = append(out, models.Newest(gemini, func(m string) bool { return !strings.Contains(m, "pro") })...)
		out = append(out, models.Newest(gemini, func(m string) bool { return strings.Contains(m, "pro") })...)
	}
	if strings.Contains(group, "claude") || strings.Contains(group, "gpt") {
		scoped := models.Newest(candidates, func(m string) bool {
			return strings.Contains(m, "claude") || strings.Contains(m, "gpt")
		})
		out = append(out, models.InOrder(scoped,
			func(m string) bool { return strings.Contains(m, "haiku") && noThinking(m) },
			func(m string) bool { return strings.Contains(m, "sonnet") && noThinking(m) },
			func(m string) bool { return strings.Contains(m, "opus") && noThinking(m) },
			func(m string) bool { return strings.Contains(m, "gpt-oss") },
			noThinking,
		)...)
	}
	return out
}
