package config

import (
	"errors"
	"fmt"
	"slices"
)

// Notification types, as in the types of notification_channels.
const (
	TypeNotice         = "notice"
	TypeLow            = "low"
	TypeCritical       = "critical"
	TypeExhausted      = "exhausted"
	TypeRecovery       = "recovery"
	TypeReminder       = "reminder"
	TypeResetScheduled = "reset_scheduled"
	TypeResetCompleted = "reset_completed"
)

// Notification scopes, as in the scopes of notification_channels: the quota
// of one account, or the weighted total of the accounts that share a quota
// group and window.
const (
	ScopeAccount = "account"
	ScopeTotal   = "total"
)

func notificationTypes() []string {
	return []string{TypeNotice, TypeLow, TypeCritical, TypeExhausted, TypeRecovery, TypeReminder, TypeResetScheduled, TypeResetCompleted}
}

// NotificationChannel selects the quota notifications and reset signals one
// channel takes. An empty list takes none.
type NotificationChannel struct {
	// Scopes applies to quota notifications only: a reset signal is about
	// no account.
	Scopes []string `yaml:"scopes" json:"scopes"`
	Types  []string `yaml:"types" json:"types"`
}

// MCPNotifications is the channel of the get_notifications tool. Enabled is
// independent of mcp_enabled: the tool also reaches agents through Magpie.
type MCPNotifications struct {
	Enabled             bool `yaml:"enabled" json:"enabled"`
	NotificationChannel `yaml:",inline"`
}

// NotificationChannels holds the selection of each channel. Bark and webhook
// also need their address; the selection does not turn them on.
type NotificationChannels struct {
	Bark    NotificationChannel `yaml:"bark" json:"bark"`
	Webhook NotificationChannel `yaml:"webhook" json:"webhook"`
	MCP     MCPNotifications    `yaml:"mcp" json:"mcp"`
}

// DefaultNotificationChannels returns the default of notification_channels.
func DefaultNotificationChannels() NotificationChannels {
	push := func() NotificationChannel {
		return NotificationChannel{Scopes: []string{ScopeAccount}, Types: notificationTypes()}
	}
	return NotificationChannels{
		Bark:    push(),
		Webhook: push(),
		MCP: MCPNotifications{NotificationChannel: NotificationChannel{
			Scopes: []string{ScopeTotal},
			Types:  []string{TypeCritical, TypeExhausted, TypeRecovery, TypeResetCompleted},
		}},
	}
}

// normalize gives a list that is null the default. A list that is present
// and empty stays empty.
func (c *NotificationChannels) normalize() {
	defaults := DefaultNotificationChannels()
	for _, channel := range []struct{ value, fallback *NotificationChannel }{
		{&c.Bark, &defaults.Bark}, {&c.Webhook, &defaults.Webhook},
		{&c.MCP.NotificationChannel, &defaults.MCP.NotificationChannel},
	} {
		if channel.value.Scopes == nil {
			channel.value.Scopes = channel.fallback.Scopes
		}
		if channel.value.Types == nil {
			channel.value.Types = channel.fallback.Types
		}
	}
}

// ErrNotificationChannels is the error of a notification_channels with a
// scope or type that does not exist.
var ErrNotificationChannels = errors.New("notification_channels 含有未知的范围或类型")

// check names the first list with an unknown value, without the value.
func (c NotificationChannels) check() error {
	types, scopes := notificationTypes(), []string{ScopeAccount, ScopeTotal}
	for _, channel := range []struct {
		name  string
		value NotificationChannel
	}{{"bark", c.Bark}, {"webhook", c.Webhook}, {"mcp", c.MCP.NotificationChannel}} {
		for _, list := range []struct {
			name            string
			values, allowed []string
		}{{"scopes", channel.value.Scopes, scopes}, {"types", channel.value.Types, types}} {
			for _, value := range list.values {
				if !slices.Contains(list.allowed, value) {
					return fmt.Errorf("%w：%s.%s", ErrNotificationChannels, channel.name, list.name)
				}
			}
		}
	}
	return nil
}

// MCPNotificationsEnabled reports whether notifications are kept for the
// get_notifications tool.
func (c Config) MCPNotificationsEnabled() bool { return c.NotificationChannels.MCP.Enabled }
