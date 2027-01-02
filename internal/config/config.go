// Package config parses the Lamplighter configuration and keeps it in a
// file in the data directory; see Store.
package config

import (
	// Embedded so that timezone works without tzdata in the container.
	_ "time/tzdata"

	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"gopkg.in/yaml.v3"
)

// PluginID is the plugin name: the npm package is magpie-lamplighter, and
// the data directory and log lines use this name.
const PluginID = "lamplighter"

// DefaultBarkIcon is the Lamplighter logo.
const DefaultBarkIcon = "https://raw.githubusercontent.com/PosvdM/magpie-lamplighter/main/assets/logo.png"

// Provider holds the per-provider monitoring and ignition switches.
type Provider struct {
	Monitor bool              `yaml:"monitor" json:"monitor"`
	Ignite  bool              `yaml:"ignite" json:"ignite"`
	Model   string            `yaml:"model" json:"model"`
	Groups  []string          `yaml:"groups,omitempty" json:"groups,omitempty"`
	Models  map[string]string `yaml:"models,omitempty" json:"models,omitempty"`
}

// Ignition holds the daily ignition window, failure protection and global-reset settings.
type Ignition struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// AgyReset triggers a one-shot ignition on new Antigravity global resets
	// announced by Agy Reset for selected groups paused due to exhausted quota.
	AgyReset                 bool `yaml:"agy_reset" json:"agy_reset"`
	StartHour                int  `yaml:"start_hour" json:"start_hour"`
	EndHour                  int  `yaml:"end_hour" json:"end_hour"`
	GraceSeconds             int  `yaml:"grace_seconds" json:"grace_seconds"`
	FailureRetrySeconds      int  `yaml:"failure_retry_seconds" json:"failure_retry_seconds"`
	MaxTransientFailures     int  `yaml:"max_transient_failures" json:"max_transient_failures"`
	FailureBackoffMultiplier int  `yaml:"failure_backoff_multiplier" json:"failure_backoff_multiplier"`
	PostSuccessHoldSeconds   int  `yaml:"post_success_hold_seconds" json:"post_success_hold_seconds"`
}

// ResetUpdates controls forwarding of the reset signals of one site.
type ResetUpdates struct {
	Enabled              bool `yaml:"enabled" json:"enabled"`
	PollSeconds          int  `yaml:"poll_seconds" json:"poll_seconds"`
	NotifyCurrentPending bool `yaml:"notify_current_pending" json:"notify_current_pending"`
}

// Recovery notification modes.
const (
	// RecoveryOff sends no recovery notification.
	RecoveryOff = "off"
	// RecoveryAll notifies every time a window resets.
	RecoveryAll = "all"
	// RecoveryAfterCritical notifies when a window resets after its remaining
	// quota fell to critical_threshold in the cycle that ended.
	RecoveryAfterCritical = "after_critical"
	// recoveryAfterExhausted is an older mode, read as RecoveryAfterCritical.
	recoveryAfterExhausted = "after_exhausted"
)

// Reset reminder modes.
const (
	// ReminderOff sends no reminder.
	ReminderOff = "off"
	// ReminderAll reminds before every reset.
	ReminderAll = "all"
	// ReminderHasRemaining reminds only when more than critical_threshold is left.
	ReminderHasRemaining = "has_remaining"
)

// WindowModes holds one notification mode for 5-hour windows and one for
// 7-day windows.
type WindowModes struct {
	FiveHour string `yaml:"five_hour" json:"five_hour"`
	SevenDay string `yaml:"seven_day" json:"seven_day"`
}

// For returns the mode for a 7-day window when sevenDay is true and for a
// 5-hour window otherwise.
func (m WindowModes) For(sevenDay bool) string {
	if sevenDay {
		return m.SevenDay
	}
	return m.FiveHour
}

// WindowHours holds lists of hours for 5-hour windows and for 7-day
// windows.
type WindowHours struct {
	FiveHour []float64 `yaml:"five_hour" json:"five_hour"`
	SevenDay []float64 `yaml:"seven_day" json:"seven_day"`
}

// For returns the hours for a 7-day window when sevenDay is true and for a
// 5-hour window otherwise.
func (h WindowHours) For(sevenDay bool) []float64 {
	if sevenDay {
		return h.SevenDay
	}
	return h.FiveHour
}

// Limits and defaults of reset_reminder_hours. A reminder must come before
// the reset and after the window started, so the hours stay inside the
// window with half an hour or an hour to spare on each side.
const (
	MaxReminderHours = 3
	minFiveHourLead  = 0.5
	maxFiveHourLead  = 4.5
	minSevenDayLead  = 1
	maxSevenDayLead  = 167
)

// DefaultResetReminderHours returns the default of reset_reminder_hours.
func DefaultResetReminderHours() WindowHours {
	return WindowHours{FiveHour: []float64{1}, SevenDay: []float64{24}}
}

// reminderHours limits hours to [minimum, maximum], drops values that are
// not finite and duplicates, and keeps the MaxReminderHours largest, largest
// first. An empty result yields fallback.
func reminderHours(hours []float64, minimum, maximum float64, fallback []float64) []float64 {
	out := make([]float64, 0, len(hours))
	for _, h := range hours {
		if !math.IsNaN(h) && !math.IsInf(h, 0) {
			out = append(out, math.Max(minimum, math.Min(h, maximum)))
		}
	}
	if len(out) == 0 {
		return fallback
	}
	// Sorted first, so that removing duplicates compares neighbors only.
	sort.Sort(sort.Reverse(sort.Float64Slice(out)))
	out = slices.Compact(out)
	if len(out) > MaxReminderHours {
		out = out[:MaxReminderHours]
	}
	return out
}

// Webhook is a user-defined HTTP endpoint that receives every notification.
// Placeholders such as {{title}} in URL, Headers and Body are filled per
// message; package notify lists them and checks the settings.
type Webhook struct {
	URL     string            `yaml:"url" json:"url"`
	Method  string            `yaml:"method" json:"method"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// Body is the request body. Empty sends the built-in JSON message.
	Body string `yaml:"body" json:"body"`
	// SuccessJSON lists top-level fields the JSON response must contain for
	// the delivery to count. Empty accepts any 2xx response.
	SuccessJSON map[string]any `yaml:"success_json,omitempty" json:"success_json,omitempty"`
}

// ChartView is the chart choice the page keeps when remember_chart_filters
// is on: the window ("5h" or "7d"), the order ("default" or "low") and the
// range of each window, keyed by window.
type ChartView struct {
	Window string            `yaml:"window,omitempty" json:"window,omitempty"`
	Sort   string            `yaml:"sort,omitempty" json:"sort,omitempty"`
	Ranges map[string]string `yaml:"ranges,omitempty" json:"ranges,omitempty"`
}

// Config is the effective plugin configuration.
type Config struct {
	ConfigToken string  `yaml:"config_token" json:"config_token"`
	BarkURL     string  `yaml:"bark_url" json:"bark_url"`
	BarkGroup   string  `yaml:"bark_group" json:"bark_group"`
	BarkIcon    string  `yaml:"bark_icon" json:"bark_icon"`
	Webhook     Webhook `yaml:"webhook" json:"webhook"`
	// NotificationChannels selects what each notification channel takes.
	NotificationChannels NotificationChannels `yaml:"notification_channels" json:"notification_channels"`

	NoticeThreshold   float64 `yaml:"notice_threshold" json:"notice_threshold"`
	LowThreshold      float64 `yaml:"low_threshold" json:"low_threshold"`
	CriticalThreshold float64 `yaml:"critical_threshold" json:"critical_threshold"`
	// RecoveryNotify and ResetReminder hold one mode per window kind.
	RecoveryNotify WindowModes `yaml:"recovery_notify" json:"recovery_notify"`
	ResetReminder  WindowModes `yaml:"reset_reminder" json:"reset_reminder"`
	// ResetReminderHours lists how many hours before a reset the reset
	// reminder is sent, up to MaxReminderHours per window kind.
	ResetReminderHours WindowHours `yaml:"reset_reminder_hours" json:"reset_reminder_hours"`
	// Timezone is an IANA name such as Asia/Shanghai. When both Timezone and
	// TimezoneOffsetHours are empty, the plugin uses the time zone of its
	// process, which is UTC in Magpie's Docker image.
	Timezone            string   `yaml:"timezone" json:"timezone"`
	TimezoneOffsetHours *float64 `yaml:"timezone_offset_hours,omitempty" json:"timezone_offset_hours,omitempty"`

	PollIntervalSeconds   int `yaml:"poll_interval_seconds" json:"poll_interval_seconds"`
	RequestTimeoutSeconds int `yaml:"request_timeout_seconds" json:"request_timeout_seconds"`
	PassiveSkipSeconds    int `yaml:"passive_skip_seconds" json:"passive_skip_seconds"`
	PassiveSkipMaxMinutes int `yaml:"passive_skip_max_minutes" json:"passive_skip_max_minutes"`

	// PublicListen is the address of the public listener, which serves the
	// page and API when WebEnabled and /mcp when MCPEnabled, each only with
	// its key set. It runs while it serves either. The internal listener,
	// on loopback for Magpie, is set on the command line instead.
	PublicListen string `yaml:"public_listen" json:"public_listen"`
	// WebEnabled serves the page and API on the public listener, behind
	// AdminKey; an empty AdminKey keeps them off.
	WebEnabled  bool   `yaml:"web_enabled" json:"web_enabled"`
	AdminKey    string `yaml:"admin_key" json:"admin_key,omitempty"`
	AdminKeySet bool   `yaml:"-" json:"admin_key_set"`
	// MCPEnabled serves /mcp on the public listener, behind MCPKey.
	MCPEnabled bool   `yaml:"mcp_enabled" json:"mcp_enabled"`
	MCPKey     string `yaml:"mcp_key" json:"mcp_key,omitempty"`
	MCPKeySet  bool   `yaml:"-" json:"mcp_key_set"`

	Ignition  Ignition            `yaml:"ignition" json:"ignition"`
	Providers map[string]Provider `yaml:"providers" json:"providers"`
	// CodexResetUpdates forwards Did Codex Reset, AgyResetUpdates Agy Reset.
	CodexResetUpdates ResetUpdates `yaml:"codex_reset_updates" json:"codex_reset_updates"`
	AgyResetUpdates   ResetUpdates `yaml:"agy_reset_updates" json:"agy_reset_updates"`

	HistoryRetentionDays int `yaml:"history_retention_days" json:"history_retention_days"`

	// RememberChartFilters makes the page keep the chart's window, range
	// and order in ChartView and restore them when it opens.
	RememberChartFilters bool `yaml:"remember_chart_filters" json:"remember_chart_filters"`
	// RememberChartExpanded makes the page keep the expanded multi-account
	// groups of the chart in ChartExpanded.
	RememberChartExpanded bool `yaml:"remember_chart_expanded,omitempty" json:"remember_chart_expanded,omitempty"`

	// The page writes the keys below itself to keep its own state across
	// reloads and devices: in Magpie it runs in a sandboxed iframe without
	// browser storage. The plugin does not use them.
	//
	// ChartView holds the chart's window, order and range of each window.
	ChartView *ChartView `yaml:"chart_view,omitempty" json:"chart_view,omitempty"`
	// ChartExpanded lists the multi-account groups expanded in the chart.
	ChartExpanded []string `yaml:"chart_expanded,omitempty" json:"chart_expanded,omitempty"`
	// MCPPublicURL is the public address of /mcp shown in the client
	// configs, such as that of a reverse proxy with HTTPS.
	MCPPublicURL string `yaml:"mcp_public_url,omitempty" json:"mcp_public_url,omitempty"`
	// MaskAccounts blurs the account names on the page.
	MaskAccounts bool `yaml:"mask_accounts,omitempty" json:"mask_accounts,omitempty"`
	// EventsShow5hResets lists the resets of 5-hour windows in the events.
	EventsShow5hResets bool `yaml:"events_show_5h_resets,omitempty" json:"events_show_5h_resets,omitempty"`

	// HiddenGroups lists the quota groups the page does not show and that
	// send no quota notifications, as GroupID gives them, such as
	// "antigravity|Claude / GPT". They are still queried and recorded.
	HiddenGroups []string `yaml:"hidden_groups,omitempty" json:"hidden_groups,omitempty"`

	// AccountNames maps an account pin to the name Lamplighter shows for
	// it. Magpie has no way for a plugin to rename an account.
	AccountNames map[string]string `yaml:"account_names,omitempty" json:"account_names,omitempty"`
	// AccountWeights maps an account pin to the weight of the account in
	// the total of several accounts on the page. Accounts without one use
	// the default of their plan.
	AccountWeights map[string]float64 `yaml:"account_weights,omitempty" json:"account_weights,omitempty"`
	// AccountOrder lists account pins in display order. Accounts absent
	// from the list follow the provider and account-name order.
	AccountOrder []string `yaml:"account_order" json:"account_order"`
}

// DefaultProvider returns the built-in settings for provider.
func DefaultProvider(provider string) Provider {
	p := providers.Lookup(provider)
	if p == nil {
		return Provider{}
	}
	out := Provider{Monitor: p.Monitor, Ignite: p.Ignite && p.Ignition != nil}
	if p.Ignition != nil {
		out.Groups = append([]string(nil), p.Ignition.DefaultGroups...)
	}
	return out
}

// Default returns the configuration used when a key is absent.
func Default() Config {
	defaults := make(map[string]Provider)
	for _, id := range providers.IDs() {
		defaults[id] = DefaultProvider(id)
	}
	return Config{
		BarkGroup:             "Magpie",
		BarkIcon:              DefaultBarkIcon,
		NotificationChannels:  DefaultNotificationChannels(),
		NoticeThreshold:       50,
		LowThreshold:          20,
		CriticalThreshold:     10,
		RecoveryNotify:        WindowModes{FiveHour: RecoveryAfterCritical, SevenDay: RecoveryAll},
		ResetReminder:         WindowModes{FiveHour: ReminderOff, SevenDay: ReminderHasRemaining},
		ResetReminderHours:    DefaultResetReminderHours(),
		PollIntervalSeconds:   300,
		RequestTimeoutSeconds: 20,
		PassiveSkipSeconds:    60,
		PassiveSkipMaxMinutes: 30,
		PublicListen:          "127.0.0.1:8318",
		// Ignition sends model requests on the user's accounts, so a new
		// installation leaves it off until the user turns it on.
		Ignition: Ignition{
			Enabled:                  false,
			AgyReset:                 false,
			StartHour:                7,
			EndHour:                  22,
			GraceSeconds:             3,
			FailureRetrySeconds:      300,
			MaxTransientFailures:     3,
			FailureBackoffMultiplier: 3,
			PostSuccessHoldSeconds:   60,
		},
		Providers: defaults,
		CodexResetUpdates: ResetUpdates{
			Enabled:              false,
			PollSeconds:          300,
			NotifyCurrentPending: true,
		},
		AgyResetUpdates: ResetUpdates{
			Enabled:              false,
			PollSeconds:          300,
			NotifyCurrentPending: true,
		},
		HistoryRetentionDays: 40,
	}
}

// Parse reads a configuration in YAML or JSON on top of the defaults.
// Unknown keys are ignored.
func Parse(raw []byte) (Config, error) {
	cfg := Default()
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Default(), fmt.Errorf("parse plugin config: %w", err)
		}
		var overlay struct {
			Providers map[string]yaml.Node `yaml:"providers"`
		}
		if err := yaml.Unmarshal(raw, &overlay); err != nil {
			return Default(), fmt.Errorf("parse plugin config: %w", err)
		}
		// Each provider block starts from its own defaults so that a partial
		// block such as {ignite: true} keeps the other keys.
		cfg.Providers = make(map[string]Provider)
		for _, id := range providers.IDs() {
			cfg.Providers[id] = DefaultProvider(id)
		}
		// A key written as the provider ID wins over an alias or another
		// spelling of the same provider, whatever the order in the file.
		names := make([]string, 0, len(overlay.Providers))
		for name := range overlay.Providers {
			names = append(names, name)
		}
		sort.SliceStable(names, func(i, j int) bool {
			return providerKeyRank(names[i]) < providerKeyRank(names[j]) ||
				providerKeyRank(names[i]) == providerKeyRank(names[j]) && names[i] < names[j]
		})
		for _, name := range names {
			node := overlay.Providers[name]
			key := strings.ToLower(strings.TrimSpace(name))
			if p := providers.Lookup(key); p != nil {
				key = p.ID
			}
			provider := DefaultProvider(key)
			if err := node.Decode(&provider); err != nil {
				return Default(), fmt.Errorf("parse providers.%s: %w", name, err)
			}
			cfg.Providers[key] = provider
		}
	}
	cfg.normalize()
	return cfg, nil
}

// providerKeyRank orders provider keys so that exact provider IDs come last.
func providerKeyRank(name string) int {
	if p := providers.Lookup(name); p != nil && p.ID == name {
		return 1
	}
	return 0
}

// MaxGraceSeconds bounds ignition.grace_seconds: an ignition is planned
// at a slot plus grace_seconds, and must go out within the slot's
// tolerance of 10 minutes less the minute left for the request
// (ignite.SendMargin).
const MaxGraceSeconds = 300

// MaxIgnitionWaitSeconds caps post_success_hold_seconds and
// failure_retry_seconds at a day. Ignition fires at most once per slot,
// so a longer wait means nothing, and a very long one would make
// ignite.Schedule walk through years of slots or overflow time.Duration.
const MaxIgnitionWaitSeconds = 86400

func clamp(value, minimum, maximum int) int {
	if value < minimum {
		return minimum
	}
	if maximum > minimum && value > maximum {
		return maximum
	}
	return value
}

// mode returns value when it is one of allowed and allowed[0], the off
// mode, otherwise.
func mode(value string, allowed ...string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, candidate := range allowed {
		if value == candidate {
			return value
		}
	}
	return allowed[0]
}

// recoveryMode returns the recovery notification mode of value, reading
// the older after_exhausted as after_critical.
func recoveryMode(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), recoveryAfterExhausted) {
		return RecoveryAfterCritical
	}
	return mode(value, RecoveryOff, RecoveryAll, RecoveryAfterCritical)
}

func (c *Config) normalize() {
	c.BarkURL = strings.TrimRight(strings.TrimSpace(c.BarkURL), "/")
	c.BarkGroup = strings.TrimSpace(c.BarkGroup)
	c.BarkIcon = strings.TrimSpace(c.BarkIcon)
	c.Webhook.URL = strings.TrimSpace(c.Webhook.URL)
	c.Webhook.Method = strings.ToUpper(strings.TrimSpace(c.Webhook.Method))
	if c.Webhook.Method == "" {
		c.Webhook.Method = "POST"
	}
	c.NotificationChannels.normalize()
	c.PublicListen = strings.TrimSpace(c.PublicListen)
	if c.PublicListen == "" {
		c.PublicListen = "127.0.0.1:8318"
	}
	c.AdminKey = strings.TrimSpace(c.AdminKey)
	c.MCPPublicURL = strings.TrimSpace(c.MCPPublicURL)
	c.AdminKeySet = false
	c.MCPKey = strings.TrimSpace(c.MCPKey)
	c.MCPKeySet = false
	before := [3]float64{c.NoticeThreshold, c.LowThreshold, c.CriticalThreshold}
	threshold := func(value, fallback, maximum float64) float64 {
		if math.IsNaN(value) {
			value = fallback
		}
		return math.Max(0, math.Min(value, maximum))
	}
	c.NoticeThreshold = threshold(c.NoticeThreshold, 50, 100)
	c.LowThreshold = threshold(c.LowThreshold, 20, c.NoticeThreshold)
	c.CriticalThreshold = threshold(c.CriticalThreshold, 10, c.LowThreshold)
	after := [3]float64{c.NoticeThreshold, c.LowThreshold, c.CriticalThreshold}
	if before != after {
		log.Printf("normalized notice/low/critical thresholds from %v to %v", before, after)
	}
	c.Timezone = strings.TrimSpace(c.Timezone)
	if c.TimezoneOffsetHours != nil && !(*c.TimezoneOffsetHours >= -14 && *c.TimezoneOffsetHours <= 14) {
		c.TimezoneOffsetHours = nil
	}
	c.PollIntervalSeconds = clamp(c.PollIntervalSeconds, 60, 0)
	c.RequestTimeoutSeconds = clamp(c.RequestTimeoutSeconds, 5, 120)
	c.PassiveSkipSeconds = clamp(c.PassiveSkipSeconds, 0, 0)
	c.PassiveSkipMaxMinutes = clamp(c.PassiveSkipMaxMinutes, 0, 0)
	c.Ignition.StartHour = clamp(c.Ignition.StartHour, 0, 23)
	c.Ignition.EndHour = clamp(c.Ignition.EndHour, 0, 23)
	if c.Ignition.GraceSeconds > MaxGraceSeconds {
		log.Printf("ignition.grace_seconds %d is above %d, using %d", c.Ignition.GraceSeconds, MaxGraceSeconds, MaxGraceSeconds)
	}
	c.Ignition.GraceSeconds = clamp(c.Ignition.GraceSeconds, 0, MaxGraceSeconds)
	for _, wait := range []struct {
		name  string
		value *int
	}{{"failure_retry_seconds", &c.Ignition.FailureRetrySeconds}, {"post_success_hold_seconds", &c.Ignition.PostSuccessHoldSeconds}} {
		if *wait.value > MaxIgnitionWaitSeconds {
			log.Printf("ignition.%s %d is above %d, using %d", wait.name, *wait.value, MaxIgnitionWaitSeconds, MaxIgnitionWaitSeconds)
		}
	}
	c.Ignition.FailureRetrySeconds = clamp(c.Ignition.FailureRetrySeconds, 60, MaxIgnitionWaitSeconds)
	c.Ignition.MaxTransientFailures = clamp(c.Ignition.MaxTransientFailures, 1, 10)
	c.Ignition.FailureBackoffMultiplier = clamp(c.Ignition.FailureBackoffMultiplier, 1, 10)
	c.Ignition.PostSuccessHoldSeconds = clamp(c.Ignition.PostSuccessHoldSeconds, 15, MaxIgnitionWaitSeconds)
	c.CodexResetUpdates.PollSeconds = clamp(c.CodexResetUpdates.PollSeconds, 300, 0)
	c.AgyResetUpdates.PollSeconds = clamp(c.AgyResetUpdates.PollSeconds, 300, 0)
	c.HistoryRetentionDays = clamp(c.HistoryRetentionDays, 1, 365)
	c.RecoveryNotify.FiveHour = recoveryMode(c.RecoveryNotify.FiveHour)
	c.RecoveryNotify.SevenDay = recoveryMode(c.RecoveryNotify.SevenDay)
	c.ResetReminder.FiveHour = mode(c.ResetReminder.FiveHour, ReminderOff, ReminderAll, ReminderHasRemaining)
	c.ResetReminder.SevenDay = mode(c.ResetReminder.SevenDay, ReminderOff, ReminderAll, ReminderHasRemaining)
	hours := DefaultResetReminderHours()
	c.ResetReminderHours.FiveHour = reminderHours(c.ResetReminderHours.FiveHour, minFiveHourLead, maxFiveHourLead, hours.FiveHour)
	c.ResetReminderHours.SevenDay = reminderHours(c.ResetReminderHours.SevenDay, minSevenDayLead, maxSevenDayLead, hours.SevenDay)
	for name, provider := range c.Providers {
		provider.Model = strings.TrimSpace(provider.Model)
		c.Providers[name] = provider
	}
	c.HiddenGroups = hiddenGroups(c.HiddenGroups)
	for pin, name := range c.AccountNames {
		if name = strings.TrimSpace(name); name == "" {
			delete(c.AccountNames, pin)
		} else {
			c.AccountNames[pin] = name
		}
	}
	// A weight must be a positive finite number; others are dropped, so the
	// account uses the default of its plan.
	for name, weight := range c.AccountWeights {
		if !(weight > 0) || math.IsInf(weight, 0) {
			delete(c.AccountWeights, name)
		}
	}
}

// ErrSameKeys is the error of a configuration whose admin_key and mcp_key
// are the same non-empty key. Each key opens only its part of the public
// listener; one key for both would open both.
var ErrSameKeys = errors.New("admin_key 与 mcp_key 不能相同")

// ErrTimezone is the error of a timezone that is not an IANA time zone
// name known to time.LoadLocation, or is "Local"; see loadTimezone.
var ErrTimezone = errors.New("timezone 不是有效的 IANA 时区名")

// ErrMCPPublicURL is the error of an mcp_public_url that is not an http or
// https address; see MCPPublicURLValid.
var ErrMCPPublicURL = errors.New("mcp_public_url 不是有效的 http 或 https 地址")

// SameKeys reports whether admin_key and mcp_key are the same non-empty
// key. Both are trimmed by Parse.
func (c Config) SameKeys() bool { return c.AdminKey != "" && c.AdminKey == c.MCPKey }

// TimezoneValid reports whether timezone is empty or a time zone name that
// loadTimezone accepts.
func (c Config) TimezoneValid() bool {
	if c.Timezone == "" {
		return true
	}
	_, err := loadTimezone(c.Timezone)
	return err == nil
}

// loadTimezone loads the IANA time zone name. It refuses "Local", which
// time.LoadLocation takes as the time zone of the process: an empty
// timezone already means that, and a saved "Local" would follow the
// process to another machine while looking like a fixed choice.
func loadTimezone(name string) (*time.Location, error) {
	if name == "Local" {
		return nil, ErrTimezone
	}
	return time.LoadLocation(name)
}

// Check returns the reason a configuration must not be saved: ErrSameKeys,
// ErrTimezone, ErrMCPPublicURL or ErrNotificationChannels. The errors name
// the setting, never its value. A
// configuration read at startup is used despite them; see Open.
func (c Config) Check() error {
	if c.SameKeys() {
		return ErrSameKeys
	}
	if !c.TimezoneValid() {
		return ErrTimezone
	}
	if !c.MCPPublicURLValid() {
		return ErrMCPPublicURL
	}
	return c.NotificationChannels.check()
}

// hasScheme matches an address that starts with a URL scheme, the way the
// page tells whether to put https:// in front.
var hasScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// publicURLForm is the form of mcp_public_url once it has a scheme: http
// or https, a host name of ASCII letters, digits and - in labels joined by
// ., an optional port and an optional path of printable ASCII characters
// (\x21-\x7e) other than # (\x23), ? (\x3f) and \ (\x5c). Bracketed IPv6
// addresses are not accepted. The expression is written out, not taken
// from a URL parser, so that the page's publicUrl, which uses the same
// expression, accepts exactly the same addresses;
// testdata/public_urls.json holds the cases both are tested with. The
// first group is the port, the second the path.
var publicURLForm = regexp.MustCompile(`^[Hh][Tt][Tt][Pp][Ss]?://[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*(?::([0-9]{1,5}))?(/[\x21\x22\x24-\x3e\x40-\x5b\x5d-\x7e]*)?$`)

// MCPPublicURLValid reports whether mcp_public_url is empty or an http or
// https address of the form of publicURLForm. An address without a scheme counts as https, as the
// page shows it. The page copies the address into shell commands, quoted;
// the check keeps a value shared by every device a plain address. Parse
// has already trimmed the value with strings.TrimSpace.
func (c Config) MCPPublicURLValid() bool {
	value := c.MCPPublicURL
	if value == "" {
		return true
	}
	if !hasScheme.MatchString(value) {
		value = "https://" + value
	}
	m := publicURLForm.FindStringSubmatch(value)
	if m == nil {
		return false
	}
	if m[1] != "" {
		if port, _ := strconv.Atoi(m[1]); port > 65535 {
			return false
		}
	}
	return true
}

// pageStateKeys are the keys that only the page uses: its own state and
// the switches that keep it, and the public address of MCP shown in its
// client configs. See IsPageState.
var pageStateKeys = map[string]bool{
	"remember_chart_filters":  true,
	"remember_chart_expanded": true,
	"chart_view":              true,
	"chart_expanded":          true,
	"mask_accounts":           true,
	"events_show_5h_resets":   true,
	"mcp_public_url":          true,
}

// IsPageState reports whether a patch changes only keys that the plugin
// does not use, so that saving it needs nothing applied. An empty patch is
// not page state.
func IsPageState(patch map[string]json.RawMessage) bool {
	for key := range patch {
		if !pageStateKeys[key] {
			return false
		}
	}
	return len(patch) > 0
}

// SetPageState copies the keys of IsPageState from cfg.
func (c *Config) SetPageState(cfg Config) {
	c.RememberChartFilters = cfg.RememberChartFilters
	c.RememberChartExpanded = cfg.RememberChartExpanded
	c.ChartView = cfg.ChartView
	c.ChartExpanded = cfg.ChartExpanded
	c.MaskAccounts = cfg.MaskAccounts
	c.EventsShow5hResets = cfg.EventsShow5hResets
	c.MCPPublicURL = cfg.MCPPublicURL
}

// Location returns the time zone used for display and the ignition window:
// timezone when set, then timezone_offset_hours, then the time zone of the
// process.
func (c Config) Location() *time.Location {
	if c.Timezone != "" {
		if loc, err := loadTimezone(c.Timezone); err == nil {
			return loc
		}
	}
	if c.TimezoneOffsetHours != nil {
		hours := *c.TimezoneOffsetHours
		return time.FixedZone(fmt.Sprintf("UTC%+g", hours), int(hours*3600))
	}
	return time.Local
}

// GroupID identifies the quota group sourceLabel of provider across its
// accounts, as in hidden_groups and the page's chart_expanded, such as
// "antigravity|Claude / GPT".
func GroupID(provider, sourceLabel string) string {
	return provider + "|" + sourceLabel
}

// hiddenGroups trims the entries of hidden_groups and drops empty ones and
// duplicates, keeping the first.
func hiddenGroups(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// GroupHidden reports whether hidden_groups lists the quota group
// sourceLabel of provider.
func (c Config) GroupHidden(provider, sourceLabel string) bool {
	return sourceLabel != "" && slices.Contains(c.HiddenGroups, GroupID(provider, sourceLabel))
}

// Provider returns the settings for provider, falling back to its defaults.
func (c Config) Provider(name string) Provider {
	if provider, ok := c.Providers[name]; ok {
		return provider
	}
	return DefaultProvider(name)
}

// PollInterval returns the quota polling interval.
func (c Config) PollInterval() time.Duration {
	return time.Duration(c.PollIntervalSeconds) * time.Second
}

// RequestTimeout returns the timeout for one upstream HTTP request.
func (c Config) RequestTimeout() time.Duration {
	return time.Duration(c.RequestTimeoutSeconds) * time.Second
}
