// Package host is the contract between Lamplighter and Magpie.
//
// The engine sees Magpie only through Host. Package magpie implements it
// against a running Magpie: the account list and quotas from the gateway at
// MAGPIE_ADDR, the Codex credentials from Magpie's configuration
// directory, the agy-cli sign-ins that ignition confirms from local files,
// and ignition requests through the gateway with X-Magpie-Account. Claude
// accounts have no credential: their quota comes from the gateway alone.
// Tests use a fake Host.
package host

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// Error is a failed host call or a normalized upstream error. Status carries
// the HTTP status, or 0 when none is known.
type Error struct {
	Method  string
	Code    string
	Message string
	Status  int
	// AppealURL is the appeal form of a suspended account. Only the
	// normalized stream errors set it, from an allowlisted address.
	AppealURL string
}

// appealURL allowlists the appeal forms of suspended accounts, such as
// Google's https://forms.gle/... link. Stream errors keep an appeal link
// only when it passes AllowedAppealURL.
var appealURL = regexp.MustCompile(`^https://(?:forms\.gle/[A-Za-z0-9]{1,64}|support\.google\.com/[A-Za-z0-9/_-]{1,128})$`)

// AllowedAppealURL reports whether url is an allowlisted appeal form: an
// https link to a forms.gle form or a Google support page (appealURL),
// without query or fragment.
// Appeal links from a provider's error are shown and sent as jump links only
// when allowed.
func AllowedAppealURL(url string) bool { return appealURL.MatchString(url) }

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s: %s (HTTP %d)", e.Code, e.Message, e.Status)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// StatusOf returns the HTTP status carried by err, or 0.
func StatusOf(err error) int {
	var hostErr *Error
	if errors.As(err, &hostErr) {
		return hostErr.Status
	}
	return 0
}

// ErrNotImplemented is returned by the parts of a Host that are not written
// yet.
var ErrNotImplemented = errors.New("not implemented")

// ErrFormat reports a Magpie file or response whose format Lamplighter does
// not know. Implementations wrap it and never guess a field.
var ErrFormat = errors.New("unknown Magpie format")

// ErrIdentity is wrapped by ConfirmIdentity when it cannot confirm that
// the sign-in the gateway sends an account's requests with belongs to the
// account: agy's own sign-in of an agy-cli account holds whichever Google
// account agy is signed in to. Ignition sends no request for such an
// account; see docs/architecture.md.
var ErrIdentity = errors.New("credential of another or an unconfirmed account")

// Account is one subscription account that Magpie serves.
type Account struct {
	// Pin is Magpie's "<provider>/<id>" from GET /v1/magpie/accounts. It is
	// the stable account key in state.json, account_weights, account_order
	// and account_names, and the value of X-Magpie-Account.
	Pin string `json:"pin"`
	// Provider is Magpie's provider id, such as "codex", "claude" or
	// "agy-cli". The engine maps it to a Lamplighter provider with
	// providers.Lookup.
	Provider string `json:"provider"`
	// Label is the name Magpie shows; Email is the account's email when
	// Magpie knows one.
	Label string `json:"label,omitempty"`
	Email string `json:"email,omitempty"`
	// User is Magpie's name of the account, the user of GET
	// /v1/magpie/accounts as it is: the email, and for a seat in a Team or
	// a similar workspace the workspace too, such as "a@b.com · Team".
	// Magpie's per-account settings are keyed by it in lower case.
	User string `json:"user,omitempty"`
	// Plan is Magpie's plan name, for display only.
	Plan string `json:"plan,omitempty"`
	// On is false for an account the user switched off in Magpie.
	On bool `json:"on"`
}

// Credential is what a provider needs to read the quota of a Codex
// account. Implementations read it from Magpie's files and never refresh a
// token; see docs/architecture.md. Claude has none: its quota is read only
// from Magpie (KeptQuotas, RefreshQuota). Antigravity has none either: its
// quota is not read, and its sign-in is only confirmed (IdentityChecker).
type Credential struct {
	// Provider is Magpie's provider id; ID and Name are the account pin.
	Provider    string
	ID          string
	Name        string
	AccessToken string
	// AccountID is the ChatGPT account id of a Codex account.
	AccountID string
	// ProxyURL is the proxy Magpie uses for this account's requests: the
	// account's or provider's own, else Magpie's global proxy. "" means
	// the environment proxy or a direct connection, "direct" a direct one.
	ProxyURL string
	// Fingerprint identifies the login, such as a hash of the refresh
	// token; it changes when the user signs in again. "" when unknown.
	Fingerprint string
	// Expired is set when the access token is known to be past its expiry
	// and cannot be renewed by Lamplighter. The engine then reads Magpie's
	// kept quota for the account instead of asking the vendor.
	Expired bool
	// RenewedByRefresh is set with Expired when Magpie renews the token
	// as it refreshes the account's quota (RefreshQuota), as it does for
	// a Codex sign-in.
	RenewedByRefresh bool
}

// KeptQuota is Magpie's last reading of one account's quota, converted to
// Lamplighter groups. Magpie sends no request to read it. The groups and
// windows use the keys and IDs of the provider's own readings, such as
// "claude:main" and quota.WindowFiveHour, so that they update the same
// windows.
type KeptQuota struct {
	Pin    string
	Groups []quota.RawGroup
	// ReadAt is when Magpie took the reading.
	ReadAt time.Time
	// Plan is the plan Magpie's card names, such as "max" for a Claude
	// account; "" when it names none.
	Plan string
	// Unreadable is set when the card says that Magpie's last attempt to
	// read the account failed (readError, error): the windows, if any,
	// are an earlier reading. A reading Magpie put off (readDeferred),
	// such as that of a saved Claude account it reads only when asked,
	// is no failure. Reason is the cause the card gives, short and
	// without emails or keys. A card that is Unreadable may have no
	// groups and no ReadAt: Magpie has no reading of the account.
	//
	// A Claude card with a ReadAt but no groups, and not Unreadable, is
	// a reading without any window Lamplighter reads.
	Unreadable bool
	Reason     string
	// SignInRequired is set with Unreadable when the card's error is
	// Magpie's word that the account has to be signed in again in Magpie,
	// such as "Claude Code could not authenticate this account; sign in
	// again in magpie": the credential is no longer valid.
	SignInRequired bool
	// NotRead is set on the card of an account Magpie reads only when
	// asked (agy-cli) and has not read yet, which says no failure: it has
	// no groups and no ReadAt.
	NotRead bool
	// UsageRefused is set with Unreadable on the card of an agy-cli account
	// whose usage command refuses the account while agy still names a plan
	// for it: the quota cannot be read, which says nothing of the sign-in
	// or of whether the account answers.
	UsageRefused bool
}

// LimitNotice is a refusal of a vendor that Magpie keeps: the quota of
// Model, an id without a provider prefix, is used up until Until (UTC). It
// is no quota reading: it names no window, and tells nothing of the other
// models of the quota group.
type LimitNotice struct {
	Model string    `json:"model"`
	Until time.Time `json:"until"`
}

// ModelRequest is one ignition request through the Magpie gateway.
type ModelRequest struct {
	// Account is the pin sent as X-Magpie-Account.
	Account string
	// Protocol is the request format: "openai-response" (POST
	// /v1/responses), "claude" (POST /v1/messages) or "openai" (POST
	// /v1/chat/completions).
	Protocol string
	Model    string
	// Body is the JSON request body with stream set.
	Body []byte
}

// ModelStream is an opened streaming response.
type ModelStream struct {
	ID         string
	StatusCode int
	Header     http.Header
}

// StreamChunk is the next part of a stream. Done marks the end of the body.
type StreamChunk struct {
	Payload []byte
	Error   string
	Done    bool
}

// ModelResponse is what the engine keeps of an ignition response to
// confirm the new window.
type ModelResponse struct {
	StatusCode int
	Header     http.Header
}

// Host is everything Lamplighter asks of Magpie.
type Host interface {
	// Accounts lists the subscription accounts.
	Accounts(ctx context.Context) ([]Account, error)
	// Credential reads the credential of one account.
	Credential(ctx context.Context, account Account) (Credential, error)
	// KeptQuotas returns Magpie's last quota readings: the only quota of
	// a Claude account, the passive data of a Codex account, and its
	// fallback when its token has expired.
	KeptQuotas(ctx context.Context) ([]KeptQuota, error)
	// RefreshQuota asks Magpie to read one account's quota again. For
	// Claude this can run Claude Code's /usage, and for an agy-cli
	// account agy's /usage, which sends Google a request, so callers
	// limit it.
	RefreshQuota(ctx context.Context, pin string) error
	// Models lists the model ids the gateway serves.
	Models(ctx context.Context) ([]string, error)
	// OpenModelStream sends an ignition request and returns once the
	// response headers arrive. Cancelling ctx cancels the request only
	// until then: a response the provider has started is not cut by it,
	// and the body of an error status is read within a bounded wait of
	// its own. After the headers only CloseModelStream ends the request,
	// and the caller closes every stream it opened.
	OpenModelStream(ctx context.Context, req ModelRequest) (ModelStream, error)
	// ReadModelStream waits for the next chunk. CloseModelStream may run
	// concurrently and unblocks it.
	ReadModelStream(id string) (StreamChunk, error)
	CloseModelStream(id string) error
	// Log writes one log entry.
	Log(level, message string, fields map[string]any)
}

// IdentityChecker is implemented by a Host that can confirm, from local
// files alone, whose sign-in the gateway will send an account's requests
// with. Ignition of an agy-cli account calls it before every request, as
// agy can sign in to another Google account at any time; without it no
// agy-cli account is confirmed, and none is ignited. Every error means the
// account is not confirmed, and no request is sent.
type IdentityChecker interface {
	// ConfirmIdentity returns the fingerprint of the account's sign-in
	// once the sign-in is confirmed to be the account's. It reads local
	// files only: it sends no request, reads no proxy setting and renews
	// no token.
	ConfirmIdentity(ctx context.Context, account Account) (fingerprint string, err error)
}

// LimitNoticeReader is implemented by a Host that can read, from local
// files alone, the refusals Magpie keeps of agy-cli accounts.
type LimitNoticeReader interface {
	// AgyLimitNotices returns, by pin, the refusals of accounts that
	// still stand at now, for quota used up alone, in the order of their
	// models. It sends no request, and its error quotes nothing of an
	// entry.
	AgyLimitNotices(accounts []Account, now time.Time) (map[string][]LimitNotice, error)
}

// AgyRestLifter is implemented by a Host that can have Magpie ask an
// agy-cli account for one model again before the time its quota refusal
// named, as after a global quota reset.
type AgyRestLifter interface {
	// LiftAgyRest lifts the rest of account for model, an id without a
	// provider prefix, when it is for a quota used up and the vendor
	// refused it earlier than before, the time of the reset. It checks the
	// refusal and the rest again itself, and never lifts a rest of the
	// whole account or one of another kind.
	//
	// Only true says the rest was lifted. false without an error means
	// there was nothing it may lift. After an error the rest may have been
	// lifted all the same, when only the answer was lost. The error names
	// neither the account nor what Magpie or the vendor said.
	LiftAgyRest(ctx context.Context, account Account, model string, before time.Time) (bool, error)
}

// KeptRefresher is implemented by a Host whose RefreshQuota answers the
// account's quota card: RefreshKept is RefreshQuota that also returns
// that card as a KeptQuota, so that the caller need not read KeptQuotas
// again, or a newer card it read from the kept quota in its place. found
// is false when the answer has no card of the account to use, as when the
// call failed before the refresh was answered; the error is the one
// RefreshQuota returns, and a card can come with an error that
// says the reading is not new.
type KeptRefresher interface {
	RefreshKept(ctx context.Context, pin string) (kept KeptQuota, found bool, err error)
}

// ErrRefreshLimited is the error of a RefreshQuota or RefreshKept that a
// host refused without sending the refresh, because the account's quota
// was refreshed too recently.
var ErrRefreshLimited = errors.New("额度刷新过于频繁")

// ErrRefreshUnsent is wrapped by the error of a RefreshKept that failed
// before it sent the refresh, so that Magpie read nothing for it, such as
// one the host refused (ErrRefreshLimited, an account switched off) or one
// whose account list could not be read. errors.Is tells it; the error's
// text is that of the failure.
var ErrRefreshUnsent = errors.New("刷新请求没有发出")

// ErrRefreshNotDue is wrapped by the error of a RefreshKept called with
// WithStaleAge that sent no refresh, because the account's kept card,
// read right before, is a reading younger than the age without an error.
// That error wraps ErrRefreshUnsent too.
var ErrRefreshNotDue = errors.New("Magpie 的读数还不旧，没有发出刷新请求")

type staleAgeKey struct{}

// WithStaleAge returns ctx with age, for a refresh that is due only while
// the account's reading is old: a RefreshKept called with it reads the
// account's kept card before the refresh, as it does anyway, and sends no
// refresh when the card's reading is younger than age and has no error
// (ErrRefreshNotDue). A refresh the user asks for has no age.
func WithStaleAge(ctx context.Context, age time.Duration) context.Context {
	return context.WithValue(ctx, staleAgeKey{}, age)
}

// StaleAge is the age of WithStaleAge in ctx, 0 for none.
func StaleAge(ctx context.Context) time.Duration {
	age, _ := ctx.Value(staleAgeKey{}).(time.Duration)
	return age
}

type beforeSendKey struct{}

// WithBeforeSend returns ctx with f, which a RefreshQuota or RefreshKept
// called with it runs right before it sends the refresh, after its
// readings before the refresh: the caller can record the refresh as sent
// at the moment it is, before the host waits for the answer. When f
// returns an error, the host sends no refresh, and the call fails with
// that error, as one not sent (ErrRefreshUnsent). f runs at most once, in
// the goroutine of the call.
func WithBeforeSend(ctx context.Context, f func() error) context.Context {
	return context.WithValue(ctx, beforeSendKey{}, f)
}

// HasBeforeSend reports whether ctx has a function of WithBeforeSend.
func HasBeforeSend(ctx context.Context) bool {
	f, ok := ctx.Value(beforeSendKey{}).(func() error)
	return ok && f != nil
}

// BeforeSend runs the function WithBeforeSend put in ctx, if any, and
// returns its error. A host calls it right before it sends a refresh, and
// sends none when it returns an error.
func BeforeSend(ctx context.Context) error {
	if f, ok := ctx.Value(beforeSendKey{}).(func() error); ok && f != nil {
		return f()
	}
	return nil
}
