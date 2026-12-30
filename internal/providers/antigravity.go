package providers

import (
	"strings"

	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// Antigravity's quota comes only from Magpie (Kept), and Lamplighter sends
// Google no request, so the provider has no Fetch. Magpie reads an agy-cli
// account through agy's own /usage only when asked (ReadWhenAsked), apart
// from the account agy is signed in to, which it reads every 10 minutes on
// agy 1.5.22 or later. Its quota groups (Groups) keep the keys of the
// readings Magpie once gave, so the history, the events, the ignition
// state and the settings (hidden_groups, ignition groups) of the groups
// still match; they are declared for every account, so that an account
// without a reading still has its ignition targets.
var antigravity = &Provider{
	ID: "antigravity",
	// Magpie serves Antigravity accounts through the agy-cli plugin
	// (@magpie-community/opencode-agy-cli-auth), whose provider id they
	// carry.
	Aliases:       []string{"agy-cli"},
	Title:         "Antigravity",
	Monitor:       true,
	Kept:          true,
	ReadWhenAsked: true,
	Plan:          antigravityPlan,
	Ignition: &Ignition{
		Protocol: "openai",
		Body: func(model string) map[string]any {
			return chatBody(model, map[string]any{"temperature": 0, "reasoning_effort": "none"})
		},
		Candidates: antigravityCandidates,
		InGroup:    antigravityInGroup,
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

// AntigravityPool is the quota group and window IDs of one Antigravity
// quota pool.
type AntigravityPool struct {
	// Key is the group key without the provider and account prefix, as in
	// Groups, such as "antigravity:gemini-models".
	Key string
	// SourceLabel names the group, such as "Gemini" or "Claude / GPT".
	SourceLabel string
	// FiveHour and Weekly are the IDs of the pool's 5-hour and 7-day
	// windows.
	FiveHour, Weekly string
}

// antigravityPools are the pools of an agy-cli card by the name Magpie
// gives them (the window's pool: Google's group name without " models",
// with " and " written " & ", poolName in Magpie's
// internal/provider/google.go), lower-cased. Their keys and window IDs
// are those of the readings Magpie once gave, which the history and the
// settings use: Google's buckets of the Claude & GPT pool are "3p-5h" and
// "3p-weekly".
var antigravityPools = map[string]AntigravityPool{
	"gemini":       {Key: "antigravity:gemini-models", SourceLabel: "Gemini", FiveHour: "gemini-5h", Weekly: "gemini-weekly"},
	"claude & gpt": {Key: "antigravity:claude-and-gpt-models", SourceLabel: "Claude / GPT", FiveHour: "3p-5h", Weekly: "3p-weekly"},
}

// AntigravityPoolOf returns the quota group of the pool Magpie names pool
// on a window of an agy-cli card; ok is false for a pool Lamplighter does
// not know.
func AntigravityPoolOf(pool string) (AntigravityPool, bool) {
	g, ok := antigravityPools[strings.ToLower(strings.Join(strings.Fields(pool), " "))]
	return g, ok
}

// WindowKind returns quota.KindFiveHour or quota.KindSevenDay for the ID
// of a window of an Antigravity pool or of a Claude group other than the
// main one (claudeWindows), and "" for another ID: the history knows a
// window no longer shown by its ID alone (quota.Kind), and these IDs do
// not tell their length.
func WindowKind(id string) string {
	if _, ok := claudeWindows[id]; ok {
		return quota.KindSevenDay
	}
	for _, g := range antigravityPools {
		switch id {
		case g.FiveHour:
			return quota.KindFiveHour
		case g.Weekly:
			return quota.KindSevenDay
		}
	}
	return ""
}

// antigravityInGroup reports whether a request for model counts against the
// quota group: Google counts the Gemini models in one pool, and the Claude
// and GPT models in the other. A model of neither family is in no group.
func antigravityInGroup(groupLabel, model string) bool {
	group, model := strings.ToLower(groupLabel), strings.ToLower(model)
	if strings.Contains(model, "gemini") {
		return strings.Contains(group, "gemini")
	}
	return (strings.Contains(model, "claude") || strings.Contains(model, "gpt")) &&
		(strings.Contains(group, "claude") || strings.Contains(group, "gpt"))
}

// antigravityCandidates orders the models of one quota group: Flash first
// for Gemini; Haiku, Sonnet, Opus and GPT-OSS for Claude / GPT.
func antigravityCandidates(groupLabel string, available []string) []string {
	noThinking := func(m string) bool { return !strings.Contains(m, "thinking") }
	group := strings.ToLower(groupLabel)
	var candidates []string
	for _, model := range available {
		if antigravityInGroup(groupLabel, model) && !strings.Contains(strings.ToLower(model), "image") {
			candidates = append(candidates, model)
		}
	}
	var out []string
	if strings.Contains(group, "gemini") {
		out = append(out, models.Newest(candidates, func(m string) bool { return strings.Contains(m, "flash") })...)
		out = append(out, models.Newest(candidates, func(m string) bool { return !strings.Contains(m, "pro") })...)
		out = append(out, models.Newest(candidates, func(m string) bool { return strings.Contains(m, "pro") })...)
	}
	if strings.Contains(group, "claude") || strings.Contains(group, "gpt") {
		scoped := models.Newest(candidates, func(string) bool { return true })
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
