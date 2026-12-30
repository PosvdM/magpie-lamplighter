// Package providers describes the services Lamplighter monitors. Each
// service, in its own file, says how to read its quota, which response
// headers carry quota, and how to ignite its 5-hour window.
//
// Active reads of Codex call the vendor usage endpoint with the account's
// own token. Claude and Antigravity have no Fetch: their quota comes only
// from Magpie (Kept), Lamplighter reads no Claude credential and sends
// Google no request. Magpie reads an Antigravity account only when asked
// (ReadWhenAsked). Headers parses the rate-limit headers of a Codex
// ignition response.
package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// Provider is one service.
type Provider struct {
	// ID is the provider name in the config, in quota group keys and on the
	// page, such as "codex".
	ID string
	// Aliases are other names Magpie uses for the provider of an account.
	Aliases []string
	// Title is the display name, such as "GPT".
	Title string
	// Monitor and Ignite are the default settings.
	Monitor bool
	Ignite  bool
	// Fetch reads the quota windows of one credential. It is nil for a
	// provider whose vendor Lamplighter does not ask (Claude, Antigravity).
	Fetch func(ctx context.Context, doer quota.Doer, cred Credential, now time.Time) ([]quota.RawGroup, error)
	// Kept marks a provider whose quota comes only from Magpie: its kept
	// quota (GET /v1/magpie/quotas?kept=1) and the refreshes Magpie runs
	// (POST /v1/magpie/quotas/refresh). Lamplighter reads no credential of
	// its accounts and sends its vendor no request. Claude is one: Magpie
	// reads Claude only through Claude Code. Antigravity is another.
	Kept bool
	// ReadWhenAsked marks a Kept provider whose accounts Magpie reads only
	// when asked (Magpie's UsageReadWhenAsked in
	// internal/provider/agy_asked.go): Antigravity's agy-cli, read through
	// agy's own /usage, which sends Google a request. Lamplighter asks for
	// such a reading only when the user refreshes the one account on the
	// page: never on a schedule, for a refresh of all accounts or through
	// MCP. Its accounts have the provider's Groups whether or not Magpie
	// has read them, and are ignited by the reset of their 5-hour window
	// when a reading tells it, otherwise by their last successful
	// ignition.
	ReadWhenAsked bool
	// Headers reads quota windows from the response headers of a model
	// request. It is nil when the provider sends no quota in its headers.
	Headers func(header http.Header, now time.Time) []quota.RawGroup
	// Plan names the raw plan value of an account: RawGroup.Plan of an
	// active query, the plan of Magpie's kept quota card (Kept), or for an
	// account whose usage Magpie withholds the plan of Magpie's account
	// list. It is nil when the provider reports no plan.
	Plan func(raw string) Plan
	// Ignition is nil when the provider cannot be ignited.
	Ignition *Ignition
	// Groups are the quota groups of every account of a provider read only
	// when asked (ReadWhenAsked), or whose usage Magpie withholds
	// (UsageWithheld), by key without the provider and account prefix and
	// by SourceLabel, without windows: ignition needs them as targets also
	// when no reading gives the account its groups.
	Groups []quota.RawGroup
	// KeptGroups are the quota groups Magpie's kept card can give an
	// account of a Kept provider, by key and SourceLabel, without windows.
	// The first is the main group, which every account has and whose
	// windows include the 5-hour window. They give the groups of an
	// account Magpie cannot read when Lamplighter has no reading of it,
	// as after a restart.
	KeptGroups []quota.RawGroup
}

// Ignition describes the ignition request of a provider.
type Ignition struct {
	// Protocol is the gateway request format of the body; see host.ModelRequest.
	Protocol string
	// Body returns the request body for model.
	Body func(model string) map[string]any
	// Candidates returns the models to try for a quota group, in order.
	Candidates func(group string, available []string) []string
	// InGroup reports whether a request for model counts against the quota
	// group. It is nil when every model of the provider does.
	InGroup func(group, model string) bool
	// Hint describes the automatic model choice in the settings.
	Hint Text
	// HintGroup is the quota group whose first candidate the settings show.
	HintGroup string
	// Groups are the quota groups the settings offer as checkboxes, with
	// GroupsHint below them, and DefaultGroups those ignited by default.
	// With Groups, the configured groups list names the checked ones: an
	// empty list ignites none, and an absent one keeps DefaultGroups.
	// Without Groups, an empty or absent list ignites every group of the
	// provider.
	Groups        []string
	GroupsHint    Text
	DefaultGroups []string
}

// Text is a user-facing text in Chinese and English.
type Text struct {
	Zh string `json:"zh"`
	En string `json:"en"`
}

var registry = []*Provider{codex, claude, antigravity}

// All returns the providers in display order.
func All() []*Provider { return registry }

// IDs returns the provider IDs in display order.
func IDs() []string {
	out := make([]string, 0, len(registry))
	for _, p := range registry {
		out = append(out, p.ID)
	}
	return out
}

// Lookup returns the provider for a provider name from Magpie or the config,
// or nil when Lamplighter does not support it.
func Lookup(name string) *Provider {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")
	for _, p := range registry {
		if p.ID == name {
			return p
		}
		for _, alias := range p.Aliases {
			if alias == name {
				return p
			}
		}
	}
	return nil
}

// Rank returns the display position of a provider.
func Rank(id string) int {
	for i, p := range registry {
		if p.ID == id {
			return i
		}
	}
	return len(registry)
}

// Title returns the display name of provider.
func Title(provider string) string {
	if p := Lookup(provider); p != nil {
		return p.Title
	}
	if provider == "" {
		return ""
	}
	return strings.ToUpper(provider[:1]) + provider[1:]
}

// groupOrder lists quota groups in the order the page shows them: the main
// group of each service, then the separately counted ones. Other groups
// follow.
var groupOrder = []string{"Claude", "GPT", "Gemini", "Fable", "Claude / GPT"}

// GroupOrder returns the display order of quota groups by source label.
func GroupOrder() []string { return groupOrder }

// GroupRank returns the display position of a quota group.
func GroupRank(sourceLabel string) int {
	for i, label := range groupOrder {
		if label == sourceLabel {
			return i
		}
	}
	return len(groupOrder)
}

// usageWithheld are the Magpie providers whose usage Magpie never reads:
// the withdrawn antigravity plugin. GET /v1/magpie/accounts carries no
// mark of it, so the ids are listed here. Magpie reads Antigravity's
// agy-cli and agy-tui only when asked (Provider ReadWhenAsked); their
// cards are in GET /v1/magpie/quotas?kept=1.
var usageWithheld = map[string]bool{"antigravity": true}

// UsageWithheld reports whether Magpie reads no usage of the accounts of
// its provider hostProvider (usageWithheld). Lamplighter then neither
// reads their quota nor asks Magpie to refresh it.
func UsageWithheld(hostProvider string) bool {
	return usageWithheld[strings.ToLower(strings.TrimSpace(hostProvider))]
}

// Fetch reads the quota windows of one credential.
func Fetch(ctx context.Context, p *Provider, doer quota.Doer, cred Credential, now time.Time) ([]quota.RawGroup, error) {
	if p.Fetch == nil {
		return nil, fmt.Errorf("Lamplighter 不向 %s 查询额度", p.Title)
	}
	if cred.AccessToken == "" {
		return nil, errors.New("凭证文件中没有 access_token")
	}
	return p.Fetch(ctx, doer, cred, now)
}

// TriggerPrompt is the only content of an ignition request.
const TriggerPrompt = "Reply with only OK. Do not think, do not use tools, do not do anything else."

// Request returns the entry protocol and body of the ignition request.
func Request(p *Provider, model string) (string, []byte, error) {
	if p.Ignition == nil {
		return "", nil, errors.New("不支持点火的 provider: " + p.ID)
	}
	body, err := json.Marshal(p.Ignition.Body(model))
	if err != nil {
		return "", nil, err
	}
	return p.Ignition.Protocol, body, nil
}

// Candidates returns the models to try, in order, for one ignition target.
// group is the quota group, such as "Gemini" or "Claude / GPT" for
// Antigravity. A configured override is the only candidate; it must exist in
// available and belong to group (CheckGroup).
func Candidates(p *Provider, group, override string, available []string) ([]string, error) {
	if override != "" {
		for _, model := range available {
			if model != override {
				continue
			}
			if err := CheckGroup(p, group, override); err != nil {
				return nil, err
			}
			return []string{override}, nil
		}
		return nil, fmt.Errorf("指定点火模型 %s 不在 Magpie 模型列表中", override)
	}
	var out []string
	if p.Ignition != nil {
		out = models.Unique(p.Ignition.Candidates(group, available))
	}
	if len(out) == 0 {
		return nil, errors.New("Magpie 模型列表中没有适合该账号的点火模型")
	}
	return out, nil
}

// CheckGroup returns an error when a request for model, a name without the
// Magpie provider, would count against another quota group of p than group.
func CheckGroup(p *Provider, group, model string) error {
	if p.Ignition == nil || p.Ignition.InGroup == nil || p.Ignition.InGroup(group, model) {
		return nil
	}
	return fmt.Errorf("点火模型 %s 不属于 %s 额度组", model, group)
}

// chatBody is an OpenAI chat completion request for model.
func chatBody(model string, extra map[string]any) map[string]any {
	body := map[string]any{
		"model":    model,
		"messages": []any{map[string]any{"role": "user", "content": TriggerPrompt}},
		"stream":   true,
	}
	for key, value := range extra {
		body[key] = value
	}
	return body
}
