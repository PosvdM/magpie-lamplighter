package notify

import (
	"context"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// reminderRun processes readings of a 7-day window, each after a restart,
// with one half of the delivery failing.
type reminderRun struct {
	t    *testing.T
	a    *Alerts
	bark *fakeSender
	in   *inbox
	st   *store.State
	// pushFails is the half that fails first.
	pushFails bool
}

func newReminderRun(t *testing.T, pushFails bool, hours ...float64) *reminderRun {
	r := &reminderRun{t: t, bark: &fakeSender{}, in: &inbox{}, st: store.NewState(), pushFails: pushFails}
	r.a = reminderAlerts(hours, nil)
	r.a.Cfg.RecoveryNotify = config.WindowModes{FiveHour: config.RecoveryOff, SevenDay: config.RecoveryOff}
	all := filter("account", "reminder")
	r.a.Sender = &Fanout{Channels: []Channel{{Name: "Bark", Sender: r.bark, Filter: all}}, Inbox: r.in.with(all)}
	r.fail(true)
	return r
}

func (r *reminderRun) fail(on bool) {
	r.bark.fail, r.in.err = on && r.pushFails, nil
	if on && !r.pushFails {
		r.in.err = context.DeadlineExceeded
	}
}

func (r *reminderRun) read(g Group, now time.Time) {
	r.st = reload(r.t, r.st)
	r.a.ProcessGroup(context.Background(), r.st, g, now)
}

func (r *reminderRun) window() *store.WindowState {
	return r.st.Groups["g"].Windows[quota.WindowSevenDay]
}

// want checks how many reminders each half has accepted so far: first is
// the half that failed, second the other one.
func (r *reminderRun) want(step string, failing, working int) {
	r.t.Helper()
	pushed, queued := failing, working
	if !r.pushFails {
		pushed, queued = working, failing
	}
	if len(r.bark.sent) != pushed || len(r.in.items) != queued {
		r.t.Fatalf("%s (push fails: %v): %d pushed, %d queued, want %d and %d", step, r.pushFails, len(r.bark.sent), len(r.in.items), pushed, queued)
	}
}

func eachHalf(t *testing.T, run func(t *testing.T, pushFails bool)) {
	for name, pushFails := range map[string]bool{"push": true, "inbox": false} {
		t.Run(name, func(t *testing.T) { run(t, pushFails) })
	}
}

// A new baseline carries the progress of a reminder on within its cycle, and
// the next cycle is reminded on both halves.
func TestRebaseKeepsReminderProgressForItsCycle(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-20*time.Hour))
		r.want("first try", 0, 1)
		r.window().Rebase = true
		r.read(sevenDayGroup(sevenDayReset.Add(time.Minute)), sevenDayReset.Add(-19*time.Hour))
		r.read(sevenDayGroup(sevenDayReset.Add(time.Minute)), sevenDayReset.Add(-18*time.Hour))
		r.want("same cycle", 0, 1)

		// The window is next seen in the cycle after, past the reset.
		r.window().Rebase = true
		next := sevenDayReset.Add(7 * 24 * time.Hour)
		r.read(sevenDayGroup(next), next.Add(-30*time.Hour))
		r.fail(false)
		r.read(sevenDayGroup(next), next.Add(-20*time.Hour))
		r.want("next cycle", 1, 2)
		if got := r.window(); len(got.UndeliveredReminders) != 0 {
			t.Fatalf("progress left: %+v", got.UndeliveredReminders)
		}
	})
}

// A new baseline before the old reset has passed: the old progress is still
// there, but does not count for the other reset.
func TestRebaseToAnEarlierCycleEndRemindsBoth(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-23*time.Hour))
		r.want("first try", 0, 1)
		r.window().Rebase = true
		moved := sevenDayReset.Add(20 * time.Hour)
		r.read(sevenDayGroup(moved), sevenDayReset.Add(-22*time.Hour))
		r.fail(false)
		r.read(sevenDayGroup(moved), sevenDayReset.Add(-3*time.Hour))
		r.want("other reset", 1, 2)
	})
}

// The reset moves without an end of the cycle: the old one has not passed
// and the quota did not rise.
func TestMovedResetStartsReminderProgressAnew(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-20*time.Hour))
		r.read(sevenDayGroup(sevenDayReset.Add(2*time.Minute)), sevenDayReset.Add(-19*time.Hour))
		r.want("within the tolerance", 0, 1)
		r.fail(false)
		r.read(sevenDayGroup(sevenDayReset.Add(10*time.Minute)), sevenDayReset.Add(-18*time.Hour))
		r.want("moved", 1, 2)
	})
}

// Each reading moves the reset by less than the tolerance. The progress
// stays with the reset of the first try.
func TestDriftingResetDoesNotCarryReminderProgress(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		for i := range 4 {
			drift := time.Duration(i) * time.Minute
			r.read(sevenDayGroup(sevenDayReset.Add(drift)), sevenDayReset.Add(-20*time.Hour+5*drift))
			// The fourth reading is out of the tolerance of the first.
			r.want(drift.String(), 0, 1+i/3)
		}
		if got := r.window().UndeliveredReminders["24"].Reset; got != formatReset(sevenDayReset.Add(3*time.Minute)) {
			t.Fatalf("progress for %s", got)
		}
	})
}

// A reminder pending when its group is hidden goes on once the group shows
// again in the same cycle; one that came due while hidden is done with. In
// the next cycle neither counts.
func TestHiddenGroupReminderProgress(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24, 10)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-20*time.Hour))
		r.want("first try", 0, 1)
		hiddenAt := sevenDayReset.Add(-19 * time.Hour)
		hidden := func(shown time.Time) Group {
			g := sevenDayGroup(sevenDayReset)
			g.Hidden, g.HiddenSince, g.Shown = shown.IsZero(), hiddenAt, shown
			return g
		}
		r.read(hidden(time.Time{}), sevenDayReset.Add(-18*time.Hour))
		r.read(hidden(time.Time{}), sevenDayReset.Add(-9*time.Hour))
		r.want("hidden", 0, 1)
		r.fail(false)
		r.read(hidden(sevenDayReset.Add(-8*time.Hour)), sevenDayReset.Add(-7*time.Hour))
		r.want("shown", 1, 1)
		if got := r.window(); len(got.UndeliveredReminders) != 0 || got.ResetNotices["10"] == "" {
			t.Fatalf("state %+v", got)
		}
		next := sevenDayReset.Add(7 * 24 * time.Hour)
		r.read(sevenDayGroup(next), next.Add(-20*time.Hour))
		r.want("next cycle", 2, 2)
	})
}

// A reading just after the recorded reset may report the same reset a little
// later and still be before it.
func TestReminderProgressOutlivesItsResetByTheTolerance(t *testing.T) {
	eachHalf(t, func(t *testing.T, pushFails bool) {
		r := newReminderRun(t, pushFails, 24)
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-30*time.Hour))
		r.read(sevenDayGroup(sevenDayReset), sevenDayReset.Add(-20*time.Hour))
		r.fail(false)
		r.read(sevenDayGroup(sevenDayReset.Add(90*time.Second)), sevenDayReset.Add(30*time.Second))
		r.want("retry", 1, 1)
	})
}
