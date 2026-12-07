package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// authEntry is an account the fake host lists. AuthIndex is its pin, and
// Note its Magpie label.
type authEntry struct {
	ID, AuthIndex, Name, Provider, Email, Note, User, Plan string
	Disabled                                               bool
}

func (a authEntry) account() host.Account {
	return host.Account{Pin: a.AuthIndex, Provider: a.Provider, Label: a.Note, Email: a.Email, User: a.User, Plan: a.Plan, On: !a.Disabled}
}

// httpRequest and httpResponse are the quota requests the fake vendor sees.
type httpRequest struct {
	Method  string
	URL     string
	Headers http.Header
	Body    []byte
}

type httpResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// usageRecord is a passive reading in the form of response headers.
type usageRecord struct {
	Provider        string
	AuthIndex       string
	ResponseHeaders http.Header
	RequestedAt     time.Time
}

// observeHeaders parses rec with its provider's header parser and queues it.
func observeHeaders(e *Engine, rec usageRecord) {
	p := providers.Lookup(rec.Provider)
	if p == nil || p.Headers == nil {
		return
	}
	e.ObservePassive(rec.AuthIndex, p.Headers(rec.ResponseHeaders, rec.RequestedAt), rec.RequestedAt)
}

// applyHeaders applies a passive reading of headers at once.
func applyHeaders(e *Engine, ctx context.Context, provider, authIndex string, at time.Time, header http.Header) {
	if at.IsZero() {
		at = e.now()
	}
	e.applyUsage(ctx, usageEvent{authIndex: authIndex, groups: providers.Lookup(provider).Headers(header, at), at: at})
}

// credentialFromFile reads a credential from the JSON the tests write for an
// account. The fingerprint hashes the refresh token, else the API key, else
// the access token.
func credentialFromFile(raw string) host.Credential {
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return host.Credential{}
	}
	str := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := data[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	cred := host.Credential{
		AccessToken: str("access_token"),
		AccountID:   str("account_id"),
		ProxyURL:    str("proxy_url"),
	}
	for _, key := range []string{"refresh_token", "api_key", "access_token"} {
		if value := str(key); value != "" {
			sum := sha256.Sum256([]byte(key + "\x00" + value))
			cred.Fingerprint = hex.EncodeToString(sum[:8])
			break
		}
	}
	return cred
}

// fingerprintOf is the fingerprint of the credential in raw.
func fingerprintOf(raw json.RawMessage) string { return credentialFromFile(string(raw)).Fingerprint }

// logHost records the log lines of the engine.
type logHost struct {
	*fakeHost
	mu    sync.Mutex
	lines []string
}

func (h *logHost) Log(level, message string, fields map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, fmt.Sprint(level, " ", message, " ", fields))
}

func (h *logHost) text() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.lines, "\n")
}

// claudeKeptURL is where the fake host takes the kept card of a Claude
// account from: KeptQuotas asks the http handler for it, as Magpie would
// have read it with Claude Code's /usage, and records the reading, so a
// test sets the reading and counts it with requestsTo. The body has the
// shape {"plan":"max","five_hour":{"utilization":30,"resets_at":"…"},
// "seven_day":{…},"seven_day_opus":{…}}, with "read_at" when the reading is
// not taken now and "read_error" for a card whose last reading failed; a
// status other than 200 is an account Magpie has no card of.
const claudeKeptURL = "magpie-kept:claude"

// claudeProfileURL stands for the profile request Lamplighter no longer
// sends; the fake host never sees it.
const claudeProfileURL = "https://vendor.invalid/claude-profile"

// claudeKeptCards are the kept cards of the Claude accounts that f.kept
// has none of, each read at now() after the handler answered.
func (f *fakeHost) claudeKeptCards(now func() time.Time) []host.KeptQuota {
	if f.keptOnly {
		return nil
	}
	var out []host.KeptQuota
	for _, entry := range f.auths {
		if entry.Provider != "claude" || entry.Disabled || f.http == nil || f.hasKept(entry.AuthIndex) {
			continue
		}
		r := httpRequest{Method: "GET", URL: claudeKeptURL, Headers: http.Header{"X-Pin": {entry.AuthIndex}}}
		f.requests = append(f.requests, r)
		f.mu.Unlock()
		resp := f.http(r)
		f.mu.Lock()
		if resp.StatusCode != 200 {
			continue
		}
		card, err := claudeKeptCard(entry.AuthIndex, resp.Body, now())
		if err != nil {
			panic(err)
		}
		out = append(out, card)
	}
	return out
}

func (f *fakeHost) hasKept(pin string) bool {
	for _, k := range f.kept {
		if k.Pin == pin {
			return true
		}
	}
	return false
}

func claudeKeptCard(pin string, body []byte, now time.Time) (host.KeptQuota, error) {
	type window struct {
		Utilization float64 `json:"utilization"`
		ResetsAt    string  `json:"resets_at"`
	}
	var v struct {
		Plan    string  `json:"plan"`
		Five    *window `json:"five_hour"`
		Seven   *window `json:"seven_day"`
		Opus    *window `json:"seven_day_opus"`
		ReadErr bool    `json:"read_error"`
		// ReadAt replaces now as the time of the reading.
		ReadAt string `json:"read_at"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return host.KeptQuota{}, err
	}
	win := func(w *window, id, label string, period time.Duration) quota.Window {
		out := quota.Window{ID: id, Label: label, Remaining: 100 - w.Utilization, Period: period}
		if w.ResetsAt != "" {
			out.Reset, _ = time.Parse(time.RFC3339, w.ResetsAt)
		}
		return out
	}
	main := quota.RawGroup{Key: "claude:main", SourceLabel: "Claude"}
	if v.Five != nil {
		main.Windows = append(main.Windows, win(v.Five, quota.WindowFiveHour, quota.LabelFiveHour, quota.FiveHours))
	}
	if v.Seven != nil {
		main.Windows = append(main.Windows, win(v.Seven, quota.WindowSevenDay, quota.LabelSevenDay, quota.SevenDays))
	}
	if v.ReadAt != "" {
		now, _ = time.Parse(time.RFC3339, v.ReadAt)
	}
	card := host.KeptQuota{Pin: pin, ReadAt: now, Plan: v.Plan, Unreadable: v.ReadErr}
	if len(main.Windows) > 0 {
		card.Groups = append(card.Groups, main)
	}
	if v.Opus != nil {
		card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:seven-day-opus", SourceLabel: "Claude",
			Windows: []quota.Window{win(v.Opus, "seven-day-opus", "7 Day Opus", quota.SevenDays)}})
	}
	return card, nil
}
