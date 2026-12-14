// Package ignite decides when to start the next 5-hour quota window and keeps
// the failure protection state.
//
// A 5-hour window starts with the first request after a reset. Lamplighter
// sends a minimal request at fixed slots of the day, every 5 hours from
// start_hour, to every target whose window is not running then, so that
// the windows of all accounts start at the same times of day.
package ignite

import (
	"errors"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// Some providers report an unstarted 5-hour window as a rolling placeholder:
// the reset time stays about 5 hours ahead and moves forward with every
// observation. A started window has a fixed reset time. Two observations tell
// them apart.
const (
	rollingWindow            = 5 * time.Hour
	rollingOffsetTolerance   = 120 * time.Second
	rollingMinObservation    = 2 * time.Second
	rollingDriftTolerance    = 3 * time.Second
	rollingMaxDriftTolerance = 10 * time.Second
)

// Schedule computes due times from the ignition settings.
type Schedule struct {
	Cfg config.Ignition
	Loc *time.Location
}

// The ignition slots of a day are SlotInterval apart from start_hour, the
// last one not after end_hour. A target is ignited within SlotTolerance of
// a slot or waits for the next one: the tolerance covers a reset that
// falls a little after the slot, such as the grace seconds an earlier
// ignition added, and a reset Magpie reports a few minutes late.
const (
	SlotInterval  = 5 * time.Hour
	SlotTolerance = 10 * time.Minute
)

// endHour is end_hour counted from the start of the day of start_hour:
// end_hour, or end_hour plus 24 when it is not after start_hour, so that
// the hours run on into the next day. The hours, not the times they fall
// at, decide: on a day when a daylight saving change skips end_hour, the
// hours still end on that day.
func (s Schedule) endHour() int {
	if s.Cfg.EndHour <= s.Cfg.StartHour {
		return s.Cfg.EndHour + 24
	}
	return s.Cfg.EndHour
}

// window returns the ignition window that starts on the local date of day,
// from start_hour to end_hour (endHour). An hour a daylight saving change
// skips falls at the time time.Date gives it, the hour after.
func (s Schedule) window(day time.Time) (start, end time.Time) {
	start = time.Date(day.Year(), day.Month(), day.Day(), s.Cfg.StartHour, 0, 0, 0, s.Loc)
	end = time.Date(day.Year(), day.Month(), day.Day(), s.endHour(), 0, 0, 0, s.Loc)
	return start, end
}

// bounds returns the daily ignition hours that cover now: from start_hour
// to end_hour plus SlotTolerance, so that a slot at end_hour keeps its
// tolerance. The hours that started yesterday cover now while they still
// run, otherwise today's do.
func (s Schedule) bounds(now time.Time) (localNow, start, end time.Time) {
	localNow = now.In(s.Loc)
	start, end = s.window(localNow)
	if localNow.Before(start) {
		yesterday := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-1, 12, 0, 0, 0, s.Loc)
		if prevStart, prevEnd := s.window(yesterday); !localNow.After(prevEnd.Add(SlotTolerance)) {
			start, end = prevStart, prevEnd
		}
	}
	return localNow, start, end.Add(SlotTolerance)
}

// slot is one ignition slot: at is its time and close the end of its
// tolerance.
type slot struct {
	at, close time.Time
}

// SlotHours returns the hours of the slots of a day, counted from the
// start of the day of start_hour: start_hour and every SlotInterval after
// it, not after end_hour (endHour, plus 24 when the hours run into the
// next day) and before the next day's start_hour, which starts the next
// day's slots. An hour of 24 or more is on the next day. The settings
// page lists the same hours (ignitionSlots in internal/web/page.js).
func (s Schedule) SlotHours() []int {
	var out []int
	step := int(SlotInterval / time.Hour)
	for hour := s.Cfg.StartHour; hour <= s.endHour() && hour < s.Cfg.StartHour+24; hour += step {
		out = append(out, hour)
	}
	return out
}

// daySlots returns the slots of the ignition window that starts on the
// local date of day, in order: the local wall-clock hours of SlotHours, so
// a daylight saving change keeps the slots at the same local times. An
// hour the change skips on that date has no slot; an hour it repeats has
// one, at the time time.Date gives it.
func (s Schedule) daySlots(day time.Time) []slot {
	var out []slot
	for _, hour := range s.SlotHours() {
		at := time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, s.Loc)
		if at.Hour() != hour%24 {
			continue
		}
		if len(out) > 0 && !at.After(out[len(out)-1].at) {
			continue
		}
		out = append(out, slot{at: at, close: at.Add(SlotTolerance)})
	}
	return out
}

// Slots returns the ignition slots of the window that starts on the local
// date of day, in UTC.
func (s Schedule) Slots(day time.Time) []time.Time {
	var out []time.Time
	for _, sl := range s.daySlots(day.In(s.Loc)) {
		out = append(out, sl.at.UTC())
	}
	return out
}

// slotDue returns the time of the first slot whose tolerance has not ended
// at now and in which the target can be ignited: max(slot, notBefore),
// not after the end of the slot's tolerance, and not before now. notBefore
// is reset plus grace_seconds and the end of a hold, zero when neither
// holds the target back. A slot that passed without an ignition, as while
// Lamplighter was stopped or Magpie could not read the account, is not
// made up for.
func (s Schedule) slotDue(notBefore, now time.Time) time.Time {
	from := now
	if early := notBefore.Add(-SlotTolerance); early.After(from) {
		from = early
	}
	localFrom := from.In(s.Loc)
	var last time.Time
	// The window of the previous day can still run at from; three later
	// days always hold a slot that fits, as every day has one at
	// start_hour.
	for offset := -1; offset <= 3; offset++ {
		day := time.Date(localFrom.Year(), localFrom.Month(), localFrom.Day()+offset, 12, 0, 0, 0, s.Loc)
		for _, sl := range s.daySlots(day) {
			// A slot at end_hour equal to start_hour ends one window and
			// starts the next.
			if !sl.at.After(last) {
				continue
			}
			last = sl.at
			if sl.close.Before(from) {
				continue
			}
			due := sl.at
			if notBefore.After(due) {
				due = notBefore
			}
			if due.After(sl.close) {
				continue
			}
			if due.Before(now) {
				due = now
			}
			return due.UTC()
		}
	}
	return s.NextDailyStart(from)
}

// NextDailyStart returns the next start_hour after now.
func (s Schedule) NextDailyStart(now time.Time) time.Time {
	localNow := now.In(s.Loc)
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), s.Cfg.StartHour, 0, 0, 0, s.Loc)
	if !localNow.Before(start) {
		start = start.AddDate(0, 0, 1)
	}
	return start.UTC()
}

func epochTime(epoch float64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	sec, frac := math.Modf(epoch)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}

func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// InWindow reports whether now lies within the daily ignition hours, from
// start_hour to end_hour plus SlotTolerance.
func (s Schedule) InWindow(now time.Time) bool {
	localNow, start, end := s.bounds(now)
	return !localNow.Before(start) && !localNow.After(end)
}

// InSlot reports whether now lies within the tolerance of a slot: from the
// slot to SlotTolerance after it, both included. An automatic ignition
// sends a request only then, checked right before each request goes out
// (the engine's admit), after the model list and a refused candidate too.
func (s Schedule) InSlot(now time.Time) bool {
	local := now.In(s.Loc)
	// A slot of the hours that started yesterday can fall today.
	for offset := -1; offset <= 0; offset++ {
		day := time.Date(local.Year(), local.Month(), local.Day()+offset, 12, 0, 0, 0, s.Loc)
		for _, sl := range s.daySlots(day) {
			if !now.Before(sl.at) && !now.After(sl.close) {
				return true
			}
		}
	}
	return false
}

// HeldUntil returns the end of the post-success hold or of the retry delay,
// or the zero time when the target is not held.
func (s Schedule) HeldUntil(ts *store.TargetState, now time.Time) time.Time {
	if ts.LastSuccessEpoch > 0 {
		hold := epochTime(ts.LastSuccessEpoch).Add(time.Duration(s.Cfg.PostSuccessHoldSeconds) * time.Second)
		if now.Before(hold) {
			return hold
		}
	}
	if retry := epochTime(ts.RetryAtEpoch); retry.After(now) {
		return retry
	}
	return time.Time{}
}

// DueAt returns when the target should be ignited next. reset is the current
// 5-hour reset time, or zero when unknown. The target is due at the first
// slot at which its window is not running: max(slot, reset +
// grace_seconds, end of a hold), within SlotTolerance of the slot (see
// slotDue). A rolling placeholder (Observe) is a window that has not
// started, whatever reset it shows.
func (s Schedule) DueAt(ts *store.TargetState, reset, now time.Time) time.Time {
	if ts.RollingReset {
		reset = time.Time{}
	}
	return s.DueAfter(ts, reset, now)
}

// DueAfter returns when a target whose window ends at reset should be
// ignited next, zero reset when unknown or when there is no window. It is
// DueAt without the rolling placeholder, for a target whose window is
// known only from its own ignitions.
func (s Schedule) DueAfter(ts *store.TargetState, reset, now time.Time) time.Time {
	var notBefore time.Time
	if !reset.IsZero() {
		notBefore = reset.Add(time.Duration(s.Cfg.GraceSeconds) * time.Second)
	}
	if hold := s.HeldUntil(ts, now); hold.After(notBefore) {
		notBefore = hold
	}
	return s.slotDue(notBefore, now)
}

// Observe records one 5-hour reset observation and returns whether the
// window is a rolling placeholder. A fixed future reset clears the failure
// state, because it shows that the window is running.
func Observe(ts *store.TargetState, reset, now time.Time, passive bool) bool {
	rolling := false
	var resetEpoch *float64
	if !reset.IsZero() {
		value := epoch(reset)
		resetEpoch = &value
		prev := ts.ResetObservation
		offset := reset.Sub(now)
		// Passive observations come from a real request, which always starts
		// the window, so they are never rolling.
		if !passive && prev != nil && prev.ResetEpoch != nil && absDuration(offset-rollingWindow) <= rollingOffsetTolerance {
			elapsed := time.Duration((epoch(now) - prev.SeenEpoch) * float64(time.Second))
			shift := time.Duration((value - *prev.ResetEpoch) * float64(time.Second))
			if elapsed >= rollingMinObservation {
				tolerance := time.Duration(float64(elapsed) * 0.02)
				if tolerance < rollingDriftTolerance {
					tolerance = rollingDriftTolerance
				}
				if tolerance > rollingMaxDriftTolerance {
					tolerance = rollingMaxDriftTolerance
				}
				rolling = absDuration(shift-elapsed) <= tolerance
			}
		}
	}
	ts.RollingReset = rolling
	if !rolling && !reset.IsZero() && reset.After(now) {
		ClearFailures(ts)
	}
	ts.ResetObservation = &store.Observation{SeenEpoch: epoch(now), ResetEpoch: resetEpoch}
	return rolling
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// ClearFailures resets the failure counter and closes the circuit.
func ClearFailures(ts *store.TargetState) {
	ts.ConsecutiveFailures = 0
	ts.RetryAtEpoch = 0
	ts.CircuitOpenUntilEpoch = 0
	ts.CircuitReason = ""
	ts.CircuitNotifiedUntilEpoch = 0
}

// RecordSuccess stores a confirmed ignition.
func RecordSuccess(ts *store.TargetState, model string, now time.Time) {
	ts.LastSuccessEpoch = epoch(now)
	ts.LastModel = model
	ts.LastError = ""
	ClearFailures(ts)
}

// FailureOutcome describes what RecordFailure decided.
type FailureOutcome struct {
	CircuitOpened bool
	// NotifyCircuit is true the first time the circuit opens for a given
	// pause, so that only one notification is sent.
	NotifyCircuit bool
	Until         time.Time
	RetryIn       time.Duration
	// Cooldown is true when the retry waits for the end of the pinned
	// account's rest in Magpie and the failure was not counted.
	Cooldown bool
}

// maxCooldownWait bounds the rest that defers a retry. A longer rest means
// the quota is still exhausted, which the normal retry and failure
// protection handle.
const maxCooldownWait = 10 * time.Minute

// Magpie answers a request pinned with X-Magpie-Account itself, before
// asking the vendor, when the account cannot take it (internal/gateway
// fallback.go, pinTo). Every such answer starts with the header's name:
//
//   - 429 "X-Magpie-Account: <account> rests until <RFC 3339> (<why>); no
//     other account is tried in its place": Magpie rests an account after
//     a rate limit, a used-up quota or a refusal until the vendor's reset.
//   - 429 "X-Magpie-Account: usage cap reached: ...", "spend cap
//     reached: ..." or "usage limit reached: every account ...": a cap the
//     user set on the account in Magpie, or an account Magpie holds as set
//     not to spend beyond its allowance (cappedError).
//   - 400 "<account>'s plan doesn't list <model>" and 404 "no account
//     <name> serves this model": the account does not serve the model.
const pinMarker = "x-magpie-account:"

var restUntilPattern = regexp.MustCompile(`rests until (\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))`)

// pinHeldPattern matches Magpie's whole fixed wording of a held pinned
// account: the header's name, then either a rest with its RFC 3339 time or
// one of cappedError's openings right after it. A vendor's own "usage limit
// reached", such as Claude Code's "usage limit reached|<unix>", is a real
// limit and does not match.
var pinHeldPattern = regexp.MustCompile(`x-magpie-account: (?:[^\n]*? rests until \d{4}-\d{2}-\d{2}t|usage cap reached: |spend cap reached: |usage limit reached: every account )`)

// PinHeld reports whether err is Magpie holding the pinned account back
// without asking the vendor: a rest or a cap. It is no answer of the
// vendor, so it is no rate limit of the account.
func PinHeld(err error) bool {
	if err == nil {
		return false
	}
	return pinHeldPattern.MatchString(strings.ToLower(err.Error()))
}

// pinUnserved reports whether Magpie refused the model for the pinned
// account without asking the vendor.
func pinUnserved(text string) bool {
	return strings.Contains(text, pinMarker) &&
		(strings.Contains(text, "plan doesn't list") || strings.Contains(text, "serves this model"))
}

// CooldownWait returns how long Magpie still rests the pinned account,
// from the latest "rests until" time of the error, measured from now. An
// account that hit its limit rests until the vendor's reset, so an
// ignition at reset plus grace can arrive a few seconds too early.
func CooldownWait(err error, now time.Time) (time.Duration, bool) {
	if err == nil || !PinHeld(err) {
		return 0, false
	}
	var until time.Time
	for _, match := range restUntilPattern.FindAllStringSubmatch(err.Error(), -1) {
		if t, parseErr := time.Parse(time.RFC3339Nano, match[1]); parseErr == nil && t.After(until) {
			until = t
		}
	}
	wait := until.Sub(now)
	if until.IsZero() || wait <= 0 {
		return 0, false
	}
	return wait, wait <= maxCooldownWait
}

// RecordFailure updates the failure state. Hard errors and the last allowed
// transient error pause the target until the next daily start.
//
// A short rest of the pinned account in Magpie is waited out instead: the
// retry runs when the rest ends plus the grace period, and the failure is
// not counted. Only the first of consecutive rests gets this, so a rest
// that keeps renewing still reaches the failure protection.
func (s Schedule) RecordFailure(ts *store.TargetState, now time.Time, err error) FailureOutcome {
	if wait, ok := CooldownWait(err, now); ok && !s.recentCooldown(ts, now) {
		delay := wait + time.Duration(s.Cfg.GraceSeconds)*time.Second
		ts.LastError = truncate(errorText(err), 500)
		ts.LastFailureEpoch = epoch(now)
		ts.RetryAtEpoch = epoch(now.Add(delay))
		return FailureOutcome{RetryIn: delay, Cooldown: true}
	}
	ts.ConsecutiveFailures++
	ts.LastError = truncate(errorText(err), 500)
	ts.LastFailureEpoch = epoch(now)
	if Classify(err) == Hard || ts.ConsecutiveFailures >= s.Cfg.MaxTransientFailures {
		until := s.NextDailyStart(now)
		untilEpoch := float64(until.Unix())
		ts.CircuitOpenUntilEpoch = untilEpoch
		ts.RetryAtEpoch = untilEpoch
		ts.CircuitReason = truncate(errorText(err), 500)
		notify := ts.CircuitNotifiedUntilEpoch != untilEpoch
		ts.CircuitNotifiedUntilEpoch = untilEpoch
		return FailureOutcome{CircuitOpened: true, NotifyCircuit: notify, Until: until}
	}
	delay := time.Duration(s.Cfg.FailureRetrySeconds) * time.Second
	for i := 1; i < ts.ConsecutiveFailures; i++ {
		delay *= time.Duration(s.Cfg.FailureBackoffMultiplier)
	}
	ts.RetryAtEpoch = epoch(now.Add(delay))
	return FailureOutcome{RetryIn: delay}
}

// RecordCredentialFailure records a failure caused by the credential: the
// provider rejected it or disabled the account. Retrying cannot help, so no
// retry time is set; the engine skips the target until the credential
// changes or a manual ignition succeeds. summary is the error in one
// sentence, shown as the pause reason.
func RecordCredentialFailure(ts *store.TargetState, now time.Time, err error, summary string) {
	ts.ConsecutiveFailures++
	ts.LastError = truncate(errorText(err), 500)
	ts.LastFailureEpoch = epoch(now)
	ts.RetryAtEpoch = 0
	ts.CircuitOpenUntilEpoch = 0
	ts.CircuitReason = truncate(redact.Text(summary), 500)
}

// recentCooldown reports whether the previous failure, shortly before now,
// was already a rest that was waited out.
func (s Schedule) recentCooldown(ts *store.TargetState, now time.Time) bool {
	if ts.LastFailureEpoch == 0 || now.Sub(epochTime(ts.LastFailureEpoch)) > 2*maxCooldownWait {
		return false
	}
	return PinHeld(errors.New(ts.LastError))
}

// errorText is the text of err as state.json keeps it, redacted
// (redact.Text). Magpie's fixed wording of a held account (PinHeld)
// survives redaction.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return redact.Text(err.Error())
}

func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n])
}

// Kind classifies an ignition error.
type Kind int

const (
	// Transient errors are retried with backoff.
	Transient Kind = iota
	// Hard errors pause the target until the next daily start.
	Hard
	// Unsupported means Magpie refused the model for the pinned account
	// before contacting the provider; the caller tries the next model.
	Unsupported
)

// ErrNotConfirmed means the request returned but no fixed 5-hour reset was
// observed afterwards.
var ErrNotConfirmed = errors.New("点火请求已返回，但未确认到新的固定 5h reset")

// ErrNoModel means no candidate model could be used for the account.
var ErrNoModel = errors.New("候选点火模型都不能用于该凭证")

var hardStatuses = map[int]bool{400: true, 401: true, 403: true, 404: true, 409: true, 422: true, 429: true}

// Classify sorts an ignition error into Transient, Hard or Unsupported.
func Classify(err error) Kind {
	if err == nil {
		return Transient
	}
	if errors.Is(err, ErrNotConfirmed) || errors.Is(err, ErrNoModel) {
		return Hard
	}
	text := strings.ToLower(err.Error())
	// Neither of these reached the provider.
	if pinUnserved(text) {
		return Unsupported
	}
	if PinHeld(err) {
		return Transient
	}
	if hardStatuses[host.StatusOf(err)] {
		return Hard
	}
	for _, marker := range []string{
		"http 400", "http 401", "http 403", "http 404", "http 409", "http 422", "http 429",
		"status 400", "status 401", "status 403", "status 404", "status 409", "status 422", "status 429",
		"not_found", "not found", "unsupported", "invalid model",
	} {
		if strings.Contains(text, marker) {
			return Hard
		}
	}
	return Transient
}

// ModelRejected reports whether the provider refused the model itself, with
// HTTP 400 or 404. Magpie lists a model for every account of a provider, so a
// listed model can still be refused by one account. Authentication errors and
// rate limits concern the account and are not model rejections.
func ModelRejected(err error) bool {
	if Classify(err) != Hard || errors.Is(err, ErrNotConfirmed) || errors.Is(err, ErrNoModel) {
		return false
	}
	// A disabled account refuses every model, sometimes with HTTP 400.
	if failure.Diagnose(err).Reason == failure.ReasonSuspended {
		return false
	}
	if status := host.StatusOf(err); status != 0 {
		return status == 400 || status == 404
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"http 400", "http 404", "status 400", "status 404", "not_found", "not found", "invalid model"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
