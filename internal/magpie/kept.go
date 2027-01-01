package magpie

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
)

const (
	// keptPath is Magpie's last readings, read with no vendor asked
	// (provider.KeptQuotaReport).
	keptPath = "/v1/magpie/quotas?kept=1"
	// refreshPath reads cards again (quotaCardsRefresh); the gateway reads
	// one card at most once in 30 seconds and waits at most 30 seconds.
	refreshPath = "/v1/magpie/quotas/refresh"
)

// keptQuota is one card of GET /v1/magpie/quotas (provider.Quota). Magpie
// marks the card of an account it reads only when asked with
// readWhenAsked; Lamplighter tells such an account by its provider
// (providers.Provider ReadWhenAsked).
type keptQuota struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	User     string `json:"user"`
	From     string `json:"from"`
	// Plan is the account's plan as Magpie names it, such as "max" for
	// a Claude account (claudePlanShown).
	Plan    string       `json:"plan"`
	Windows []keptWindow `json:"windows"`
	ReadAt  *time.Time   `json:"readAt"`
	// AsOf is set on an earlier reading kept in place of one that failed,
	// with ReadError or ReadDeferred; Error is why the reading failed
	// when none is kept.
	AsOf         *time.Time `json:"asOf"`
	ReadDeferred bool       `json:"readDeferred"`
	ReadError    string     `json:"readError"`
	Error        string     `json:"error"`
}

// keptWindow is one window of a card (provider.QuotaSpan).
type keptWindow struct {
	Name      string     `json:"name"`
	Used      *float64   `json:"used"`
	ResetsAt  *time.Time `json:"resetsAt"`
	Text      bool       `json:"text"`
	Unlimited bool       `json:"unlimited"`
	Lane      string     `json:"lane"`
	Balance   *float64   `json:"balance"`
	// ResetSecs is the reset in seconds, which a card of POST
	// /v1/magpie/quotas/refresh (provider.QuotaWindow) may give instead
	// of resetsAt. GET /v1/magpie/quotas turns it into resetsAt from the
	// time it answers (quotaReport), and keptOf does the same.
	ResetSecs int64 `json:"resetSecs"`
	// Pool is the Antigravity quota pool the window draws on, such as
	// "Gemini" (keptAgy).
	Pool string `json:"pool"`
	// NotReadSince is set on a window of a reading whose reset has passed
	// since it was read: that reset. Magpie then gives used 0 and no
	// resetsAt (elapsed in its internal/provider/subscription_usage.go).
	// keptAgy reads it into quota.Window Elapsed.
	NotReadSince *time.Time `json:"notReadSince"`
}

// KeptQuotas returns Magpie's last readings of the Codex, Claude and
// agy-cli accounts that are switched on, with the plan each card names. A card that does not decode or convert is
// logged and left out; the other cards are returned. The call, with the
// account list it reads, ends within keptTimeout.
func (h *Host) KeptQuotas(ctx context.Context) ([]host.KeptQuota, error) {
	ctx, cancel := context.WithTimeout(ctx, keptTimeout)
	defer cancel()
	var resp struct {
		Data *[]json.RawMessage `json:"data"`
	}
	if err := h.gatewayJSON(ctx, http.MethodGet, keptPath, &resp); err != nil {
		return nil, err
	}
	if resp.Data == nil {
		return nil, fmt.Errorf("GET %s: %w: no data list", routeOf(keptPath), host.ErrFormat)
	}
	listed, err := h.listAccounts(ctx)
	if err != nil {
		return nil, err
	}
	on := map[string]listedAccount{}
	for _, a := range listed {
		if a.Kind == "account" && a.On != nil && *a.On {
			on[a.Provider+"\n"+accountKey(a.User)] = a
		}
	}
	cards, bad := decodeCards[keptQuota](*resp.Data)
	h.noteBadCards(listed, bad)
	out := []host.KeptQuota{}
	for _, q := range cards {
		if q.Kind != "subscription" || q.From != "" {
			continue
		}
		a, found := on[q.Provider+"\n"+accountKey(q.User)]
		if !found || strings.TrimSpace(q.User) == "" {
			continue
		}
		k, ok, err := keptOf(q, a.Pin, now())
		h.noteCardError(a.Pin, err)
		if ok && err == nil {
			out = append(out, k)
		}
	}
	return out, nil
}

// cardID is what tells whose a card is, read from a card that may not
// decode as a whole.
type cardID struct {
	Provider string `json:"provider"`
	Kind     string `json:"kind"`
	User     string `json:"user"`
	From     string `json:"from"`
}

// badCard is a card that does not decode: its index in the list, whose it
// is when that can be read, and the error.
type badCard struct {
	cardID
	index int
	err   error
}

// name names b in the log when it belongs to no account switched on: by
// provider and masked account name, else by its place in the list.
func (b badCard) name() string {
	if b.Provider != "" && b.User != "" {
		return b.Provider + " " + maskEmail(b.User)
	}
	return fmt.Sprintf("card %d", b.index+1)
}

// decodeCards decodes each card of raw on its own, so that a card of
// another shape, such as one with a readAt that is no time or a used
// given as text, costs only itself. The cards that decode are returned
// in their order; each of the others is a badCard, its error wrapping
// host.ErrFormat. A card of a provider whose usage Magpie withholds
// (providers.UsageWithheld), the withdrawn antigravity plugin, is left
// out before it is decoded: Lamplighter reads none of it, so its shape
// is no error.
func decodeCards[T any](raw []json.RawMessage) ([]T, []badCard) {
	out := make([]T, 0, len(raw))
	var bad []badCard
	for i, r := range raw {
		if withheldCard(r) {
			continue
		}
		var card T
		if err := json.Unmarshal(r, &card); err != nil {
			b := badCard{index: i, err: fmt.Errorf("%w: %v", host.ErrFormat, err)}
			_ = json.Unmarshal(r, &b.cardID)
			bad = append(bad, b)
			continue
		}
		out = append(out, card)
	}
	return out, bad
}

// withheldCard reports whether the card r is of a provider whose usage
// Magpie withholds. Only its provider is read: a field of another type
// elsewhere in the card does not keep the provider from decoding.
func withheldCard(r json.RawMessage) bool {
	var id struct {
		Provider string `json:"provider"`
	}
	_ = json.Unmarshal(r, &id)
	return providers.UsageWithheld(id.Provider)
}

// noteBadCards logs each of bad, cards that do not decode, as
// noteCardError does: by the pin of the listed account it belongs to, else
// by its name.
func (h *Host) noteBadCards(listed []listedAccount, bad []badCard) {
	for _, b := range bad {
		name := b.name()
		for _, a := range listed {
			if b.isCardOf(a) {
				name = a.Pin
				break
			}
		}
		h.noteCardError(name, b.err)
	}
}

// ownBadCard is the card of a among bad, nil for none.
func ownBadCard(bad []badCard, a listedAccount) *badCard {
	for i := range bad {
		if bad[i].isCardOf(a) {
			return &bad[i]
		}
	}
	return nil
}

// isCardOf reports whether the card b would be the subscription card of a
// (cardIndex).
func (b badCard) isCardOf(a listedAccount) bool {
	return cardIndex([]cardState{{Provider: b.Provider, Kind: b.Kind, User: b.User, From: b.From}}, a) == 0
}

// noteCardError logs err, the error of converting the kept card of the
// account pin, when it differs from the last one logged for the account:
// KeptQuotas runs every minute, and a card keeps its format until Magpie
// reads the account again. A nil err forgets the last one.
func (h *Host) noteCardError(pin string, err error) {
	text := ""
	if err != nil {
		text = fmt.Sprintf("GET %s: %s: %v", routeOf(keptPath), pin, err)
	}
	h.mu.Lock()
	last := h.cardErrors[pin]
	if text == "" {
		delete(h.cardErrors, pin)
	} else {
		if h.cardErrors == nil {
			h.cardErrors = map[string]string{}
		}
		h.cardErrors[pin] = text
	}
	h.mu.Unlock()
	if text != "" && text != last {
		h.Log("warn", "跳过 Magpie 额度记录中格式不对的卡："+text, nil)
	}
}

// keptOf converts the card q of the account pin into a KeptQuota; ok is
// false for a card of a provider other than Codex, Claude and agy-cli:
// Lamplighter loads no account of another, such as agy-tui. A window that
// tells its reset only in seconds (ResetSecs) is placed from at, the time
// of the answer. The KeptQuota carries the card's plan, and is Unreadable
// with the card's reason when the card says that Magpie's last attempt to
// read the account failed (readError, error).
//
// A card without a reading time or windows Lamplighter reads is no
// KeptQuota (ok false), unless it is Unreadable: then it is one without
// groups, which tells that Magpie has no reading it stands by. Magpie
// gives such a card for an account it never read, and for one whose
// sign-in Claude refused, whose earlier reading it no longer shows. An
// agy-cli card without a reading time, windows or failure, as Magpie
// gives for an account it has not been asked to read yet ("not read yet:
// magpie reads allowances only when you ask", errAgyNotAsked in its
// internal/provider/agy_asked.go), is a KeptQuota marked NotRead. An
// agy-cli card with windows but no reading time is checked as any, and
// is a format error unless it says that Magpie failed to read the
// account, when it is one without groups. A
// Claude card with a reading time, no failure and no window Lamplighter
// reads, such as one with only a weekly window of a model Lamplighter
// does not know, is a KeptQuota without groups: a reading that the
// account has none of its windows.
func keptOf(q keptQuota, pin string, at time.Time) (k host.KeptQuota, ok bool, err error) {
	if q.Provider != "codex" && q.Provider != "claude" && q.Provider != agyCLI {
		return host.KeptQuota{}, false, nil
	}
	unreadable := host.KeptQuota{Pin: pin, Plan: strings.TrimSpace(q.Plan), Unreadable: true, Reason: cardReason(q)}
	unreadable.SignInRequired = unreadable.Reason != "" && cardSignIn(q)
	unreadable.UsageRefused = unreadable.Reason != "" && cardUsageRefused(q)
	readAt := q.ReadAt
	if readAt == nil {
		readAt = q.AsOf
	}
	ws := make([]keptWindow, len(q.Windows))
	for i, w := range q.Windows {
		if w.ResetsAt == nil && w.ResetSecs > 0 {
			reset := at.Add(time.Duration(w.ResetSecs) * time.Second)
			w.ResetsAt = &reset
		}
		ws[i] = w
	}
	if readAt == nil || readAt.IsZero() {
		if q.Provider == agyCLI && len(ws) > 0 {
			// Windows without a reading time: they are checked as any, and
			// cannot be applied. Without a failure to show instead, the
			// card is not the one Magpie gives an account it has not read.
			if _, err := keptAgy(ws); err != nil {
				return host.KeptQuota{}, false, err
			}
			if unreadable.Reason == "" {
				return host.KeptQuota{}, false, fmt.Errorf("%w: the card has windows but no reading time", host.ErrFormat)
			}
		}
		if q.Provider == agyCLI && unreadable.Reason == "" {
			return host.KeptQuota{Pin: pin, Plan: unreadable.Plan, NotRead: true}, true, nil
		}
		return unreadable, unreadable.Reason != "", nil
	}
	var groups []quota.RawGroup
	switch q.Provider {
	case "codex":
		groups, err = keptCodex(ws)
	case agyCLI:
		groups, err = keptAgy(ws)
	default:
		groups, err = keptClaude(ws)
	}
	if err != nil {
		return host.KeptQuota{}, false, err
	}
	reason := cardReason(q)
	if len(groups) == 0 && (q.Provider != "claude" || reason != "") {
		return unreadable, unreadable.Reason != "", nil
	}
	return host.KeptQuota{Pin: pin, Groups: groups, ReadAt: readAt.UTC(), Plan: strings.TrimSpace(q.Plan),
		Unreadable: reason != "", Reason: reason, SignInRequired: reason != "" && cardSignIn(q), UsageRefused: reason != "" && cardUsageRefused(q)}, true, nil
}

// agyUsageRefused is how the agy-cli plugin words a usage read that agy's
// usage command refused for an account agy acp names a tier for
// (servedIneligible in its index.mjs), up to the plan it may name. The
// page matches the same words (agyQuotaHint in internal/web/page.js). The
// plugin words every other failure otherwise: a sign-in that is gone, a
// disabled account, one to verify, one Google does not serve.
const agyUsageRefused = "agy's usage command reports that this account is not eligible for Antigravity, while agy acp names a tier for it"

// cardUsageRefused reports whether the error of q that cardReason gives is
// agyUsageRefused. It reads the card's own text, before shortReason cuts
// it.
func cardUsageRefused(q keptQuota) bool {
	if q.Provider != agyCLI {
		return false
	}
	text := q.Error
	if q.ReadError != "" && !q.ReadDeferred && !notReadYet(q.ReadError) {
		text = q.ReadError
	}
	return strings.Contains(text, agyUsageRefused)
}

// signInWords are Magpie's words, and those of Claude Code it passes on,
// that an account's sign-in is gone and has to be made again in Magpie
// (ClaudeSignInRequired and the lapses claudeAuthLapse, claudeLogoutLapse,
// claudeGoneLapse and claudeSignInAgain in Magpie's
// internal/provider/claude_auth.go and claude_dirs.go). They are matched
// without regard to case. Magpie's words for a failure of the moment, such
// as "Claude Code's /usage is temporarily unavailable" or Claude Code's
// "Authentication error · This may be a temporary network issue", are not
// among them. A sign-in error Magpie words otherwise, as after Magpie
// changes its wording, is not recognized: the account then only counts as
// unreadable, and no credential problem is recorded.
var signInWords = []string{
	"oauth session expired and could not be refreshed",
	"oauth token revoked",
	"oauth access token has been revoked",
	"not logged in · please run /login",
	"login expired · please run /login",
	"authentication required · sign in again to continue",
	"failed to authenticate. api error: 401",
	"please run /login · api error: 401",
	"could not authenticate this account; sign in again in magpie",
	"is no longer signed in; sign in again in magpie",
	"signed it out (it revokes the sign-in it holds); sign in again",
	"its sign-in is gone; sign in again",
	"sign in to this account again in magpie",
}

// SignInRequired reports whether text, the error of Magpie's quota card,
// is one of signInWords.
func SignInRequired(text string) bool {
	text = strings.ToLower(text)
	for _, words := range signInWords {
		if strings.Contains(text, words) {
			return true
		}
	}
	return false
}

// cardSignIn reports whether the error of q that cardReason gives says
// that the account has to be signed in again (SignInRequired). It reads
// the card's own text, before shortReason cuts it. Only Claude cards say
// it: the sign-in of an agy-cli account counts as renewed only when its
// fingerprint changes, which the engine checks itself.
func cardSignIn(q keptQuota) bool {
	switch {
	case q.Provider != "claude":
		return false
	case q.ReadError != "" && !q.ReadDeferred && !notReadYet(q.ReadError):
		return SignInRequired(q.ReadError)
	case q.Error != "" && !notReadYet(q.Error):
		return SignInRequired(q.Error)
	}
	return false
}

// cardReason is why Magpie's last attempt to read the account of q failed,
// fit to show (shortReason); "" when it did not fail. A reading put off
// is no failure: readDeferred, or an error that starts with "not read
// yet", as Magpie words a reading it has not made (readDeferred in its
// internal/provider/quota_last.go), such as that of a saved Claude account
// before its card is refreshed.
func cardReason(q keptQuota) string {
	switch {
	case q.ReadError != "" && !q.ReadDeferred && !notReadYet(q.ReadError):
		return shortReason(q.ReadError)
	case q.Error != "" && !notReadYet(q.Error):
		return shortReason(q.Error)
	}
	return ""
}

// notReadYet reports whether err is Magpie's word for a reading it has not
// made.
func notReadYet(err string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(err)), "not read yet")
}

// counted is whether w is a reading of a share used: not a text row, an
// unlimited allowance, another lane or a wallet. A window with no reset
// and nothing used counts only with idle: for Claude it is a window that
// has not started, or whose cycle Magpie found renewed since its reading
// (elapsed in Magpie's internal/provider/subscription_usage.go), and
// tells that the whole quota is there; for Codex, whose usage API always
// gives a reset, it is left out.
func counted(w keptWindow, idle bool) (bool, error) {
	if noReading(w) {
		return false, nil
	}
	if w.Used == nil {
		return false, fmt.Errorf("%w: %s has no used", host.ErrFormat, windowName(w.Name))
	}
	return idle || w.ResetsAt != nil || *w.Used != 0, nil
}

// noReading reports whether w is a row that holds no reading: a text row,
// an unlimited allowance, another lane or a wallet.
func noReading(w keptWindow) bool {
	return w.Text || w.Unlimited || w.Lane != "" || w.Balance != nil
}

// windowName names the window called name in an error: by its name when
// it is one Lamplighter converts, otherwise as "a window", since the name
// comes from Magpie's card and may be any text.
func windowName(name string) string {
	key := strings.ToLower(strings.TrimSpace(name))
	if _, known := claudeKept[key]; known || codexSpan.MatchString(key) {
		return fmt.Sprintf("window %q", key)
	}
	return "a window"
}

func keptWindowOf(w keptWindow, id, label string, period time.Duration) quota.Window {
	out := quota.Window{ID: id, Label: label, Remaining: remaining(*w.Used), Period: period}
	if w.ResetsAt != nil {
		out.Reset = w.ResetsAt.UTC()
	}
	return out
}

// remaining is 100 minus used, kept within 0–100 and rounded as the
// providers round theirs. JSON gives no NaN; one would read as nothing left
// rather than reach state.json, which cannot store it.
func remaining(used float64) float64 {
	if math.IsNaN(used) {
		return 0
	}
	v := math.Round((100-used)*1e6) / 1e6
	return min(max(v, 0), 100)
}

var codexSpan = regexp.MustCompile(`^(\d+) (hours|days)$`)

// keptCodex converts a Codex card into the group of the Codex Fetch:
// "codex:main" with the 5-hour and 7-day windows, and other lengths as
// "window-<length>". Magpie names a window by its length
// (quotaDurationName): "5 hours", "7 days", "30 days"; "Allowance" has
// no length and is left out.
func keptCodex(ws []keptWindow) ([]quota.RawGroup, error) {
	group := quota.RawGroup{Key: "codex:main", SourceLabel: providers.Title("codex")}
	for _, w := range ws {
		ok, err := counted(w, false)
		if err != nil {
			return nil, err
		}
		m := codexSpan.FindStringSubmatch(strings.ToLower(strings.TrimSpace(w.Name)))
		if !ok || m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		period := time.Duration(n) * time.Hour
		if m[2] == "days" {
			period *= 24
		}
		id, label, standard := quota.Standard(period)
		if !standard {
			label = quota.PeriodLabel(period)
			id = "window-" + label
		}
		group.Windows = append(group.Windows, keptWindowOf(w, id, label, period))
	}
	if len(group.Windows) == 0 {
		return nil, nil
	}
	return []quota.RawGroup{group}, nil
}

// claudeKept maps the window names Magpie gives a Claude account
// (claudeKinds in internal/provider/claude_limits.go) to Lamplighter's
// groups and windows.
var claudeKept = map[string]struct {
	group, source, id, label string
	period                   time.Duration
}{
	"5 hours":         {"claude:main", "Claude", quota.WindowFiveHour, quota.LabelFiveHour, quota.FiveHours},
	"7 days":          {"claude:main", "Claude", quota.WindowSevenDay, quota.LabelSevenDay, quota.SevenDays},
	"7 days · opus":   {"claude:seven-day-opus", "Claude", "seven-day-opus", "7 Day Opus", quota.SevenDays},
	"7 days · sonnet": {"claude:seven-day-sonnet", "Claude", "seven-day-sonnet", "7 Day Sonnet", quota.SevenDays},
	"7 days · fable":  {providers.FableGroupKey, "Fable", quota.WindowFable, quota.LabelFable, quota.SevenDays},
}

// keptClaude converts a Claude card into its groups. Windows of other
// names, such as "Extra usage", are left out. A window with no reset and
// nothing used, such as the 5-hour window Magpie shows for an account that
// has not started one, is full: its remaining is 100 with no reset.
func keptClaude(ws []keptWindow) ([]quota.RawGroup, error) {
	var groups []quota.RawGroup
	index := map[string]int{}
	for _, w := range ws {
		ok, err := counted(w, true)
		if err != nil {
			return nil, err
		}
		spec, known := claudeKept[strings.ToLower(strings.TrimSpace(w.Name))]
		if !ok || !known {
			continue
		}
		i, seen := index[spec.group]
		if !seen {
			i = len(groups)
			index[spec.group] = i
			groups = append(groups, quota.RawGroup{Key: spec.group, SourceLabel: spec.source})
		}
		window := keptWindowOf(w, spec.id, spec.label, spec.period)
		if w.NotReadSince != nil && w.ResetsAt == nil && *w.Used == 0 {
			window.Elapsed = w.NotReadSince.UTC()
		}
		groups[i].Windows = append(groups[i].Windows, window)
	}
	return groups, nil
}

// agySpans maps the length in the name of a pool's window to the window:
// "5 hours" and "7 days", as Magpie names a window by its length.
var agySpans = map[string]struct {
	label  string
	period time.Duration
	weekly bool
}{
	"5 hours": {quota.LabelFiveHour, quota.FiveHours, false},
	"7 days":  {quota.LabelSevenDay, quota.SevenDays, true},
}

// keptAgy converts an agy-cli card into one group per quota pool
// (providers.AntigravityPoolOf), with the pool's 5-hour and 7-day
// windows.
//
// The plugin reads agy's /usage, which gives each pool windows of its
// own, {pool: "Gemini", name: "5 hours"}. GET ?kept=1 puts the pool's
// name before its own windows' ("Gemini · 5 hours", PooledWindows in
// Magpie's internal/provider/google.go), and the refresh may answer the
// plugin's names as they are; both are read. A window the plugin draws
// for one model of a pool, which Magpie keeps only when its pool has no
// window of its length, has another name.
//
// The card must be of this format: a window without a pool, of a pool
// Lamplighter does not know, of another name or length, or given twice
// is an error that wraps host.ErrFormat, and none of the card is read.
// A text row, an unlimited allowance, another lane or a wallet is no
// reading, and is left out (noReading) before its pool and name are
// checked. A window with nothing used and no
// reset is full: one that has not started, or whose reset has passed
// since Magpie read it (notReadSince).
func keptAgy(ws []keptWindow) ([]quota.RawGroup, error) {
	var groups []quota.RawGroup
	index := map[string]int{}
	for _, w := range ws {
		if noReading(w) {
			continue
		}
		pool := strings.Join(strings.Fields(w.Pool), " ")
		if pool == "" {
			return nil, fmt.Errorf("%w: a window has no pool", host.ErrFormat)
		}
		g, known := providers.AntigravityPoolOf(pool)
		if !known {
			return nil, fmt.Errorf("%w: unknown pool %q", host.ErrFormat, clip(pool))
		}
		name := strings.Join(strings.Fields(w.Name), " ")
		if before, after, ok := strings.Cut(name, " · "); ok && strings.EqualFold(before, pool) {
			name = after
		}
		span, known := agySpans[strings.ToLower(name)]
		if !known {
			return nil, fmt.Errorf("%w: pool %q has a window of unknown length %q", host.ErrFormat, pool, clip(name))
		}
		if _, err := counted(w, true); err != nil {
			return nil, fmt.Errorf("%w: pool %q window %q has no used", host.ErrFormat, pool, name)
		}
		id := g.FiveHour
		if span.weekly {
			id = g.Weekly
		}
		i, seen := index[g.Key]
		if !seen {
			i = len(groups)
			index[g.Key] = i
			groups = append(groups, quota.RawGroup{Key: g.Key, SourceLabel: g.SourceLabel})
		}
		if slices.ContainsFunc(groups[i].Windows, func(x quota.Window) bool { return x.ID == id }) {
			return nil, fmt.Errorf("%w: pool %q window %q appears twice", host.ErrFormat, pool, name)
		}
		out := keptWindowOf(w, id, span.label, span.period)
		if w.NotReadSince != nil {
			if w.ResetsAt != nil || *w.Used != 0 {
				return nil, fmt.Errorf("%w: pool %q window %q is used or resets after the reset that passed since its reading", host.ErrFormat, pool, name)
			}
			out.Elapsed = w.NotReadSince.UTC()
		}
		groups[i].Windows = append(groups[i].Windows, out)
	}
	for i := range groups {
		slices.SortStableFunc(groups[i].Windows, func(a, b quota.Window) int { return cmp.Compare(a.Period, b.Period) })
	}
	return groups, nil
}

// clip is s, a name from Magpie's card quoted in an error, cut to 40
// characters.
func clip(s string) string {
	if r := []rune(s); len(r) > 40 {
		return string(r[:40]) + "…"
	}
	return s
}

// Minimum time between two quota refreshes of one account. A Claude
// refresh can run Claude Code's /usage, and an agy-cli refresh agy's
// /usage, which sends Google a request; the others ask the vendor once.
const (
	claudeRefreshGap = 10 * time.Minute
	agyRefreshGap    = 10 * time.Minute
	refreshGap       = time.Minute
)

// The host.Error codes of RefreshQuota besides those of gatewayJSON.
const (
	// codeAccountOff: the account is switched off in Magpie.
	codeAccountOff = "account_off"
	// codeAccountNotFound: Magpie has no subscription account with the
	// pin, or does not name it.
	codeAccountNotFound = "account_not_found"
	// codeGatewayUnavailable: the gateway cannot be reached, answers 5xx
	// or does not answer within refreshTimeout.
	codeGatewayUnavailable = "gateway_unavailable"
	// codeRefreshStale: the gateway answered, but its card of the account
	// is no new reading (refreshStale). Magpie's kept reading still
	// stands.
	codeRefreshStale = "refresh_stale"
	// codeUsageWithheld: Magpie reads no usage of the account's provider
	// (providers.UsageWithheld); no refresh is sent.
	codeUsageWithheld = "usage_withheld"
)

// cardState is what a card of GET /v1/magpie/quotas?kept=1
// (provider.Quota) or of POST /v1/magpie/quotas/refresh
// (provider.SubscriptionQuota, as writeCards answers) tells of its
// reading. Both are made from provider.CachedCards, so their readAt can be
// compared.
type cardState struct {
	Provider string     `json:"provider"`
	Kind     string     `json:"kind"`
	User     string     `json:"user"`
	From     string     `json:"from"`
	Plan     string     `json:"plan"`
	ReadAt   *time.Time `json:"readAt"`
	// AsOf is when a reading kept in place of one that failed was read.
	AsOf *time.Time `json:"asOf"`
	// ReadDeferred is a reading Magpie chose not to make, such as for a
	// provider read only when the user asks; ReadError is why the last
	// reading failed while an earlier one is shown; Error is why it
	// failed when none is.
	ReadDeferred bool   `json:"readDeferred"`
	ReadError    string `json:"readError"`
	Error        string `json:"error"`
}

// at is when the card's reading was made, nil when not known.
func (c cardState) at() *time.Time {
	if c.ReadAt != nil && !c.ReadAt.IsZero() {
		return c.ReadAt
	}
	if c.AsOf != nil && !c.AsOf.IsZero() {
		return c.AsOf
	}
	return nil
}

// stillFresh reports whether the card is a reading younger than age with
// no failure of the last reading (cardReason).
func (c cardState) stillFresh(age time.Duration) bool {
	at := c.at()
	failed := cardReason(keptQuota{ReadDeferred: c.ReadDeferred, ReadError: c.ReadError, Error: c.Error}) != ""
	return at != nil && !failed && now().Sub(*at) < age
}

// cardIndex is the index of the subscription card of a among cards, -1
// for none: this Magpie's own, not a remote one, matched by provider and
// account name as KeptQuotas matches them.
func cardIndex(cards []cardState, a listedAccount) int {
	for i, c := range cards {
		if c.From == "" && (c.Kind == "" || c.Kind == "subscription") && c.Provider == a.Provider && accountKey(c.User) == accountKey(a.User) {
			return i
		}
	}
	return -1
}

// refreshStale is why card, as the refresh answered it, is no new
// reading since before, the time of the reading the card had right
// before the refresh (nil for none); "" when it is one. The gateway
// answers the cards it has even when it read none again: within its 30
// seconds for a card, when the reading failed, or when Magpie put it off.
func refreshStale(card cardState, found bool, before *time.Time) string {
	switch {
	case !found:
		return "Magpie 的回复中没有这个账号的额度"
	case card.ReadDeferred:
		return "Magpie 按设置暂不读取这个账号的额度"
	case card.ReadError != "":
		return "读取失败：" + shortReason(card.ReadError)
	case card.Error != "":
		return "读取失败：" + shortReason(card.Error)
	}
	after := card.at()
	switch {
	case after == nil:
		return "Magpie 没有给出读取时间"
	case before != nil && !after.After(*before):
		return "Magpie 返回的仍是 " + after.UTC().Format("2006-01-02 15:04:05 UTC") + " 的读数"
	}
	return ""
}

// maskEmail keeps the last two characters of the local part of email,
// such as "***rk", as the MCP tools name an account (redact.Email).
func maskEmail(email string) string { return redact.Email(email) }

// Reasons Magpie gives are kept to reasonLimit characters, with emails
// shown as maskEmail shows them and long token-like strings left out.
const reasonLimit = 120

var (
	reasonEmail  = regexp.MustCompile(`[^\s@"'<>()\[\],;:]+@[^\s@"'<>()\[\],;:]+`)
	reasonSecret = regexp.MustCompile(`[A-Za-z0-9_\-./+=]{32,}`)
)

// shortReason is a reason Magpie gave, fit to show: one line, without
// emails or secrets, at most reasonLimit characters.
func shortReason(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = reasonEmail.ReplaceAllStringFunc(s, maskEmail)
	s = reasonSecret.ReplaceAllString(s, "…")
	if r := []rune(s); len(r) > reasonLimit {
		s = string(r[:reasonLimit]) + "…"
	}
	return s
}

// ErrRefreshLimited is returned when an account's quota was refreshed too
// recently; see claudeRefreshGap.
var ErrRefreshLimited = host.ErrRefreshLimited

// RefreshQuota asks Magpie to read the quota of the account pin again;
// see RefreshKept.
func (h *Host) RefreshQuota(caller context.Context, pin string) error {
	_, _, err := h.RefreshKept(caller, pin)
	return err
}

// RefreshKept asks Magpie to read the quota of the account pin again, and
// returns the account's card of the answer as a KeptQuota (keptOf), found
// when there is one to use; it implements host.KeptRefresher. The cards
// of the answer are decoded one by one (decodeCards): a card of another
// account that does not decode is logged and left out.
//
// Right before, it reads the account list again: the account must still
// be a subscription account that is switched on and has a name, since the
// gateway refreshes every account of the provider when no name is given.
// An account whose usage Magpie withholds (providers.UsageWithheld) is
// refused once the account list shows it, before the kept quota is read
// or a refresh is sent. Those failures, and a gateway that
// cannot be reached, answers 5xx or runs out of time, are a *host.Error
// with the codes above.
//
// The time of the account's kept reading (GET ?kept=1) is read before the
// refresh. When the card the refresh answers is no newer reading
// (refreshStale), it returns a *host.Error with codeRefreshStale, and the
// card when it converts. A card of the account that does not decode or
// convert, and a newer card with no window Lamplighter reads, give an
// error that wraps host.ErrFormat. A newer card that does not convert, or
// the account's card that does not decode, is settled by keptAfter: that
// error, unless the kept quota has a newer reading that converts, which is
// returned in its place. So a call without an error always returns a card
// newer than the reading before the refresh.
//
// The account list and the kept reading end within refreshLookTimeout,
// and the refresh itself within refreshTimeout, so that a slow reading
// before it does not shorten the refresh. Both also end with caller.
//
// It refuses within claudeRefreshGap (Claude), agyRefreshGap (agy-cli) or
// refreshGap (others) of the last refresh sent for the same account, whatever its result,
// counted from right before the refresh is sent, after the caller's
// host.BeforeSend if it has one. A call that fails before the refresh is
// sent does not count, and its error wraps host.ErrRefreshUnsent: also
// when host.BeforeSend returns an error, or the caller with it has ended
// by then.
//
// A caller with host.WithStaleAge, the engine's scheduled refresh, has no
// refresh sent when the account's kept card read before it is a reading
// younger than that age without an error (stillFresh): Magpie has read
// the account since the caller decided to refresh it. The call then fails
// with host.ErrRefreshNotDue before host.BeforeSend.
func (h *Host) RefreshKept(caller context.Context, pin string) (_ host.KeptQuota, _ bool, err error) {
	sent := false
	defer func() {
		if err != nil && !sent {
			err = unsentError{err}
		}
	}()
	look, cancelLook := context.WithTimeout(caller, refreshLookTimeout)
	defer cancelLook()
	route := http.MethodPost + " " + refreshPath
	listed, err := h.listAccounts(look)
	if err != nil {
		return host.KeptQuota{}, false, refreshError(caller, route, err)
	}
	var a listedAccount
	found := false
	for _, l := range listed {
		if strings.EqualFold(l.Pin, strings.TrimSpace(pin)) {
			a, found = l, true
			break
		}
	}
	switch {
	case !found:
		return host.KeptQuota{}, false, &host.Error{Method: route, Code: codeAccountNotFound, Message: "Magpie 中没有这个账号"}
	case a.Kind != "account":
		return host.KeptQuota{}, false, &host.Error{Method: route, Code: codeAccountNotFound, Message: "这个账号不是订阅账号"}
	case strings.TrimSpace(a.User) == "":
		return host.KeptQuota{}, false, &host.Error{Method: route, Code: codeAccountNotFound, Message: "Magpie 没有给出这个账号的名称"}
	case !*a.On:
		return host.KeptQuota{}, false, &host.Error{Method: route, Code: codeAccountOff, Message: "这个账号已在 Magpie 中停用"}
	case providers.UsageWithheld(a.Provider):
		return host.KeptQuota{}, false, &host.Error{Method: route, Code: codeUsageWithheld, Message: "Magpie 不读取这个账号的额度"}
	}
	if _, err := h.refreshAllowed(a, false); err != nil {
		return host.KeptQuota{}, false, err
	}
	var kept struct {
		Data *[]json.RawMessage `json:"data"`
	}
	if err := h.gatewayJSON(look, http.MethodGet, keptPath, &kept); err != nil {
		return host.KeptQuota{}, false, refreshError(caller, route, err)
	}
	if kept.Data == nil {
		return host.KeptQuota{}, false, fmt.Errorf("GET %s: %w: no data list", routeOf(keptPath), host.ErrFormat)
	}
	// A card of the account that does not decode leaves the time of its
	// reading unknown, as no card does.
	keptCards, bad := decodeCards[cardState](*kept.Data)
	h.noteBadCards(listed, bad)
	var before *time.Time
	ki := cardIndex(keptCards, a)
	if ki >= 0 {
		before = keptCards[ki].at()
	}
	cancelLook()
	if age := host.StaleAge(caller); age > 0 && ki >= 0 && keptCards[ki].stillFresh(age) {
		return host.KeptQuota{}, false, fmt.Errorf("%s: %w", route, host.ErrRefreshNotDue)
	}
	// A caller that has ended sends no refresh, which would start the
	// account's gap for nothing.
	if caller.Err() != nil {
		return host.KeptQuota{}, false, fmt.Errorf("%s: %w", route, ended(caller))
	}
	// Checked again: another call may have sent a refresh meanwhile.
	last, err := h.refreshAllowed(a, true)
	if err != nil {
		return host.KeptQuota{}, false, err
	}
	// A caller with host.BeforeSend records the refresh as sent now,
	// before the answer, which can take as long as Claude Code's /usage.
	// A caller without it, such as for a Codex account, sends the refresh
	// at once, as refreshAllowed recorded it.
	if host.HasBeforeSend(caller) {
		if err := host.BeforeSend(caller); err != nil {
			h.unsend(a.Pin, last)
			return host.KeptQuota{}, false, err
		}
		h.markSent(a.Pin)
	}
	if caller.Err() != nil {
		h.unsend(a.Pin, last)
		return host.KeptQuota{}, false, fmt.Errorf("%s: %w", route, ended(caller))
	}
	sent = true
	ctx, cancel := context.WithTimeout(caller, refreshTimeout)
	defer cancel()
	// 等待连接期间也可能被取消。标准 Transport 取得连接后才可能发送 POST；
	// 取得连接之后即使没有收到响应，也不能排除 Magpie 已经开始刷新。
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	query := url.Values{"provider": {a.Provider}, "user": {a.User}}
	var resp struct {
		Data *[]json.RawMessage `json:"data"`
	}
	if err := h.gatewayJSON(ctx, http.MethodPost, refreshPath+"?"+query.Encode(), &resp); err != nil {
		if gatewayClient.Transport == gatewayTransport && ctx.Err() != nil && !connected.Load() {
			h.unsend(a.Pin, last)
			sent = false
		}
		return host.KeptQuota{}, false, refreshError(caller, route, err)
	}
	if resp.Data == nil {
		return host.KeptQuota{}, false, fmt.Errorf("%s: %w: no data list", route, host.ErrFormat)
	}
	answered := now()
	cards, bad := decodeCards[refreshedCard](*resp.Data)
	h.noteBadCards(listed, bad)
	states := make([]cardState, len(cards))
	for i, c := range cards {
		states[i] = c.cardState
	}
	var card cardState
	var k host.KeptQuota
	usable := false
	var convErr error
	i := cardIndex(states, a)
	if own := ownBadCard(bad, a); i < 0 && own != nil {
		// The account's card is there, but does not decode.
		return h.keptAfter(ctx, a, before, fmt.Errorf("%s: %s: %w", route, a.Pin, own.err))
	}
	if i >= 0 {
		card = states[i]
		k, usable, convErr = cards[i].kept(a.Pin, answered)
	}
	stale := refreshStale(card, i >= 0, before)
	switch {
	case convErr != nil && stale == "":
		return h.keptAfter(ctx, a, before, fmt.Errorf("%s: %s: %w", route, a.Pin, convErr))
	case convErr != nil:
		// The card is no new reading and does not convert either: the
		// format is wrong, whatever the refresh did.
		return host.KeptQuota{}, false, fmt.Errorf("%s: %s: %w", route, a.Pin, convErr)
	case stale != "":
		return k, usable, &host.Error{Method: route, Code: codeRefreshStale, Message: stale}
	case !usable:
		// Magpie read the account again, but its card has no window
		// Lamplighter reads, such as a card whose windows are all text
		// rows or another lane. Its kept quota has no newer reading
		// either, so the refresh brought none to apply.
		return host.KeptQuota{}, false, fmt.Errorf("%s: %s: %w: %s", route, a.Pin, host.ErrFormat, errNoWindows)
	}
	return k, true, nil
}

// unsentError is the error of a RefreshKept that failed before it sent the
// refresh: its text is err's, and it wraps both err and
// host.ErrRefreshUnsent.
type unsentError struct{ err error }

func (u unsentError) Error() string   { return u.err.Error() }
func (u unsentError) Unwrap() []error { return []error{u.err, host.ErrRefreshUnsent} }

// errNoWindows is why a new card that converts to no KeptQuota is no
// refresh: it has no window Lamplighter reads.
const errNoWindows = "the new reading has no window Lamplighter reads"

// contextEnded is the error of a context that has ended: its text is the
// context's cause, and it wraps both the cause and the context's own
// error, so that errors.Is tells context.DeadlineExceeded or
// context.Canceled also for a context that ended with a cause of its own.
type contextEnded struct{ err, cause error }

func (c contextEnded) Error() string { return c.cause.Error() }

func (c contextEnded) Unwrap() []error {
	if c.cause == c.err {
		return []error{c.err}
	}
	return []error{c.err, c.cause}
}

// ended is the error of ctx, which has ended.
func ended(ctx context.Context) error {
	return contextEnded{err: ctx.Err(), cause: context.Cause(ctx)}
}

// keptAfter reads Magpie's kept quota again after a refresh whose card
// of the account a is a new reading that does not convert or decode
// (failed, which wraps host.ErrFormat). The kept card counts only when it
// is a new reading as the refresh would be (refreshStale against before,
// the time of the account's reading before the refresh) and converts;
// then it is returned as the refresh's card, and counts as a refresh that
// worked. Otherwise, the kept card being the old reading or none, it
// returns failed: neither success nor a stale refresh can be told.
func (h *Host) keptAfter(ctx context.Context, a listedAccount, before *time.Time, failed error) (host.KeptQuota, bool, error) {
	var kept struct {
		Data *[]json.RawMessage `json:"data"`
	}
	if err := h.gatewayJSON(ctx, http.MethodGet, keptPath, &kept); err != nil || kept.Data == nil {
		return host.KeptQuota{}, false, failed
	}
	cards, _ := decodeCards[refreshedCard](*kept.Data)
	states := make([]cardState, len(cards))
	for i, c := range cards {
		states[i] = c.cardState
	}
	i := cardIndex(states, a)
	if i < 0 || refreshStale(states[i], true, before) != "" {
		return host.KeptQuota{}, false, failed
	}
	k, usable, err := cards[i].kept(a.Pin, now())
	if err != nil || !usable {
		return host.KeptQuota{}, false, failed
	}
	return k, true, nil
}

// refreshedCard is a card of POST /v1/magpie/quotas/refresh, or of GET
// /v1/magpie/quotas?kept=1: its reading state and its windows.
type refreshedCard struct {
	cardState
	Windows []keptWindow `json:"windows"`
}

// kept converts c, the card of the account pin, as keptOf does with at
// the time of the answer.
func (c refreshedCard) kept(pin string, at time.Time) (host.KeptQuota, bool, error) {
	return keptOf(keptQuota{Provider: c.Provider, Kind: "subscription", User: c.User, Plan: c.Plan, Windows: c.Windows, ReadAt: c.ReadAt,
		AsOf: c.AsOf, ReadDeferred: c.ReadDeferred, ReadError: c.ReadError, Error: c.Error}, pin, at)
}

// refreshAllowed returns ErrRefreshLimited when a refresh of a was sent
// within its gap (claudeRefreshGap, agyRefreshGap or refreshGap). With send, an allowed
// refresh is recorded as sent now, until markSent records it again right
// before it is sent, or unsend takes it back; last is the refresh recorded
// before, zero for none.
func (h *Host) refreshAllowed(a listedAccount, send bool) (last time.Time, err error) {
	gap := refreshGap
	switch a.Provider {
	case "claude":
		gap = claudeRefreshGap
	case agyCLI:
		gap = agyRefreshGap
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	last = h.refreshed[a.Pin]
	at := now()
	if !last.IsZero() && at.Sub(last) < gap {
		return last, fmt.Errorf("%w：%s 在 %s 后才能再次刷新", ErrRefreshLimited, a.Pin, (gap - at.Sub(last)).Round(time.Second))
	}
	if !send {
		return last, nil
	}
	if h.refreshed == nil {
		h.refreshed = map[string]time.Time{}
	}
	h.refreshed[a.Pin] = at
	return last, nil
}

// markSent records the refresh of the account pin as sent now.
func (h *Host) markSent(pin string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refreshed[pin] = now()
}

// unsend takes back the refresh of the account pin that refreshAllowed
// recorded, which was not sent: last, the refresh recorded before it,
// counts again.
func (h *Host) unsend(pin string, last time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if last.IsZero() {
		delete(h.refreshed, pin)
	} else {
		h.refreshed[pin] = last
	}
}

// refreshError is err of a RefreshQuota request, as codeGatewayUnavailable
// when the gateway cannot be reached, answers 5xx or runs out of
// refreshLookTimeout or refreshTimeout. Other errors, such as a 4xx answer
// or one of an unknown format, and any error after the caller ended
// (cancelled, or its own deadline passed), are returned as they are.
func refreshError(caller context.Context, route string, err error) error {
	var hostErr *host.Error
	switch {
	case caller.Err() != nil:
		return err
	case errors.As(err, &hostErr) && (hostErr.Code == "gateway_unreachable" || hostErr.Code == "gateway_http_error" && hostErr.Status >= 500):
		return &host.Error{Method: route, Code: codeGatewayUnavailable, Message: "Magpie 网关暂时不可用", Status: hostErr.Status}
	case errors.Is(err, context.DeadlineExceeded):
		return &host.Error{Method: route, Code: codeGatewayUnavailable, Message: "Magpie 网关没有按时响应"}
	}
	return err
}
