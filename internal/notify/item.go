package notify

import (
	"slices"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// Scopes of an Item besides config.ScopeAccount and config.ScopeTotal.
const (
	// ScopeGlobal is a reset signal, which is about no account.
	ScopeGlobal = "global"
	// ScopeBoth is a window only one account has: its quota is the
	// account's and the total at once. It stays inside this package and
	// the engine: a channel gets the scope it selected.
	ScopeBoth = "both"
)

// Item is what a Message says about one quota window, or one window of a
// reset signal, in fields: channels are filtered by it, and the MCP inbox
// keeps it in place of the text. It holds no text of a third party.
type Item struct {
	elapsed bool
	due     *reminder
	// Type is one of the types of notification_channels.
	Type string `json:"type"`
	// Scope is ScopeAccount, ScopeTotal, ScopeGlobal or ScopeBoth.
	Scope    string `json:"scope"`
	Provider string `json:"provider"`
	// Group is the name of the quota group without the account.
	Group string `json:"group,omitempty"`
	// Account is the masked name the MCP tools give the account, for
	// ScopeAccount only.
	Account string `json:"account,omitempty"`
	// Window is the ID of the window.
	Window            string   `json:"window,omitempty"`
	AvailableAccounts *int     `json:"available_accounts,omitempty"`
	TotalAccounts     int      `json:"total_accounts,omitempty"`
	RemainingPercent  *float64 `json:"remaining_percent,omitempty"`
	// ResetAt is the known time of the reset in RFC 3339, empty for a
	// date, a range or a deadline.
	ResetAt string `json:"reset_at,omitempty"`
	// Recovery is when the window is expected to have quota again, for
	// TypeExhausted only. Unlike ResetAt, it counts the other windows that
	// apply, and it is an estimate.
	Recovery *store.RecoveryEstimate `json:"recovery_estimate,omitempty"`
	// totalRecovery takes the place of Recovery when an item of ScopeBoth
	// goes out as the total (groupEstimate).
	totalRecovery *store.RecoveryEstimate
	// Source is the kind of the site a reset signal comes from
	// (ResetSource Kind).
	Source string   `json:"source,omitempty"`
	Models []string `json:"models,omitempty"`
	// Confidence is that of the site, from 0 to 100.
	Confidence *float64 `json:"confidence,omitempty"`
}

// route reports whether a channel with filter takes item, and returns it
// with the scope the channel takes it for. A nil filter takes everything.
func route(filter *config.NotificationChannel, item Item) (Item, bool) {
	if filter == nil {
		return item, true
	}
	if !slices.Contains(filter.Types, item.Type) {
		return item, false
	}
	if item.Scope == ScopeBoth {
		item.Scope = config.ScopeTotal
		if slices.Contains(filter.Scopes, config.ScopeAccount) {
			item.Scope = config.ScopeAccount
		} else {
			item.Recovery = item.totalRecovery
		}
	}
	if item.Scope != config.ScopeAccount {
		item.Account = ""
	}
	return item, item.Scope == ScopeGlobal || slices.Contains(filter.Scopes, item.Scope)
}

// only returns m with the items keep marks, for a channel that takes them as
// the total when total is set. ok is false when none is marked, and when m
// cannot be split: it then must not go to a channel that did not select all
// of it.
func (m Message) only(keep []bool, total bool) (part Message, ok bool) {
	all := !slices.Contains(keep, false)
	switch {
	case !slices.Contains(keep, true):
		return Message{}, false
	case all && (!total || m.subset == nil):
		return m, true
	case m.subset == nil:
		return Message{}, false
	}
	return m.subset(keep, total), true
}
