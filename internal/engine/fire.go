package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// maxCandidates limits how many models one ignition tries.
const maxCandidates = 6

// exhaustedWindow returns a window of the group other than the 5-hour one
// that is used up and has not reset yet. While it lasts, every request on
// the account is rejected, so ignition waits for it.
func exhaustedWindow(g GroupView, now time.Time) (WindowView, bool) {
	for _, w := range g.Windows {
		if quota.IsFiveHour(w.Window) {
			continue
		}
		if w.Remaining <= notify.ExhaustedRemaining && (w.Reset.IsZero() || w.Reset.After(now)) {
			return w, true
		}
	}
	return WindowView{}, false
}

// TargetView is the ignition status of one quota group.
type TargetView struct {
	Key                 string    `json:"key"`
	Label               string    `json:"label"`
	Provider            string    `json:"provider"`
	AuthIndex           string    `json:"auth_index"`
	NextDue             time.Time `json:"next_due"`
	Reset               time.Time `json:"reset,omitempty"`
	Rolling             bool      `json:"rolling"`
	LastSuccess         time.Time `json:"last_success,omitempty"`
	LastAttempt         time.Time `json:"last_attempt,omitempty"`
	LastModel           string    `json:"last_model,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	CircuitUntil        time.Time `json:"circuit_until,omitempty"`
	CircuitReason       string    `json:"circuit_reason,omitempty"`
	// BlockedWindow names a used-up window that holds ignition back, and
	// BlockedUntil is its reset, zero when unknown.
	BlockedWindow string    `json:"blocked_window,omitempty"`
	BlockedUntil  time.Time `json:"blocked_until,omitempty"`
	// UsageWithheld marks a target of an account whose usage Magpie
	// withholds (Cred.usageWithheld): it has no reading, so Reset is zero
	// and Rolling false, and NextDue comes from the last success
	// (withheldReset).
	UsageWithheld bool `json:"usage_withheld,omitempty"`
	// FromLastSuccess marks a target of an account Magpie reads only when
	// asked (Cred.askedOnly) whose reading tells nothing of its current
	// 5-hour window (askedReset): Reset is zero and Rolling false, and
	// NextDue comes from the last success, as for UsageWithheld.
	// Such a target whose 5-hour window is a placeholder of one that has
	// not started (askedRolling) has Rolling set and Reset zero, and is
	// due at the next slot.
	FromLastSuccess bool `json:"from_last_success,omitempty"`
	// Held tells why automatic ignition of the target waits for Magpie,
	// heldUnread or heldResetUnknown, "" when it does not; NextDue is
	// then zero. A manual ignition still runs.
	Held string `json:"held,omitempty"`
	// Unread is set for a target whose group is kept without windows
	// while Magpie cannot read the account (GroupView unread):
	// unreadSignIn when Magpie says the account has to be signed in
	// again, otherwise unreadFailed. UnreadReason is Magpie's reason.
	Unread       string `json:"unread,omitempty"`
	UnreadReason string `json:"unread_reason,omitempty"`
}

// The values of TargetView Unread, GroupStatus Unread and AccountStatus
// Unread.
const (
	unreadFailed = "unreadable"
	unreadSignIn = "sign_in"
)

// unreadOfLocked is the Unread value and reason of the account pin, ""
// when its groups are not kept unread. The caller holds mu.
func (e *Engine) unreadOfLocked(pin string) (string, string) {
	u, ok := e.keptUnread[pin]
	if !ok {
		return "", ""
	}
	if u.signIn {
		return unreadSignIn, u.reason
	}
	return unreadFailed, u.reason
}

// The reasons automatic ignition of a target of an account whose quota
// comes only from Magpie waits (keptHeldLocked).
const (
	// heldUnread: the account has a keptTrouble, as when Magpie's card
	// says that its last attempt to read the account failed. Its windows
	// are then an earlier reading, whose passed resets are not taken as
	// renewals (renewElapsed); ignition waits for a reading Magpie stands
	// by.
	heldUnread = "unread"
	// heldResetUnknown: the 5-hour window may be running, but its reading
	// tells no reset, as when Magpie could not read the reset in Claude
	// Code's /usage. A window used is running. A window with nothing used
	// and no reset is how Magpie shows one that has not started, or whose
	// reset has passed since its reading (elapsed in Magpie's
	// internal/provider/subscription_usage.go), and is ignited; but while
	// the reset of the window's last kept reading with one
	// (keptFiveReset) is still to come, Magpie can only have failed to
	// read the reset, and it waits for that reset. Without such a reading,
	// as after a restart, the window counts as not started: an ignition
	// too many costs one small request.
	heldResetUnknown = "reset_unknown"
)

// keptHeldLocked is why automatic ignition of group waits for Magpie, one
// of the held reasons, "" when it does not. A group of an account Magpie
// reads only when asked never waits: Magpie reads it only when the user
// asks, and askedReset falls back on the last successful ignition. The
// caller holds mu.
func (e *Engine) keptHeldLocked(group *GroupView) string {
	cred := e.creds[group.AuthIndex]
	if cred == nil || !cred.keptOnly() || cred.askedOnly() {
		return ""
	}
	if e.keptTrouble[group.AuthIndex] != "" {
		return heldUnread
	}
	if w, ok := group.fiveHour(); ok && w.Reset.IsZero() && (w.Remaining < 100 || e.keptFiveReset[group.Key].After(e.now())) {
		return heldResetUnknown
	}
	return ""
}

type target struct {
	group  GroupView
	cred   *Cred
	reset  time.Time
	source string
	// fromLastSuccess is set for a target of an account Magpie reads only
	// when asked whose reset is withheldReset (askedReset).
	fromLastSuccess bool
	// placeholder is set for a target whose 5-hour window is a placeholder
	// of one that has not started (askedPlaceholder).
	placeholder bool
	// held is keptHeldLocked of the group when the target was collected.
	held string
	// unread and unreadReason are unreadOfLocked of the account for a
	// group kept unread.
	unread, unreadReason string
	// automatic marks the requests of an automatic ignition, which pass
	// admit before they are sent.
	automatic bool
}

// groupIgnitable reports whether ignition is enabled for the group: its
// provider is monitored and ignited, and the group is selected. For a
// provider with group checkboxes (providers.Ignition.Groups), groups lists
// the checked ones: an empty list selects none, and a list that is absent
// or null selects the default groups. For other providers an empty list
// selects every group.
func groupIgnitable(cfg config.Config, provider, sourceLabel string) bool {
	spec := providers.Lookup(provider)
	if spec == nil || spec.Ignition == nil {
		return false
	}
	p := cfg.Provider(provider)
	if !p.Monitor || !p.Ignite {
		return false
	}
	groups := p.Groups
	if len(spec.Ignition.Groups) > 0 {
		if groups == nil {
			groups = spec.Ignition.DefaultGroups
		}
		if len(groups) == 0 {
			return false
		}
	} else if len(groups) == 0 {
		return true
	}
	label := strings.ToLower(strings.TrimSpace(sourceLabel))
	for _, allowed := range groups {
		if strings.ToLower(strings.TrimSpace(allowed)) == label {
			return true
		}
	}
	return false
}

// ignitionTarget reports whether group is an ignition target under cfg: it
// has a 5-hour window, is a group of an account whose usage Magpie
// withholds or that Magpie reads only when asked, or is kept without
// windows while Magpie cannot read its account and had one (GroupView
// unreadFive), and groupIgnitable accepts it. ignition.enabled is checked by
// the callers: a manual ignition ignores it. Automatic and manual
// ignition, the admission of each automatic request (admit) and the
// magpie_warmup list of the status all use this rule.
func ignitionTarget(cfg config.Config, group *GroupView) bool {
	if !groupIgnitable(cfg, group.Provider, group.SourceLabel) {
		return false
	}
	_, ok := group.fiveHour()
	return ok || group.withheld || group.asked || group.unreadFive
}

// withheldReset is when the 5-hour window of a target of an account whose
// usage Magpie withholds ends, as far as Lamplighter can tell without a
// reading: 5 hours after its last successful ignition, zero when it has
// none. Schedule.DueAfter then ignites it at the next slot when it has
// none, and otherwise at the first slot from 5 hours plus grace_seconds
// after the last success on (see target.dueAt). A window the user started
// with a request of their own is not seen: the target is ignited all the
// same.
func withheldReset(ts *store.TargetState) time.Time {
	if ts.LastSuccessEpoch <= 0 {
		return time.Time{}
	}
	return epochTime(ts.LastSuccessEpoch).Add(quota.FiveHours)
}

// placeholderSlack is how far from 5 hours after Magpie's reading the
// reset of a placeholder of a 5-hour window that has not started may lie,
// and how far from 5 hours after the last success the reset of the window
// that success started (askedPlaceholder); Magpie's warm-up takes a window
// as idle within the same 10 minutes of its whole length.
const placeholderSlack = 10 * time.Minute

// magpieReadAt is when Magpie read w: MagpieReadAt, else ReadAt.
func magpieReadAt(w WindowView) time.Time {
	if !w.MagpieReadAt.IsZero() {
		return w.MagpieReadAt
	}
	return w.ReadAt
}

// askedPlaceholder reports whether w, the 5-hour window of a group of an
// account Magpie reads only when asked (agy-cli), is a placeholder of a
// window that has not started, which agy shows as a full window that
// resets 5 hours after the reading: full, with a reset at least 5 hours
// less placeholderSlack after Magpie read it, and not the reset of the
// window the last success (last, zero when there is none) started, 5
// hours after it within placeholderSlack. The time of the reading decides,
// not now, so an old reading is judged as when it was taken. Without a
// last success, as before the first ignition or with a state.json that
// has none, the full window is taken as a placeholder.
func askedPlaceholder(w WindowView, last time.Time) bool {
	read := magpieReadAt(w)
	if w.Remaining < 100 || w.Reset.IsZero() || read.IsZero() || w.Reset.Sub(read) < quota.FiveHours-placeholderSlack {
		return false
	}
	if !last.IsZero() {
		if d := w.Reset.Sub(last.Add(quota.FiveHours)); d >= -placeholderSlack && d <= placeholderSlack {
			return false
		}
	}
	return true
}

// askedRolling reports whether the 5-hour window of group, a group of an
// account Magpie reads only when asked, is a placeholder Magpie read after
// the last success ts.LastSuccessEpoch (askedPlaceholder): the window has
// not started. The target is ignited at the next slot, and the window
// shows without its reset, as a rolling placeholder of Codex does.
func askedRolling(group GroupView, ts *store.TargetState) bool {
	w, ok := group.fiveHour()
	if !ok || !group.asked {
		return false
	}
	last := epochTime(ts.LastSuccessEpoch)
	return askedPlaceholder(w, last) && magpieReadAt(w).After(last)
}

// askedReset is when the 5-hour window of group, a group of an account
// Magpie reads only when asked, ends as far as Lamplighter can tell, and
// whether its reading tells it (read). Magpie reads such an account
// rarely, so its reading can be older than the target's last successful
// ignition ts.LastSuccessEpoch, which started a window the reading does
// not show. The reset only tells whether the window runs at a slot:
// Schedule.DueAfter ignites the target at a slot all the same.
//
//   - A placeholder of a window that has not started (askedPlaceholder)
//     read after the last success (or with none): zero, so that the
//     target is ignited at the next slot. Read before the last success,
//     the placeholder tells nothing of the window that success started:
//     withheldReset.
//   - A reset in the reading that comes after the last success is the
//     reset of the window running at the reading, which the last success,
//     if any, fell into: it is the reset.
//   - A window renewElapsed renewed after its reset passed, a reset that
//     comes after the last success: that reset (WindowView Elapsed), so
//     that the target is ignited as for the reading before the renewal,
//     grace_seconds after it when it fell within the tolerance of a slot,
//     and otherwise at the next slot (Schedule.DueAfter).
//   - A full window without a reset, as Magpie shows one that has not
//     started or whose reset passed since its reading, read after the
//     last success (or with none), has not started: zero, so that the
//     target is ignited at the next slot.
//   - Otherwise, as without a reading, a window used without a reset or a
//     reading from before the last success, the reset is withheldReset:
//     5 hours after the last success, zero when there is none.
func askedReset(group GroupView, ts *store.TargetState) (reset time.Time, read bool) {
	last := epochTime(ts.LastSuccessEpoch)
	if w, ok := group.fiveHour(); ok {
		switch {
		case askedPlaceholder(w, last):
			if magpieReadAt(w).After(last) {
				return time.Time{}, true
			}
		case !w.Reset.IsZero() && w.Reset.After(last):
			return w.Reset, true
		case w.Reset.IsZero() && !w.Elapsed.IsZero():
			if w.Elapsed.After(last) {
				return w.Elapsed, true
			}
		case w.Reset.IsZero() && w.Remaining >= 100 && w.ReadAt.After(last):
			return time.Time{}, true
		}
	}
	return withheldReset(ts), false
}

// collectTargets returns the groups that are ignition targets
// (ignitionTarget). The reset of a target of an account whose usage Magpie
// withholds is withheldReset, and that of one read only when asked
// askedReset; that of another target is its 5-hour window's, or the reset
// that passed of a window renewed since (quota.Window Elapsed).
func (e *Engine) collectTargets(cfg config.Config) []target {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []target
	for _, group := range e.groups {
		cred := e.creds[group.AuthIndex]
		if cred == nil || !ignitionTarget(cfg, group) {
			continue
		}
		w, _ := group.fiveHour()
		snapshot := *group
		snapshot.Windows = append([]WindowView(nil), group.Windows...)
		t := target{group: snapshot, cred: cred, reset: w.Reset, source: string(w.Source), held: e.keptHeldLocked(group)}
		if group.unread {
			t.unread, t.unreadReason = e.unreadOfLocked(group.AuthIndex)
		}
		switch {
		case group.withheld && e.state != nil:
			t.reset = withheldReset(e.state.Target(group.Key))
		case !group.asked && w.Reset.IsZero() && !w.Elapsed.IsZero():
			// A window renewElapsed renewed after its reset passed keeps
			// that reset, as for an account read only when asked: the
			// target still waits for grace_seconds after it, and its slot
			// is the one the reset falls in (Schedule.DueAt).
			t.reset = w.Elapsed
		case group.asked && e.state != nil:
			var read bool
			t.reset, read = askedReset(snapshot, e.state.Target(group.Key))
			t.fromLastSuccess = !read
			t.placeholder = askedRolling(snapshot, e.state.Target(group.Key))
		}
		out = append(out, t)
	}
	sortTargets(out)
	return out
}

// dueAt returns when t should be ignited next: Schedule.DueAfter for a
// target of an account whose usage Magpie withholds or that Magpie reads
// only when asked, whose reset is withheldReset or askedReset, so that it
// waits for reset plus grace_seconds, within the tolerance of a slot,
// however late the engine checks; Schedule.DueAt for the others.
func (t target) dueAt(schedule ignite.Schedule, ts *store.TargetState, now time.Time) time.Time {
	if t.group.withheld || t.group.asked {
		return schedule.DueAfter(ts, t.reset, now)
	}
	return schedule.DueAt(ts, t.reset, now)
}

func sortTargets(targets []target) {
	for i := 1; i < len(targets); i++ {
		for j := i; j > 0 && targets[j].group.Label < targets[j-1].group.Label; j-- {
			targets[j], targets[j-1] = targets[j-1], targets[j]
		}
	}
}

func (e *Engine) nextDue(cfg config.Config) time.Time {
	if e.state == nil {
		return time.Time{}
	}
	schedule := e.schedule(cfg)
	now := e.now()
	var next time.Time
	for _, t := range e.collectTargets(cfg) {
		if e.credentialBlocked(t.cred.AuthIndex) || t.held != "" {
			continue
		}
		due := t.dueAt(schedule, e.state.Target(t.group.Key), now)
		if w, blocked := exhaustedWindow(t.group, now); blocked {
			// Wake at the reset; the next poll shows whether the quota is back.
			if w.Reset.IsZero() {
				continue
			}
			due = w.Reset
		}
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return next
}

// refreshTargets rebuilds the ignition status shown on the page.
func (e *Engine) refreshTargets(cfg config.Config) {
	if e.state == nil {
		return
	}
	schedule := e.schedule(cfg)
	now := e.now()
	targets := e.collectTargets(cfg)
	views := make([]TargetView, 0, len(targets))
	for _, t := range targets {
		ts := e.state.Target(t.group.Key)
		view := TargetView{
			Key:                 t.group.Key,
			Label:               t.group.Label,
			Provider:            t.group.Provider,
			AuthIndex:           t.group.AuthIndex,
			Reset:               t.reset,
			Rolling:             ts.RollingReset,
			LastSuccess:         epochTime(ts.LastSuccessEpoch),
			LastAttempt:         epochTime(ts.LastAttemptEpoch),
			LastModel:           ts.LastModel,
			LastError:           ts.LastError,
			ConsecutiveFailures: ts.ConsecutiveFailures,
			CircuitReason:       ts.CircuitReason,
			UsageWithheld:       t.group.withheld,
			FromLastSuccess:     t.fromLastSuccess,
			Held:                t.held,
			Unread:              t.unread,
			UnreadReason:        t.unreadReason,
		}
		if view.UsageWithheld || view.FromLastSuccess {
			// No reading tells the window's reset.
			view.Reset, view.Rolling = time.Time{}, false
		}
		if t.group.asked {
			// A placeholder of a window that has not started shows as
			// Codex's rolling placeholder does: without its reset.
			view.Rolling = t.placeholder
		}
		if until := epochTime(ts.CircuitOpenUntilEpoch); until.After(now) {
			view.CircuitUntil = until
		}
		if w, blocked := exhaustedWindow(t.group, now); blocked {
			view.BlockedWindow = quota.ShortLabel(w.Label)
			view.BlockedUntil = w.Reset
		} else if cfg.Ignition.Enabled && !e.credentialBlocked(t.cred.AuthIndex) && t.held == "" {
			view.NextDue = t.dueAt(schedule, ts, now)
		}
		views = append(views, view)
	}
	e.mu.Lock()
	e.targets = views
	e.mu.Unlock()
}

func epochTime(epoch float64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(epoch*1e9)).UTC()
}

// performDue ignites every target whose due time has come.
func (e *Engine) performDue(ctx context.Context, cfg config.Config) bool {
	schedule := e.schedule(cfg)
	attempted := false
	for _, t := range e.collectTargets(cfg) {
		if ctx.Err() != nil {
			break
		}
		now := e.now()
		// A used-up window, such as the 7-day quota, rejects every request
		// until it resets; scheduled ignition skips the target until then.
		if _, blocked := exhaustedWindow(t.group, now); blocked {
			continue
		}
		// A rejected credential or a disabled account waits for a new
		// credential; see credentialBlocked.
		if e.credentialBlocked(t.cred.AuthIndex) {
			continue
		}
		due := t.dueAt(schedule, e.state.Target(t.group.Key), now)
		if due.After(now.Add(250 * time.Millisecond)) {
			continue
		}
		if !e.mayIgnite(t) {
			continue
		}
		e.igniteTarget(ctx, cfg, t, false)
		attempted = true
	}
	return attempted
}

// errIgnitionWithdrawn ends an automatic ignition whose target stopped
// qualifying before its next request; see mayIgnite.
var errIgnitionWithdrawn = errors.New("点火条件已不满足，未发送的请求已放弃")

// errSlotClosed ends an automatic ignition whose next request would go out
// outside the tolerance of a slot (ignite.Schedule.InSlot), as after a
// slow model list or a refused candidate: the target waits for the next
// slot. It is errIgnitionWithdrawn, no failure.
var errSlotClosed = fmt.Errorf("%w：已过这个点火时刻的 10 分钟容差，等下一个点火时刻", errIgnitionWithdrawn)

// mayIgnite reports whether an automatic ignition of t may start. See
// mayIgniteLocked.
func (e *Engine) mayIgnite(t target) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.mayIgniteLocked(t)
}

// mayIgniteLocked reports whether an automatic ignition of t may send its
// next request under the current settings. The caller holds mu. The
// settings are read again for every request: a round runs for minutes with
// candidate models and confirmations, and the user can turn ignition off
// meanwhile. The target must still qualify: ignition.enabled, the
// tolerance of a slot (ignite.Schedule.InSlot: a request goes out from a
// slot to 10 minutes after it, not before the slot nor after the
// tolerance, however long the model list or a refused candidate took), a
// loaded account, ignitionTarget, which includes
// monitoring and ignition of its provider and the quota group, and no
// reason to wait for Magpie (keptHeldLocked).
func (e *Engine) mayIgniteLocked(t target) bool {
	cfg := e.cfg
	if !cfg.Ignition.Enabled || !e.schedule(cfg).InSlot(e.now()) {
		return false
	}
	group := e.groups[t.group.Key]
	return e.creds[t.cred.AuthIndex] != nil && group != nil && ignitionTarget(cfg, group) && e.keptHeldLocked(group) == ""
}

// admission is the automatic ignition request being opened. Configure
// withdraws it when the new settings no longer let its target ignite, and
// cancel stops a request that is about to be sent or waits for its
// response headers. Once the headers arrive the request has reached the
// provider and is no longer withdrawn.
type admission struct {
	target    target
	cancel    context.CancelCauseFunc
	withdrawn bool
}

// admit checks under mu that the automatic ignition of t may send its next
// request, and registers it as e.admission, so that a configuration
// applied by Configure after the check withdraws it. The returned context
// carries the request; opened ends the admission once OpenModelStream has
// returned and reports false when the request was withdrawn meanwhile.
// A stopped engine admits nothing, and Cancel cancels the admitted request.
func (e *Engine) admit(ctx context.Context, t target) (context.Context, func() bool, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || !e.mayIgniteLocked(t) {
		return ctx, nil, false
	}
	reqCtx, cancel := context.WithCancelCause(ctx)
	a := &admission{target: t, cancel: cancel}
	e.admission = a
	opened := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.admission == a {
			e.admission = nil
		}
		return !a.withdrawn
	}
	return reqCtx, opened, true
}

// withdrawLocked withdraws the admitted request when the settings just
// applied no longer let its target ignite. The caller holds mu.
func (e *Engine) withdrawLocked() {
	a := e.admission
	if a == nil || a.withdrawn || e.mayIgniteLocked(a.target) {
		return
	}
	a.withdrawn = true
	a.cancel(errIgnitionWithdrawn)
}

// configuredModel returns the model override for the target, if any.
func configuredModel(cfg config.Config, provider, groupLabel string) string {
	p := cfg.Provider(provider)
	for key, value := range p.Models {
		if strings.EqualFold(strings.TrimSpace(key), strings.TrimSpace(groupLabel)) && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return p.Model
}

// gatewayModels holds the models of one Magpie provider from the gateway's
// list. Magpie names a model "<provider>/<model>", such as
// "claude/claude-haiku-4-5" or "agy-cli/gemini-3-flash"; the candidate rules
// of internal/providers read the model name alone. bare lists the names, and
// ids maps each back to the id the request names. An id without a
// provider is kept as it is.
type gatewayModels struct {
	bare []string
	ids  map[string]string
}

// modelsFor returns the models in available whose provider part is accepted
// by owns.
func modelsFor(available []string, owns func(provider string) bool) gatewayModels {
	m := gatewayModels{ids: map[string]string{}}
	for _, id := range available {
		name := id
		if provider, rest, ok := strings.Cut(id, "/"); ok {
			if !owns(provider) {
				continue
			}
			name = rest
		}
		if _, seen := m.ids[name]; !seen && name != "" {
			m.ids[name] = id
			m.bare = append(m.bare, name)
		}
	}
	return m
}

// credModels returns the models of the Magpie provider of cred. A request
// pinned to an account can only use its own provider's models.
func credModels(available []string, cred *Cred) gatewayModels {
	return modelsFor(available, func(provider string) bool {
		if cred.HostProvider != "" {
			return strings.EqualFold(provider, cred.HostProvider)
		}
		p := providers.Lookup(provider)
		return p != nil && p.ID == cred.Provider
	})
}

// id returns the gateway id of a model name.
func (m gatewayModels) id(name string) string {
	if id, ok := m.ids[name]; ok {
		return id
	}
	return name
}

// overrideName returns a configured model as a name of cred's provider: a
// value written as "<provider>/<model>" loses its provider part when it is
// cred's provider.
func overrideName(override string, cred *Cred) string {
	if provider, rest, ok := strings.Cut(override, "/"); ok && cred.HostProvider != "" && strings.EqualFold(provider, cred.HostProvider) {
		return rest
	}
	return override
}

// overrideID returns the id a configured model is sent as when the model
// list cannot be read.
func overrideID(override string, cred *Cred) string {
	if strings.Contains(override, "/") || cred.HostProvider == "" {
		return override
	}
	return cred.HostProvider + "/" + override
}

// igniteTarget sends the ignition request, confirms it and records the
// outcome. It returns the error shown for a manual ignition.
//
// The ignition of an account whose usage Magpie withholds has no reading
// to confirm it, nor has that of an account Magpie reads only when asked,
// which Magpie does not read again for it: a request the gateway answered
// and that ended normally, or that the output window cut short
// (executeStream), is a success.
func (e *Engine) igniteTarget(ctx context.Context, cfg config.Config, t target, manual bool) error {
	ts := e.state.Target(t.group.Key)
	start := e.now()
	ts.LastAttemptEpoch = float64(start.UnixNano()) / 1e9
	e.dirty = true
	// The fingerprint of the credential the request goes out with; a
	// rejection waits for another one. When it cannot be read, a rejection
	// keeps it unknown: the file read after the request may already hold a
	// new login the request did not use. See noteFingerprint. For an
	// agy-cli account it is the sign-in confirmed before the last request
	// that went out (sentResponse.fingerprint).
	//
	// The gateway sends an agy-cli account's request with whichever Google
	// account its agy is signed in to. The account is confirmed before
	// every ignition, manual ones too, and again before each request
	// (execute); an account that cannot be confirmed gets no request. See
	// identityChecked.
	fingerprint := ""
	var err error
	if !manual || identityChecked(t.cred) {
		fingerprint, err = e.ignitionCredential(ctx, t.cred)
	}
	base := e.ignitionBase(t.group.Key, start)

	var model string
	var resp sentResponse
	if err == nil {
		model, resp, err = e.execute(ctx, cfg, t, manual)
	}
	if resp.confirmed {
		// The sign-in confirmed right before the last request that went
		// out, which agy may have changed since the first confirmation.
		fingerprint = resp.fingerprint
	}
	if err == nil {
		// Confirmation needs a reading taken after the request that
		// worked was sent; the model list and refused candidates before it
		// can take a while.
		if resp.sentAt.After(base.start) {
			base.start = resp.sentAt
		}
		if !t.group.withheld && !t.group.asked {
			err = e.confirm(ctx, cfg, t, base, resp.ModelResponse, manual)
		}
	}
	if errors.Is(err, host.ErrIdentity) {
		// An unconfirmed sign-in has no fingerprint to wait on; the first
		// confirmed sign-in counts as changed (noteFingerprint).
		fingerprint = ""
	}
	return e.finishIgnition(ctx, cfg, t, manual, model, fingerprint, err)
}

// finishIgnition records the outcome of the ignition of t: err is the
// error of its request or confirmation, nil for a confirmed window, or for
// an account whose usage Magpie withholds or that Magpie reads only when
// asked a request that worked. It
// returns the error shown for a manual ignition.
func (e *Engine) finishIgnition(ctx context.Context, cfg config.Config, t target, manual bool, model, fingerprint string, err error) error {
	ts := e.state.Target(t.group.Key)
	schedule := e.schedule(cfg)
	now := e.now()
	if errors.Is(err, errIgnitionWithdrawn) {
		// Not a failure: the target no longer qualifies for automatic
		// ignition, and the next round reads the settings again.
		e.logf("info", "%s：%v", t.group.Label, err)
		return err
	}
	if (e.stopping() || ctx.Err() != nil) && errors.Is(err, context.Canceled) {
		// The process exits: the model list, the request, its stream or
		// its confirmation was cut short by the stop and says nothing about
		// the account. An error the provider had already answered is not
		// context.Canceled and is handled below.
		e.logf("info", "%s：退出时取消点火，不计为失败", t.group.Label)
		return err
	}
	if err != nil {
		d := failure.Diagnose(err)
		if errors.Is(err, host.ErrIdentity) {
			// A credential problem: retrying cannot help until the account
			// can be confirmed, and no provider limited anything.
			d.Reason = failure.ReasonAuth
		}
		if manual {
			// Keep the automatic retry, circuit and credential state
			// unchanged. manual=1 without retry_seconds tells the page that
			// no retry follows.
			e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
				err.Error(), fmt.Sprintf("%s 手动点火失败：%v", t.group.Label, err),
				map[string]string{"manual": "1", "error": err.Error(), "summary": d.Summary})
			return err
		}
		if d.Reason == failure.ReasonAuth || d.Reason == failure.ReasonSuspended {
			// Retrying cannot help: ignition waits for a new credential or a
			// successful manual ignition.
			ignite.RecordCredentialFailure(ts, now, err, d.Summary)
			e.dirty = true
			wait := map[string]string{failure.ReasonAuth: "等待更新凭证", failure.ReasonSuspended: "账号已停用"}[d.Reason]
			e.addEventDetail("error", "ignite_paused", t.group.Key, t.group.Label,
				fmt.Sprintf("暂停，%s：%s", wait, d.Summary),
				fmt.Sprintf("%s 点火失败，暂停，%s：%v", t.group.Label, wait, err),
				map[string]string{"error": err.Error(), "summary": d.Summary, "reason": d.Reason})
			e.noteCredentialProblem(ctx, t.cred, t.group.Key, d, sourceIgnite, fingerprint)
			return err
		}
		outcome := schedule.RecordFailure(ts, now, err)
		e.dirty = true
		if outcome.CircuitOpened {
			until := outcome.Until.In(cfg.Location()).Format("01/02 15:04")
			params := map[string]string{"until": eventTime(outcome.Until), "error": err.Error(), "summary": d.Summary}
			if d.Reason != "" {
				params["reason"] = d.Reason
			}
			e.addEventDetail("error", "ignite_paused", t.group.Key, t.group.Label,
				fmt.Sprintf("暂停到 %s：%s", until, d.Summary),
				fmt.Sprintf("%s 点火失败，暂停到 %s：%v", t.group.Label, until, err), params)
			if d.Reason == failure.ReasonRateLimited && outcome.NotifyCircuit {
				e.credentialEvent(t.cred, t.group.Key, d, sourceIgnite, outcome.Until)
			}
			if outcome.NotifyCircuit && e.alerts != nil && e.alerts.Sender != nil {
				msg := notify.CircuitMessage(e.language(), t.group.Label, outcome.Until, d.Summary, cfg.Location())
				if d.Reason == failure.ReasonRateLimited {
					msg = rateLimitedNotice(e.language(), t.group.Label, d, outcome.Until, cfg.Location())
				}
				switch sendErr := e.alerts.Sender.Send(ctx, msg); {
				case errors.Is(sendErr, notify.ErrNotConfigured):
					// Notifications are off.
				case sendErr != nil:
					e.notifyFailed(t.group.Key, msg, sendErr)
				default:
					e.notified(t.group.Key, msg)
				}
			}
		} else {
			retry := retryText(outcome.RetryIn) + "后重试"
			if outcome.Cooldown {
				retry = "Magpie 账号休息结束，" + retry
			}
			params := map[string]string{"retry_seconds": strconv.Itoa(int(outcome.RetryIn.Round(time.Second).Seconds())), "error": err.Error(), "summary": d.Summary}
			if outcome.Cooldown {
				params["cooldown"] = "1"
			}
			// A retry runs within the tolerance of a slot like any automatic
			// ignition: one that would come after it waits for the next
			// slot, which the event names instead (retry_at).
			if next := t.dueAt(schedule, ts, now); next.After(now.Add(outcome.RetryIn + time.Second)) {
				retry = "下一个点火时刻 " + next.In(cfg.Location()).Format("01/02 15:04") + " 重试"
				params["retry_at"] = eventTime(next)
			}
			e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
				fmt.Sprintf("%s：%v", retry, err),
				fmt.Sprintf("%s 点火失败，%s：%v", t.group.Label, retry, err), params)
		}
		return err
	}
	ignite.RecordSuccess(ts, model, now)
	e.dirty = true
	e.noteCredentialOK(ctx, t.cred, sourceIgnite)
	kind := "ignite"
	if manual {
		kind = "ignite_manual"
	}
	params := map[string]string{"model": model}
	if t.group.withheld || t.group.asked {
		// No reading tells the reset of the window it started.
		e.addEventDetail("info", kind, t.group.Key, t.group.Label, model,
			fmt.Sprintf("%s 点火成功（%s）", t.group.Label, model), params)
		return nil
	}
	resetText := "未知"
	if group, ok := e.group(t.group.Key); ok {
		if w, ok := group.fiveHour(); ok && !w.Reset.IsZero() {
			resetText = w.Reset.In(cfg.Location()).Format("01/02 15:04:05")
			params["reset"] = eventTime(w.Reset)
		}
	}
	e.addEventDetail("info", kind, t.group.Key, t.group.Label,
		fmt.Sprintf("%s · 下次重置 %s", model, resetText),
		fmt.Sprintf("%s 点火成功（%s），下次重置 %s", t.group.Label, model, resetText), params)
	return nil
}

func (e *Engine) group(key string) (GroupView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	group, ok := e.groups[key]
	if !ok {
		return GroupView{}, false
	}
	snapshot := *group
	snapshot.Windows = append([]WindowView(nil), group.Windows...)
	return snapshot, true
}

// execute sends the ignition request with the newest candidate model. It
// tries the next candidate when Magpie refuses a model for the pinned
// account, and once per ignition when the provider refuses a model. The
// response carries when the returned candidate was sent, and for an
// agy-cli account the sign-in confirmed before the last request that went
// out, also with an error.
//
// Each request of an automatic ignition passes admit, which checks that
// the target still qualifies; otherwise the requests not sent yet are
// dropped with errIgnitionWithdrawn. Each request of an agy-cli account
// confirms the account right before it is sent (confirmIdentity): agy can
// sign in to another account while the model list is read or a candidate
// is refused. An account not confirmed before a later candidate returns
// an error that names that candidate, as the ones before it went out.
//
// A model list that fails because the engine stops or ctx ends returns
// context.Canceled.
func (e *Engine) execute(ctx context.Context, cfg config.Config, t target, manual bool) (string, sentResponse, error) {
	var empty sentResponse
	t.automatic = !manual
	spec := providers.Lookup(t.group.Provider)
	override := configuredModel(cfg, t.group.Provider, t.group.SourceLabel)
	ts := e.state.Target(t.group.Key)

	available, err := e.lister.List(ctx, e.host.Models)
	if err != nil && (ctx.Err() != nil || e.stopping()) {
		// The host's error need not tell that the stop cut it short.
		return "", empty, context.Canceled
	}
	e.noteModels(available, err)
	var candidates []string
	switch {
	case err != nil && override != "":
		candidates = []string{overrideID(override, t.cred)}
	case err != nil && ts.LastModel != "":
		// Keep igniting with the last working model while the list is unavailable.
		candidates = []string{ts.LastModel}
	case err != nil:
		return "", empty, err
	default:
		// Candidates are picked by model name and sent by gateway id.
		own := credModels(available, t.cred)
		names, err := providers.Candidates(spec, t.group.SourceLabel, overrideName(override, t.cred), own.bare)
		if err != nil {
			return "", empty, fmt.Errorf("%w: %v", ignite.ErrNoModel, err)
		}
		for _, name := range names {
			candidates = append(candidates, own.id(name))
		}
	}
	if override == "" {
		candidates = e.skipRefused(t.group.Key, candidates)
	}
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}

	var lastErr, refusedErr error
	refused := ""
	// sent is the sign-in of the last request that went out, for the
	// returns after the loop.
	var sent sentResponse
	for i, model := range candidates {
		if ctx.Err() != nil || e.stopping() {
			return model, empty, context.Canceled
		}
		protocol, body, err := providers.Request(spec, model)
		if err != nil {
			return "", empty, err
		}
		fingerprint := ""
		if identityChecked(t.cred) {
			if fingerprint, err = e.confirmIdentity(ctx, t.cred, i+1); err != nil {
				return model, empty, err
			}
		}
		resp, err := e.executeStream(ctx, t, host.ModelRequest{
			Account:  t.cred.AuthIndex,
			Protocol: protocol,
			Model:    model,
			Body:     body,
		}, ignitionOutputWindow)
		resp.confirmed, resp.fingerprint = identityChecked(t.cred), fingerprint
		sent = sentResponse{confirmed: resp.confirmed, fingerprint: fingerprint}
		if err == nil {
			if refused != "" {
				e.noteRefused(t, refused, model)
			}
			return model, resp, nil
		}
		if errors.Is(err, errIgnitionWithdrawn) {
			return model, resp, err
		}
		if ignite.Classify(err) == ignite.Unsupported {
			lastErr = err
			continue
		}
		// Magpie lists a new model for every account of the provider, and one
		// account may not be able to use it yet. A second refusal points at
		// the request or the account, so it ends the ignition.
		if refused == "" && i < len(candidates)-1 && ignite.ModelRejected(err) {
			refused, refusedErr = model, err
			continue
		}
		if refused != "" {
			// Only the status of the refusal is added: its text could carry
			// markers that change how the final error is classified.
			status := ""
			if code := host.StatusOf(refusedErr); code != 0 {
				status = fmt.Sprintf("（状态码 %d）", code)
			}
			err = fmt.Errorf("%w；此前 %s 被上游拒绝%s", err, refused, status)
		}
		return model, resp, err
	}
	if refused != "" {
		return "", sent, fmt.Errorf("%w（%s 被上游拒绝：%v；最后一次：%v）", ignite.ErrNoModel, refused, refusedErr, lastErr)
	}
	return "", sent, fmt.Errorf("%w（最后一次：%v）", ignite.ErrNoModel, lastErr)
}

// refusedFor is how long a model the provider refused for a quota group is
// skipped. A new model can reach accounts in stages, so it is tried again
// after a day instead of being dropped; a day keeps requests for a model the
// account cannot use rare.
const refusedFor = 24 * time.Hour

// noteRefused remembers that the provider refused model for the target while
// fallback worked, which shows the refusal concerns the model.
func (e *Engine) noteRefused(t target, model, fallback string) {
	if e.refused == nil {
		e.refused = map[string]time.Time{}
	}
	e.refused[t.group.Key+"\x00"+model] = e.now()
	hours := strconv.Itoa(int(refusedFor / time.Hour))
	e.addEventDetail("warn", "model_refused", t.group.Key, t.group.Label,
		fmt.Sprintf("%s 被上游拒绝，改用 %s，%s 小时内不再尝试", model, fallback, hours),
		fmt.Sprintf("%s 点火模型 %s 被上游拒绝，改用 %s，%s 小时内不再尝试", t.group.Label, model, fallback, hours),
		map[string]string{"model": model, "fallback": fallback, "hours": hours})
}

// skipRefused drops the candidates refused for the target within refusedFor,
// unless that leaves none, and forgets expired refusals.
func (e *Engine) skipRefused(key string, candidates []string) []string {
	now := e.now()
	for k, at := range e.refused {
		if now.Sub(at) >= refusedFor {
			delete(e.refused, k)
		}
	}
	var out []string
	for _, model := range candidates {
		if _, ok := e.refused[key+"\x00"+model]; !ok {
			out = append(out, model)
		}
	}
	if len(out) == 0 {
		return candidates
	}
	return out
}

// maybeReadModels reads the model list after a start, so that the settings
// show the next automatic model without waiting for an ignition. Otherwise
// the list is only read for an ignition. A failed read is retried with the
// next poll.
func (e *Engine) maybeReadModels(ctx context.Context, pollDue bool) {
	if e.modelsOK || (e.modelsTried && !pollDue) {
		return
	}
	e.modelsTried = true
	available, err := e.lister.List(ctx, e.host.Models)
	e.noteModels(available, err)
	e.modelsOK = err == nil
}

// noteModels records the result of reading the model list and the first
// automatic candidate of each provider. A failed read keeps the last known
// models.
func (e *Engine) noteModels(available []string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.modelsErr = err.Error()
		return
	}
	e.modelsErr = ""
	next := map[string]string{}
	for _, p := range providers.All() {
		if p.Ignition == nil {
			continue
		}
		own := modelsFor(available, func(provider string) bool { return providers.Lookup(provider) == p })
		if candidates, err := providers.Candidates(p, p.Ignition.HintGroup, "", own.bare); err == nil {
			next[p.ID] = own.id(candidates[0])
		}
	}
	e.nextModels = next
}

func truncateText(text string, n int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n])
}

// ignitionBase is what confirmation compares with: when the request that
// worked was sent, and the reset of the 5-hour window it is meant to
// replace.
type ignitionBase struct {
	// start is the start of the ignition until execute returns, then when
	// the request that worked entered OpenModelStream.
	start time.Time
	// oldReset is the reset of a window that had ended or not started at
	// start (a past reset or a rolling placeholder), zero otherwise. A
	// reading with this reset still describes that window.
	oldReset time.Time
}

// ignitionBase records the 5-hour window of key before an ignition at
// start.
func (e *Engine) ignitionBase(key string, start time.Time) ignitionBase {
	base := ignitionBase{start: start}
	group, ok := e.group(key)
	if !ok {
		return base
	}
	if w, ok := group.fiveHour(); ok && (e.state.Target(key).RollingReset || !w.Reset.After(start)) {
		base.oldReset = w.Reset
	}
	return base
}

// confirmed reports whether the target's 5-hour window has a fixed future
// reset read after the ignition request was sent (base.start), other than
// base.oldReset. The time of the reading counts, not when it was applied:
// Magpie's kept quota can hold a reading taken before the request and
// handed over after it. Nothing confirms a target of an account whose
// quota comes only from Magpie while it has a keptTrouble, as when
// Magpie's card says that its last attempt to read the account failed.
func (e *Engine) confirmed(key string, base ignitionBase, now time.Time) bool {
	group, ok := e.group(key)
	if !ok {
		return false
	}
	e.mu.Lock()
	cred := e.creds[group.AuthIndex]
	trouble := e.keptTrouble[group.AuthIndex]
	e.mu.Unlock()
	if cred != nil && cred.keptOnly() && trouble != "" {
		return false
	}
	w, ok := group.fiveHour()
	if !ok || w.ReadAt.Before(base.start) || w.Reset.IsZero() || !w.Reset.After(now) {
		return false
	}
	if !base.oldReset.IsZero() && w.Reset.Equal(base.oldReset) {
		return false
	}
	return !e.state.Target(key).RollingReset
}

// confirm checks that the ignition started a window. The response headers
// are read only for a provider with Headers, Codex, whose x-codex-*
// headers the gateway does not pass on. Claude has none: the rate-limit
// headers Magpie's gateway writes on a Claude response come from the
// limits it keeps for the account, possibly those of a window another
// request started, so a Claude ignition is confirmed only from Magpie's
// kept quota. When the headers carry no new window, the account is queried
// again with each delay (queryCred): a Codex credential asks the vendor,
// and a Claude account reads Magpie's kept quota (queryKept), which Magpie
// updates with the new reset Claude Code reports as it answers, so it is
// read once right away too; Magpie is never asked to refresh for it. An
// account whose usage Magpie withholds, or that Magpie reads only when
// asked, is not confirmed (igniteTarget). The queries of a manual ignition leave the credential
// state alone, like its failure. A stop or an ended
// ctx before the window is confirmed returns context.Canceled, also when
// it cuts a query short.
func (e *Engine) confirm(ctx context.Context, cfg config.Config, t target, base ignitionBase, resp host.ModelResponse, manual bool) error {
	start := base.start
	var groups []quota.RawGroup
	if spec := providers.Lookup(t.group.Provider); spec != nil && spec.Headers != nil {
		groups = spec.Headers(resp.Header, e.now())
	}
	if len(groups) > 0 {
		now := e.now()
		e.passiveAt[t.cred.AuthIndex] = now
		e.applyGroups(ctx, cfg, t.cred, groups, quota.SourcePassive, now, start, true)
	}
	if e.confirmed(t.group.Key, base, e.now()) {
		return nil
	}
	delays := confirmDelays
	if t.cred.keptOnly() {
		// Magpie notes the limits Claude Code reports as it answers, and
		// the answer has ended by now: the kept quota is read once at
		// once.
		delays = append([]time.Duration{0}, confirmDelays...)
	}
	for _, delay := range delays {
		if !e.waitWithUsage(ctx, delay) {
			return context.Canceled
		}
		if e.confirmed(t.group.Key, base, e.now()) {
			return nil
		}
		err := e.queryCred(ctx, cfg, t.cred, !manual)
		if e.confirmed(t.group.Key, base, e.now()) {
			return nil
		}
		if ctx.Err() != nil || e.stopping() {
			// The stop cut the query short, or came before the next one:
			// the window is neither confirmed nor refuted.
			return context.Canceled
		}
		if err != nil {
			e.logf("warn", "点火确认时读取额度失败：%s：%v", t.group.Label, err)
		}
	}
	return ignite.ErrNotConfirmed
}

// retryText formats a retry delay in seconds below one minute, in minutes
// otherwise.
func retryText(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Round(time.Second).Seconds()))
	}
	return fmt.Sprintf("%d 分钟", int(d.Round(time.Minute).Minutes()))
}
