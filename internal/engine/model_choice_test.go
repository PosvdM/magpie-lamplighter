package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
)

// agyThirdParty is the key of the Claude / GPT group of the agy-cli
// account "4".
const agyThirdParty = "antigravity:4:antigravity:claude-and-gpt-models"

// agyModels is the gateway's list of the agy-cli provider, with a model of
// another provider.
var agyModels = []string{"agy-cli/gemini-3.8-flash-high", "agy-cli/claude-sonnet-4-6", "agy-cli/gpt-oss-120b", "claude/claude-haiku-4-5"}

// agyModelTarget returns the target key of agyHost with p applied to the
// Antigravity settings and both groups ignited.
func agyModelTarget(t *testing.T, e *Engine, key string, change func(p *config.Provider)) target {
	t.Helper()
	cfg := e.config()
	p := cfg.Provider("antigravity")
	p.Groups = []string{"Gemini", "Claude / GPT"}
	change(&p)
	cfg.Providers["antigravity"] = p
	e.Configure(cfg, nil)
	for _, candidate := range e.collectTargets(cfg) {
		if candidate.group.Key == key {
			return candidate
		}
	}
	t.Fatalf("missing the target %s", key)
	return target{}
}

// A configured model is sent only for the quota group it counts against,
// whether or not the model list can be read, and only with the provider of
// the account.
func TestModelOverrideStaysInItsQuotaGroup(t *testing.T) {
	perGroup := func(group, model string) func(*config.Provider) {
		return func(p *config.Provider) { p.Models = map[string]string{group: model} }
	}
	for _, tc := range []struct {
		name, key string
		change    func(*config.Provider)
		// sent is the gateway id of the request, empty when none may go out.
		sent string
	}{
		{"Claude model for Gemini", agyGemini, perGroup("Gemini", "claude-sonnet-4-6"), ""},
		{"Claude id for Gemini", agyGemini, perGroup("Gemini", "agy-cli/claude-sonnet-4-6"), ""},
		{"GPT-OSS for Gemini", agyGemini, perGroup("Gemini", "gpt-oss-120b"), ""},
		{"Gemini model for Claude / GPT", agyThirdParty, perGroup("Claude / GPT", "gemini-3.8-flash-high"), ""},
		{"Gemini model for the whole provider", agyThirdParty, func(p *config.Provider) { p.Model = "gemini-3.8-flash-high" }, ""},
		{"model of another provider", agyThirdParty, perGroup("Claude / GPT", "claude/claude-haiku-4-5"), ""},
		{"Gemini model for Gemini", agyGemini, perGroup("Gemini", "gemini-3.8-flash-high"), "agy-cli/gemini-3.8-flash-high"},
		{"Gemini id for Gemini", agyGemini, perGroup("Gemini", "agy-cli/gemini-3.8-flash-high"), "agy-cli/gemini-3.8-flash-high"},
		{"Claude model for Claude / GPT", agyThirdParty, perGroup("Claude / GPT", "claude-sonnet-4-6"), "agy-cli/claude-sonnet-4-6"},
		{"GPT-OSS id for Claude / GPT", agyThirdParty, perGroup("Claude / GPT", "agy-cli/gpt-oss-120b"), "agy-cli/gpt-oss-120b"},
	} {
		for _, listed := range []bool{true, false} {
			for _, manual := range []bool{true, false} {
				name := tc.name + "/list unavailable"
				if listed {
					name = tc.name + "/listed"
				}
				if manual {
					name += "/manual"
				}
				t.Run(name, func(t *testing.T) {
					c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
					h, e := agyHost(t, c)
					h.listModels = func() ([]string, error) {
						if !listed {
							return nil, errors.New("gateway down")
						}
						return agyModels, nil
					}
					chosen := agyModelTarget(t, e, tc.key, tc.change)
					err := e.igniteTarget(context.Background(), e.config(), chosen, manual)
					if tc.sent == "" {
						if len(h.executed) != 0 || !errors.Is(err, ignite.ErrNoModel) {
							t.Fatalf("executed %+v, error %v", h.executed, err)
						}
						return
					}
					if err != nil || len(h.executed) != 1 || h.executed[0].Model != tc.sent {
						t.Fatalf("executed %+v, error %v", h.executed, err)
					}
				})
			}
		}
	}
}

// Without a model list, the last working model is used only when it counts
// against the target's quota group: state.json can hold one that a
// configured model of another group left there.
func TestModelLastWorkingStaysInItsQuotaGroup(t *testing.T) {
	for _, tc := range []struct{ key, last, sent string }{
		{agyGemini, "agy-cli/gemini-3.8-flash-high", "agy-cli/gemini-3.8-flash-high"},
		{agyGemini, "gemini-3.8-flash-high", "gemini-3.8-flash-high"},
		{agyGemini, "agy-cli/claude-sonnet-4-6", ""},
		{agyThirdParty, "agy-cli/claude-sonnet-4-6", "agy-cli/claude-sonnet-4-6"},
		{agyThirdParty, "agy-cli/gemini-3.8-flash-high", ""},
		{agyThirdParty, "claude/claude-haiku-4-5", ""},
	} {
		t.Run(tc.key+"/"+tc.last, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
			h, e := agyHost(t, c)
			h.listModels = func() ([]string, error) { return nil, errors.New("gateway down") }
			chosen := agyModelTarget(t, e, tc.key, func(*config.Provider) {})
			e.state.Target(tc.key).LastModel = tc.last
			err := e.igniteTarget(context.Background(), e.config(), chosen, false)
			if tc.sent == "" {
				if len(h.executed) != 0 || err == nil || !strings.Contains(err.Error(), "读取模型列表失败") {
					t.Fatalf("executed %+v, error %v", h.executed, err)
				}
				return
			}
			if err != nil || len(h.executed) != 1 || h.executed[0].Model != tc.sent {
				t.Fatalf("executed %+v, error %v", h.executed, err)
			}
		})
	}
}

// A model list the gateway refuses with a hard status pauses the target
// until the next slot, which tries it again, and is no credential problem
// or rate limit of the account.
func TestModelListRefusalWaitsForTheNextSlot(t *testing.T) {
	key := "claude:3:claude:main"
	for _, status := range []int{401, 403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
			h := claudeIgnitionHost(c, nil)
			reads, down := 0, true
			h.listModels = func() ([]string, error) {
				reads++
				if down {
					return nil, &host.Error{Method: "GET /v1/models", Code: "gateway_http_error", Message: "refused", Status: status}
				}
				return gatewayList, nil
			}
			e, _ := newTestEngine(t, h, c)
			ctx := context.Background()
			cfg := e.config()
			cfg.Providers["codex"] = config.Provider{Monitor: false}
			e.Configure(cfg, nil)
			e.poll(ctx, cfg, c.t, "", false)
			e.performDue(ctx, cfg)
			ts := e.state.Target(key)
			next := time.Date(2026, 10, 4, 17, 0, 0, 0, shanghai)
			if reads != 1 || ts.ConsecutiveFailures != 1 || !epochTime(ts.CircuitOpenUntilEpoch).Equal(next) {
				t.Fatalf("list read %d times, target state %+v", reads, ts)
			}
			if problem := e.state.Credentials["3"]; e.credentialBlocked("3") || problem != nil {
				t.Fatalf("taken as a problem of the account: %+v", problem)
			}
			for _, ev := range e.Status().Events {
				if ev.Kind == "credential_invalid" || ev.Params["reason"] != "" {
					t.Fatalf("event %+v", ev)
				}
			}
			// The rest of the slot sends nothing.
			c.add(5 * time.Minute)
			e.performDue(ctx, cfg)
			if reads != 1 || len(h.executed) != 0 {
				t.Fatalf("retried within the slot: list read %d times, executed %+v", reads, h.executed)
			}
			down = false
			c.t = next
			e.performDue(ctx, cfg)
			if len(h.executed) != 1 || ts.ConsecutiveFailures != 0 {
				t.Fatalf("the next slot: executed %+v, target state %+v", h.executed, ts)
			}
		})
	}
}

// A model disabled in the account is left out for the next candidate and
// does not count as a suspended account; a suspension does, and asks for
// no other model.
func TestModelDisabledInAccountIsNoSuspension(t *testing.T) {
	key := "claude:3:claude:main"
	for _, tc := range []struct {
		name, body string
		suspended  bool
	}{
		{"model", `{"error":{"code":403,"message":"Model claude-haiku-4-5 is disabled in this account.","status":"PERMISSION_DENIED"}}`, false},
		{"TOS code", `{"error":{"code":403,"message":"This service has been disabled in this account.","details":[{"reason":"TOS_VIOLATION"}]}}`, true},
		{"TOS message", `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service."}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
			h := claudeIgnitionHost(c, &host.Error{Code: "gateway_http_error", Message: tc.body, Status: 403})
			e, _ := newTestEngine(t, h, c)
			cfg := e.config()
			cfg.Providers["codex"] = config.Provider{Monitor: false}
			e.Configure(cfg, nil)
			e.poll(context.Background(), cfg, c.t, "", false)
			e.performDue(context.Background(), cfg)
			ts := e.state.Target(key)
			if tc.suspended {
				if len(h.executed) != 1 || !e.credentialBlocked("3") {
					t.Fatalf("executed %+v, state %+v", h.executed, ts)
				}
				return
			}
			if len(h.executed) != 2 || e.credentialBlocked("3") || ts.ConsecutiveFailures != 0 || ts.LastModel != "claude-3-5-haiku-20241022" {
				t.Fatalf("executed %+v, state %+v", h.executed, ts)
			}
		})
	}
}

// A model disabled in the account is sorted alike when the gateway reports
// it in the stream: only the fixed wording is kept, and another status or
// code decides before it.
func TestModelDisabledInStream(t *testing.T) {
	const said = `"message":"SECRET Model x is disabled in this account."`
	for _, tc := range []struct {
		name, detail string
		status       int
		rejected     bool
	}{
		{"status 403", `{"code":403,` + said + `}`, 403, true},
		{"status 400", `{"code":400,` + said + `}`, 400, true},
		{"no status", `{` + said + `}`, 403, true},
		{"generic code", `{"type":"api_error",` + said + `}`, 403, true},
		{"permission code", `{"type":"permission_error",` + said + `}`, 403, true},
		{"rate limit code", `{"type":"rate_limit_error",` + said + `}`, 429, false},
		{"authentication code", `{"type":"authentication_error",` + said + `}`, 401, false},
		{"status 503", `{"code":503,` + said + `}`, 503, false},
		{"rate limit words", `{"type":"api_error","message":"SECRET rate limit, disabled in this account"}`, 429, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := streamErrorText(`{"error":` + tc.detail + `}`)
			if host.StatusOf(err) != tc.status || ignite.ModelRejected(err) != tc.rejected ||
				failure.Diagnose(err).Reason == failure.ReasonSuspended || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("error %v, rejected %v, diagnosis %+v", err, ignite.ModelRejected(err), failure.Diagnose(err))
			}
			if kept := strings.Contains(err.Error(), "disabled in this account"); kept != tc.rejected {
				t.Fatalf("error %v", err)
			}
		})
	}
	// Evidence of a suspension decides first.
	for _, detail := range []string{
		`{"code":403,` + said + `,"details":[{"reason":"TOS_VIOLATION"}]}`,
		`{"code":403,"message":"SECRET This service has been disabled in this account for violation of Terms of Service."}`,
	} {
		err := streamErrorText(`{"error":` + detail + `}`)
		if failure.Diagnose(err).Reason != failure.ReasonSuspended || ignite.ModelRejected(err) || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("error %v, diagnosis %+v", err, failure.Diagnose(err))
		}
	}
}
