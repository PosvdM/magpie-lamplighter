package providers

import "strings"

// Plan is the subscription of an account, as the page shows it, and its
// default weight in the total of several accounts: the size of its quota
// relative to the cheapest paid plan of the service.
type Plan struct {
	Name   string
	Weight float64
}

// PlanOf returns the plan of an account of provider from the raw plan value
// stored for it, or an empty plan of weight 1 when the value is unknown.
func PlanOf(provider, raw string) Plan {
	if p := Lookup(provider); p != nil && p.Plan != nil && raw != "" {
		return p.Plan(raw)
	}
	return Plan{Weight: 1}
}

// SamePlan reports whether from and to, names of plans of an account of
// provider (Plan.Name), name the same plan. A Claude "Max" is the name
// of a Max tier that states no multiple, as state.json of versions up to
// 0.1.12 may hold; it does not tell 5x from 20x, so it is the same as
// "Max 5x" and "Max 20x", the names Magpie's kept card gives a Max
// account.
func SamePlan(provider, from, to string) bool {
	if from == to {
		return true
	}
	return provider == "claude" && from == "Max" && strings.HasPrefix(to, "Max ")
}

// codexPlans maps plan_type to the names the Codex CLI shows (see
// codex-rs/tui/src/subscription.rs) and to the price of the plan divided by
// the $20 of Plus. Business and Enterprise seats have the quota of Plus.
// Free and Go get a tenth of it.
var codexPlans = map[string]Plan{
	"free":                            {"Free", 0.1},
	"go":                              {"Go", 0.1},
	"plus":                            {"Plus", 1},
	"prolite":                         {"Pro $100", 5},
	"pro":                             {"Pro $200", 10},
	"promax":                          {"Pro $500", 25},
	"team":                            {"Business", 1},
	"self_serve_business_usage_based": {"Business", 1},
	"self_serve_business_prolite":     {"Business Premium", 5},
	"business":                        {"Enterprise", 1},
	"enterprise":                      {"Enterprise", 1},
	"ent26":                           {"Enterprise", 1},
	"enterprise_cbp_automation":       {"Enterprise", 1},
	"enterprise_cbp_usage_based":      {"Enterprise", 1},
	"edu":                             {"Edu", 1},
	"edu_plus":                        {"Edu Plus", 1},
	"edu_pro":                         {"Edu Pro", 1},
}

// codexPlan names a plan_type of the Codex usage response. An unknown value
// keeps its own name.
func codexPlan(raw string) Plan {
	if plan, ok := codexPlans[strings.ToLower(raw)]; ok {
		return plan
	}
	return Plan{Name: raw, Weight: 1}
}

// claudePlans maps the plan of Magpie's kept quota card of a Claude
// account (claudePlanShown in Magpie's internal/provider/account.go) to
// its name and its weight, the official multiple of Pro: Magpie calls Max
// 5x "max" and Max 20x "ultra". Team and Enterprise seats count as Pro.
var claudePlans = map[string]Plan{
	"pro":        {"Pro", 1},
	"max":        {"Max 5x", 5},
	"ultra":      {"Max 20x", 20},
	"team":       {"Team", 1},
	"enterprise": {"Enterprise", 1},
}

// claudePlan names the raw plan of a Claude account: the plan of Magpie's
// kept quota card (claudePlans), whose unknown values keep their own name.
// state.json of versions up to 0.1.12 holds the organization type and rate
// limit tier of the OAuth profile joined by a space, such as "claude_max
// default_claude_max_20x"; they are named the same, so that the first card
// after an upgrade is no plan change. A Max tier that states no multiple
// counts as 5x, the smaller one.
func claudePlan(raw string) Plan {
	if plan, ok := claudePlans[strings.ToLower(strings.TrimSpace(raw))]; ok {
		return plan
	}
	kind, tier, _ := strings.Cut(strings.ToLower(strings.TrimSpace(raw)), " ")
	switch kind {
	case "claude_pro":
		return Plan{Name: "Pro", Weight: 1}
	case "claude_max":
		switch {
		case strings.Contains(tier, "20x"):
			return Plan{Name: "Max 20x", Weight: 20}
		case strings.Contains(tier, "5x"):
			return Plan{Name: "Max 5x", Weight: 5}
		}
		return Plan{Name: "Max", Weight: 5}
	case "claude_team":
		return Plan{Name: "Team", Weight: 1}
	case "claude_enterprise":
		return Plan{Name: "Enterprise", Weight: 1}
	}
	if strings.HasPrefix(kind, "claude_") {
		return Plan{Name: kind, Weight: 1}
	}
	return Plan{Name: strings.TrimSpace(raw), Weight: 1}
}

// antigravityPlan names the plan of an Antigravity account as Magpie's
// account list states it: the name of the account's Code Assist tier, such
// as "Google AI Pro", which is named after its last part ("Pro"), or
// "Antigravity Starter Quota", the tier of an account without a paid plan
// ("Free"). The tier ids "g1-pro-tier" and "free-tier" are named the same
// way. Google publishes no multiple between the tiers, so all weigh 1. An
// unknown value keeps its own name.
func antigravityPlan(raw string) Plan {
	text := strings.Join(strings.Fields(raw), " ")
	id := strings.ToLower(text)
	switch {
	case id == "free-tier" || id == "antigravity starter quota":
		return Plan{Name: "Free", Weight: 1}
	case strings.HasPrefix(id, "google ai ") && len(text) > len("google ai "):
		return Plan{Name: text[len("google ai "):], Weight: 1}
	}
	if name, ok := strings.CutPrefix(id, "g1-"); ok {
		if name, ok = strings.CutSuffix(name, "-tier"); ok && name != "" {
			return Plan{Name: strings.ToUpper(name[:1]) + name[1:], Weight: 1}
		}
	}
	return Plan{Name: text, Weight: 1}
}
