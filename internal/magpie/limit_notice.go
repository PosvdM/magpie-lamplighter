package magpie

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
)

const (
	// limitNoticesFile holds the rate limit and quota refusals Magpie still
	// shows, beside providers.json (noticesPath in Magpie's
	// internal/gateway/limit_notice.go, read at v0.1.8230).
	limitNoticesFile = "limit-notices.json"
	// maxLimitNotices bounds the size of the file read.
	maxLimitNotices = 1 << 20
	// longestLimit is the longest limit Magpie keeps (longestMonthly in its
	// internal/gateway/routing.go).
	longestLimit = 35 * 24 * time.Hour
)

// limitNotice is one entry of limit-notices.json (LimitNotice in Magpie),
// kept under its own key. Its error, the vendor's words, is not read. Until
// is absent when the vendor named no time. Agent and User are empty in an
// entry of an older Magpie.
//
// Its rate field is not read either: it does not tell a rate limit from a
// quota used up. Magpie sets it on a refusal it takes for the quota, with a
// time it lifts, when the error body says "rate limit" anywhere
// (rateUntilSaid in its internal/gateway/routing.go). The agy-cli plugin's
// error type, rate_limit_error, says so, and not every route of the gateway
// has the type in the body: one and the same refusal has rate or not. A
// refusal Magpie takes for a rate limit has the why "rate".
type limitNotice struct {
	Key    string    `json:"key"`
	Why    string    `json:"why"`
	Status int       `json:"status"`
	Model  string    `json:"model"`
	At     time.Time `json:"at"`
	Until  time.Time `json:"until"`
	Agent  string    `json:"agent"`
	User   string    `json:"user"`
}

// limitModel is a model id fit to show: no provider prefix, no space and
// no "@".
var limitModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)

// standing reports whether n, kept under key, says that the quota of the
// model its key names is used up at now: a 429 with the reason "quota" and
// a time it lifts that has not passed. An entry whose fields disagree with
// its key or with each other says nothing.
func (n limitNotice) standing(key, model, user string, now time.Time) bool {
	switch {
	case n.Key != key || n.Model != model || !limitModel.MatchString(model) || redact.Text(model) != model:
		return false
	case n.Agent != "" && n.Agent != "plugin:"+agyCLI && n.Agent != agyCLI:
		return false
	case n.User != "" && accountKey(n.User) != user:
		return false
	case n.Why != "quota" || n.Status != 429:
		return false
	}
	return !n.At.IsZero() && !n.At.After(now) && n.Until.After(now) && n.Until.Sub(n.At) <= longestLimit
}

// AgyLimitNotices implements host.LimitNoticeReader. Magpie keys the
// refusal of one model of an account "agy-cli@<account name in lower
// case>/<model>"; one of a whole account names no model and is left out.
// The file is read once for all accounts, and not at all without an
// agy-cli account. A missing file means no refusal. An entry that is not of
// this format is left out; its values are in no error.
func (h *Host) AgyLimitNotices(accounts []host.Account, now time.Time) (map[string][]host.LimitNotice, error) {
	type owner struct{ pin, user, prefix string }
	var owners []owner
	for _, a := range accounts {
		if user := accountKey(a.User); user != "" && accountProvider(a) == agyCLI {
			owners = append(owners, owner{a.Pin, user, agyCLI + "@" + user + "/"})
		}
	}
	if len(owners) == 0 || strings.TrimSpace(h.ConfigDir) == "" {
		return nil, nil
	}
	raw, err := readLimitNotices(filepath.Join(h.ConfigDir, limitNoticesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string][]host.LimitNotice{}
	for key, entry := range raw {
		for _, o := range owners {
			model, ok := strings.CutPrefix(key, o.prefix)
			if !ok {
				continue
			}
			var n limitNotice
			if json.Unmarshal(entry, &n) == nil && n.standing(key, model, o.user, now) {
				out[o.pin] = append(out[o.pin], host.LimitNotice{Model: model, Until: n.Until.UTC()})
			}
		}
	}
	for _, notices := range out {
		slices.SortFunc(notices, func(a, b host.LimitNotice) int { return cmp.Compare(a.Model, b.Model) })
	}
	return out, nil
}

// readLimitNotices reads the entries of the file at path by their keys,
// each still undecoded. A file that is not regular or is larger than
// maxLimitNotices is not read.
func readLimitNotices(path string) (map[string]json.RawMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w: not a regular file", limitNoticesFile, host.ErrFormat)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxLimitNotices+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxLimitNotices {
		return nil, fmt.Errorf("%s: %w: larger than %d bytes", limitNoticesFile, host.ErrFormat, maxLimitNotices)
	}
	var entries map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\ufeff")), &entries) != nil {
		return nil, fmt.Errorf("%s: %w: not an object", limitNoticesFile, host.ErrFormat)
	}
	return entries, nil
}
