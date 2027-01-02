package magpie

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

const (
	// toldPath names, on GET, the models an account rests on (ToldPath in
	// Magpie's internal/gateway/told_owner.go, read at v0.1.8230).
	toldPath = "/v1/magpie/told"
	// unrestPath lifts one rest (UnrestPath in Magpie's
	// internal/gateway/unrest_owner.go).
	unrestPath = "/v1/magpie/unrest"
	// restsFile holds the rests Magpie keeps over a restart: out of credit,
	// disabled by the vendor, a model the plan lacks (rest_store.go).
	restsFile = "rests.json"
	// agyAgent is the agent of an agy-cli account in Magpie's rests.
	agyAgent = "plugin:" + agyCLI
)

// liftTimeout bounds a whole LiftAgyRest call. Tests shorten it.
var liftTimeout = 15 * time.Second

// LiftAgyRest implements host.AgyRestLifter. Magpie's unrest lifts
// whatever rests by a key, so everything that says what the rest is for is
// checked first, and the local files again right before the request:
//
//   - limit-notices.json has the refusal, given before the reset, with its
//     agent and user, and no quota refusal of the whole account.
//   - The account list has the account, switched on, under the same user.
//   - The told models have the model and not "", the whole account. They
//     are the rests for quota until a time the vendor named, and also those
//     for credit, which leave an earlier notice as it is.
//   - rests.json, where Magpie keeps the rests for credit, has none in
//     force for the model or the account.
//
// Magpie has no conditional unrest: a refusal it gets between the last
// check and the unrest is lifted too.
func (h *Host) LiftAgyRest(ctx context.Context, account host.Account, model string, before time.Time) (bool, error) {
	user := accountKey(account.User)
	if user == "" || accountProvider(account) != agyCLI || before.IsZero() || before.After(now()) || strings.TrimSpace(h.ConfigDir) == "" {
		return false, nil
	}
	if !h.onLoopback() {
		return false, errors.New("MAGPIE_ADDR 不是本机回环地址，不能解除额度暂停")
	}
	ctx, cancel := context.WithTimeout(ctx, liftTimeout)
	defer cancel()
	lifted, err := h.liftAgyRest(ctx, account.Pin, user, model, before)
	if err != nil {
		return false, fmt.Errorf("lift agy-cli rest: %w", withoutDetail(err))
	}
	return lifted, nil
}

func (h *Host) liftAgyRest(ctx context.Context, pin, user, model string, before time.Time) (bool, error) {
	notice, ok, err := h.liftable(user, model, before)
	if err != nil || !ok {
		return false, err
	}
	listed, err := h.listAccounts(ctx)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(listed, func(a listedAccount) bool {
		return a.Pin == pin && a.Provider == agyCLI && a.Kind == "account" && *a.On && accountKey(a.User) == user
	}) {
		return false, nil
	}
	// "models" is null when nothing rests.
	var told struct {
		Models []string `json:"models"`
	}
	query := url.Values{"agent": {agyAgent}, "user": {user}}
	if err := h.gatewayJSON(ctx, http.MethodGet, toldPath+"?"+query.Encode(), &told); err != nil {
		return false, err
	}
	if !slices.Contains(told.Models, model) || slices.Contains(told.Models, "") {
		return false, nil
	}
	again, ok, err := h.liftable(user, model, before)
	if err != nil || !ok || !again.At.Equal(notice.At) || !again.Until.Equal(notice.Until) {
		return false, err
	}
	body, err := json.Marshal(map[string]string{"key": notice.Key})
	if err != nil {
		return false, err
	}
	var answer struct {
		Lifted bool `json:"lifted"`
	}
	if err := h.gatewaySend(ctx, http.MethodPost, unrestPath, body, &answer); err != nil {
		return false, err
	}
	return answer.Lifted, nil
}

// liftable is the quota refusal of model for user that Magpie's files show
// standing, given before the cutoff. ok is false when there is none, when it
// does not name its agent and user, or when the files show the account out
// of quota as a whole or a rest of another kind.
func (h *Host) liftable(user, model string, before time.Time) (n limitNotice, ok bool, err error) {
	at, whole := now(), agyCLI+"@"+user
	key := whole + "/" + model
	notices, err := readKeptEntries(h.ConfigDir, limitNoticesFile)
	if err != nil {
		return limitNotice{}, false, err
	}
	entry, ok := notices[key]
	if !ok {
		return limitNotice{}, false, nil
	}
	if json.Unmarshal(entry, &n) != nil || !n.standing(key, model, user, at) || n.Agent != agyAgent || n.User == "" || !n.At.Before(before) {
		return limitNotice{}, false, nil
	}
	if entry, ok := notices[whole]; ok {
		var w limitNotice
		if json.Unmarshal(entry, &w) != nil {
			return limitNotice{}, false, fmt.Errorf("%s: %w", limitNoticesFile, host.ErrFormat)
		}
		// A quota refusal that names no time is kept until the account
		// answers again.
		if w.Until.After(at) || w.Until.IsZero() && w.Why == "quota" {
			return limitNotice{}, false, nil
		}
	}
	rests, err := readKeptEntries(h.ConfigDir, restsFile)
	if err != nil {
		return limitNotice{}, false, err
	}
	for _, k := range []string{key, whole} {
		entry, ok := rests[k]
		if !ok {
			continue
		}
		var rest struct {
			Until time.Time `json:"until"`
		}
		if json.Unmarshal(entry, &rest) != nil || rest.Until.IsZero() {
			return limitNotice{}, false, fmt.Errorf("%s: %w", restsFile, host.ErrFormat)
		}
		if rest.Until.After(at) {
			return limitNotice{}, false, nil
		}
	}
	return n, true, nil
}

// readKeptEntries is readEntries of a file in dir; a missing file has no
// entries.
func readKeptEntries(dir, name string) (map[string]json.RawMessage, error) {
	entries, err := readEntries(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// onLoopback reports whether the gateway is reached over plain HTTP at a
// loopback address or localhost, the only way Magpie takes an unrest.
func (h *Host) onLoopback() bool {
	target, err := h.gatewayURL("")
	if err != nil {
		return false
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return strings.EqualFold(u.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
}

// withoutDetail is err without the words of a gateway answer, which can
// name the account, and without local paths.
func withoutDetail(err error) error {
	var hostErr *host.Error
	var pathErr *fs.PathError
	switch {
	case errors.As(err, &hostErr) && hostErr.Status != 0:
		quiet := *hostErr
		quiet.Message = quiet.Method
		return &quiet
	case errors.Is(err, host.ErrFormat):
		return host.ErrFormat
	case errors.As(err, &pathErr):
		return fmt.Errorf("%s: %w", filepath.Base(pathErr.Path), pathErr.Err)
	}
	return err
}
