package engine

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// inboxFileName is the file of the notification inbox in the data
// directory.
const inboxFileName = "notifications.json"

const (
	inboxMaxText   = 120 // characters of a group, account or window
	inboxMaxModels = 20
	// The steps and the other windows of a recovery estimate.
	inboxMaxSteps   = 20
	inboxMaxWindows = 10
)

// inboxModel is a model or model scope of a reset site, such as gemini or
// all_models. Anything else the site writes there is left out.
var inboxModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,63}$`)

// inboxSources maps the source of a reset signal to the provider whose
// quota it is about.
var inboxSources = map[string]string{"codex_reset": "codex", "agy_reset": "antigravity"}

// enqueueNotifications puts the notifications selected for MCP into the
// inbox that get_notifications reads, one item for each window. They are on
// disk when it returns; on an error none of them is kept, and the caller
// may hand them over again. Without an error the caller must not: each call
// adds its items (store.Inbox.Append). It does nothing while the MCP channel
// is off. The caller must not hold mu.
func (e *Engine) enqueueNotifications(items []notify.Item) error {
	out := make([]store.InboxItem, 0, len(items))
	for _, item := range items {
		clean, ok := inboxItem(item)
		if !ok {
			// A retry would fail the same way, so it is no error.
			e.logf("warn", "一条通知的类型、范围或服务无效，未放入 MCP 通知收件箱")
			continue
		}
		// A reset signal has an item for each of its windows, which the
		// inbox does not keep: they are one notification.
		if clean.Source != "" && slices.ContainsFunc(out, func(other store.InboxItem) bool { return reflect.DeepEqual(other, clean) }) {
			continue
		}
		out = append(out, clean)
	}
	if err := e.inbox.Append(out, e.now()); err != nil {
		return fmt.Errorf("写入 MCP 通知收件箱失败：%w", err)
	}
	return nil
}

// inboxItem is item as the inbox keeps it: only the fields that belong to
// its scope, checked or bounded, since a model reads them. ok is false for
// an unknown type, scope or provider.
func inboxItem(item notify.Item) (out store.InboxItem, ok bool) {
	out = store.InboxItem{Type: item.Type, Scope: item.Scope}
	if reset := quota.ParseTime(item.ResetAt); !reset.IsZero() {
		out.ResetAt = reset.UTC().Format(time.RFC3339)
	}
	switch item.Type {
	case "notice", "low", "critical", "exhausted", "recovery", "reminder":
		provider := providers.Lookup(item.Provider)
		if provider == nil || item.Scope != "account" && item.Scope != "total" {
			return out, false
		}
		out.Provider = provider.ID
		out.Group, out.Window = inboxText(item.Group), inboxText(item.Window)
		if item.Scope == "account" {
			out.Account = inboxText(item.Account)
		}
		out.RemainingPercent = inboxPercent(item.RemainingPercent)
		if n := item.AvailableAccounts; item.Scope == "total" && item.Window == notify.AvailabilityWindow && n != nil && *n >= 0 && *n <= item.TotalAccounts && item.TotalAccounts > 0 {
			out.AvailableAccounts, out.TotalAccounts = new(*n), item.TotalAccounts
		}
		if item.Type == "exhausted" {
			out.RecoveryEstimate = inboxRecovery(item.Recovery)
		}
	case "reset_scheduled", "reset_completed":
		provider, known := inboxSources[item.Source]
		if !known || item.Scope != "global" {
			return out, false
		}
		out.Provider, out.Source = provider, item.Source
		for _, model := range item.Models {
			if inboxModel.MatchString(model) && len(out.Models) < inboxMaxModels {
				out.Models = append(out.Models, model)
			}
		}
		out.Confidence = inboxPercent(item.Confidence)
	default:
		return out, false
	}
	return out, true
}

// inboxRecovery is r with what is valid of it, and the earliest steps when
// there are too many; what is left out makes it incomplete.
func inboxRecovery(r *store.RecoveryEstimate) *store.RecoveryEstimate {
	if r == nil {
		return nil
	}
	out := &store.RecoveryEstimate{Steps: []store.RecoveryStep{}, Incomplete: r.Incomplete}
	for _, step := range r.Steps {
		at, err := time.Parse(time.RFC3339, step.At)
		percent := inboxPercent(&step.RemainingPercent)
		if err != nil || percent == nil || len(out.Steps) == inboxMaxSteps {
			out.Incomplete = true
			continue
		}
		out.Steps = append(out.Steps, store.RecoveryStep{At: at.Format(time.RFC3339), RemainingPercent: *percent})
	}
	for _, w := range r.OtherWindows {
		name, percent := inboxText(w.Window), inboxPercent(&w.RemainingPercent)
		if name != "" && percent != nil && len(out.OtherWindows) < inboxMaxWindows {
			out.OtherWindows = append(out.OtherWindows, store.WindowRemaining{Window: name, RemainingPercent: *percent})
		}
	}
	return out
}

// inboxText is s on one line, bounded and with every email masked, as the
// account labels of the MCP tools are (baseAccountLabel).
func inboxText(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
	s = noteEmail.ReplaceAllStringFunc(strings.TrimSpace(s), maskEmail)
	if runes := []rune(s); len(runes) > inboxMaxText {
		s = string(runes[:inboxMaxText])
	}
	return s
}

// inboxPercent is a copy of value within 0 to 100, nil when it is unknown
// or not a number, which JSON cannot hold.
func inboxPercent(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
		return nil
	}
	percent := min(100, max(0, *value))
	return &percent
}

// notifications answers get_notifications. It reads the inbox only, so it
// does not wait for the first full poll as the quota tools do.
func (b *MCPBackend) notifications(args map[string]string) (any, error) {
	since, err := sinceArgument(args)
	if err != nil {
		return nil, err
	}
	limit, err := limitArgument(args)
	if err != nil {
		return nil, err
	}
	if args["after"] != "" && args["since"] != "" {
		return nil, errors.New("after and since cannot be used together")
	}
	if result := b.notReady(false); result != nil {
		result["note"] = "Lamplighter is starting and its notifications cannot be read yet; this is not an empty list. Keep the cursor and retry after retry_after_seconds."
		return result, nil
	}
	page, err := b.engine.inbox.Page(store.InboxQuery{After: args["after"], Since: since, Limit: limit}, b.engine.now())
	switch {
	case errors.Is(err, store.ErrInboxCursor):
		return nil, errors.New(`after must be a cursor returned by get_notifications, or "latest"`)
	case err != nil:
		return nil, errors.New("Notifications cannot be read at the moment; keep the cursor and retry later")
	}
	return page, nil
}

// sinceArgument is the since argument of a tool, zero when it is left out.
func sinceArgument(args map[string]string) (time.Time, error) {
	if args["since"] == "" {
		return time.Time{}, nil
	}
	since, err := time.Parse(time.RFC3339, args["since"])
	if err != nil {
		return time.Time{}, errors.New("since must be an RFC3339 timestamp")
	}
	return since, nil
}

// limitArgument is the limit argument of a tool, 50 when it is left out.
func limitArgument(args map[string]string) (int, error) {
	if args["limit"] == "" {
		return 50, nil
	}
	limit, err := strconv.Atoi(args["limit"])
	if err != nil || limit < 1 || limit > 100 {
		return 0, errors.New("limit must be 1-100")
	}
	return limit, nil
}
