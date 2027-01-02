package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

var totalStart = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// totalTest feeds one total to ProcessTotal and takes what it sends.
type totalTest struct {
	t     *testing.T
	a     *Alerts
	st    *store.State
	now   time.Time
	total Total
	sent  []Message
	err   error
}

func (s *totalTest) Send(_ context.Context, msg Message) error {
	if s.err == nil {
		s.sent = append(s.sent, msg)
	}
	return s.err
}

func newTotalTest(t *testing.T, window quota.Window, remaining ...float64) *totalTest {
	cfg := config.Default()
	cfg.Timezone = "UTC"
	s := &totalTest{t: t, st: store.NewState(), now: totalStart}
	s.a = &Alerts{Cfg: cfg, Lang: LangZH, Sender: s}
	s.total = Total{Key: "codex|GPT|" + window.ID, Provider: "codex", Group: "GPT", WindowID: window.ID}
	for i := range remaining {
		s.total.Members = append(s.total.Members, TotalMember{Key: "codex:" + string(rune('a'+i)) + ":codex:main", Weight: 1, Plan: "Plus", Window: window})
	}
	s.want(s.read(remaining...))
	return s
}

// read processes a reading of every member after a minute and returns the
// types of the items sent.
func (s *totalTest) read(remaining ...float64) []string {
	s.t.Helper()
	s.now = s.now.Add(time.Minute)
	for i, r := range remaining {
		s.total.Members[i].Window.Remaining = r
	}
	s.sent = nil
	s.a.ProcessTotal(context.Background(), s.st, s.total, s.now)
	var types []string
	for _, msg := range s.sent {
		if len(msg.Items) != 1 {
			s.t.Fatalf("want one item to a message: %+v", msg)
		}
		item := msg.Items[0]
		if item.Scope != "total" || item.Account != "" || item.ResetAt != "" || item.Window != s.total.WindowID || item.Group != s.total.Group || item.RemainingPercent == nil {
			s.t.Fatalf("item %+v", item)
		}
		types = append(types, item.Type)
	}
	return types
}

func (s *totalTest) want(got []string, types ...string) {
	s.t.Helper()
	if strings.Join(got, ",") != strings.Join(types, ",") {
		s.t.Fatalf("sent %v, want %v: %+v", got, types, s.sent)
	}
}

func fiveHourWindow() quota.Window {
	return quota.Window{ID: quota.WindowFiveHour, Label: quota.LabelFiveHour, Period: quota.FiveHours}
}

func weekWindow() quota.Window {
	return quota.Window{ID: quota.WindowSevenDay, Label: quota.LabelSevenDay, Period: quota.SevenDays}
}

func TestTotalThresholds(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 90, 90)
	// One account used up is no total used up.
	s.want(s.read(0, 80), SeverityNotice)
	if got := s.sent[0]; got.Title != "🟡 GPT 合计 · 5h 40%" || got.Label != "GPT 合计" || got.Group != "" || *got.Items[0].RemainingPercent != 40 {
		t.Fatalf("message %+v", got)
	}
	s.want(s.read(0, 80))
	s.want(s.read(0, 41))
	s.want(s.read(0, 39), SeverityLow)
	// Around a threshold, the small rises of readings notify once.
	s.want(s.read(0, 42))
	s.want(s.read(0, 39))
	s.want(s.read(0, 20), SeverityCritical)
	s.want(s.read(0, 0), SeverityExhausted)
	s.want(s.read(0, 0))
}

func TestTotalWeights(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 90, 90)
	s.total.Members[0].Weight = 20
	s.want(s.read(90, 90))
	s.want(s.read(0, 90), SeverityCritical)
	// An account with hardly any weight still has quota left.
	s.total.Members[1].Weight = 0.0001
	s.want(s.read(50, 80))
	s.want(s.read(0, 80), SeverityCritical)
	if got := s.sent[0]; !strings.HasSuffix(got.Title, "<1%") || *got.Items[0].RemainingPercent <= 0 {
		t.Fatalf("message %+v", got)
	}
	// Weights that overflow when added up.
	s.total.Members[0].Weight, s.total.Members[1].Weight = 1.5e308, 1.5e308
	s.want(s.read(60, 60))
	s.want(s.read(40, 40), SeverityNotice)
}

// Three equal accounts at a threshold are at it, whatever the rounding of
// their weights.
func TestTotalAtThreshold(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 90, 90, 90)
	for i := range s.total.Members {
		s.total.Members[i].Weight = 0.1
	}
	s.want(s.read(90, 90, 90))
	s.want(s.read(10, 10, 10), SeverityCritical)
}

func TestTotalRecoveryAfterCritical(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60, 60)
	// Resets that come before the total was critical are no recovery.
	s.want(s.read(10, 50, 50), SeverityNotice)
	s.want(s.read(100, 50, 50))
	s.want(s.read(5, 5, 5), SeverityCritical)
	// Back a little, and still critical.
	s.want(s.read(18, 5, 5))
	s.want(s.read(100, 5, 5), KindRecovery)
	if got := s.sent[0]; got.Title != "✅ GPT 合计 · 5h 已恢复到 37%" || !strings.Contains(got.Body, "恢复前合计剩余：5%") || *got.Items[0].RemainingPercent != 36.67 {
		t.Fatalf("message %+v", got)
	}
	// The other accounts reset later: the total is out of critical already.
	s.want(s.read(100, 100, 5))
	s.want(s.read(100, 100, 100))
	// The thresholds count anew.
	s.want(s.read(40, 40, 40), SeverityNotice)
}

func TestTotalSmallRiseIsNoRecovery(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	s.want(s.read(9, 9), SeverityCritical)
	s.want(s.read(11, 11))
	s.want(s.read(9, 9))
	s.want(s.read(12, 12))
	s.want(s.read(14, 14), KindRecovery)
}

func TestTotalRecoveryAll(t *testing.T) {
	s := newTotalTest(t, weekWindow(), 100, 100)
	s.want(s.read(99, 100))
	s.want(s.read(100, 100))
	s.want(s.read(70, 60))
	// The accounts reset apart, each a rise of its own.
	s.want(s.read(100, 60), KindRecovery)
	s.want(s.read(100, 60))
	s.want(s.read(100, 100), KindRecovery)
	s.a.Cfg.RecoveryNotify.SevenDay = config.RecoveryOff
	s.want(s.read(60, 60))
	s.want(s.read(100, 100))
	s.a.Cfg.RecoveryNotify.SevenDay = config.RecoveryAll
	s.want(s.read(100, 100))
}

// A window that only passed its reset is full for the thresholds, but the
// total recovers with the reading after it.
func TestTotalRecoveryTakesReading(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	s.want(s.read(0, 0), SeverityExhausted)
	s.total.Members[0].Window.Elapsed = s.now
	s.want(s.read(100, 0))
	s.want(s.read(100, 0))
	s.total.Members[0].Window.Elapsed = time.Time{}
	s.want(s.read(90, 0), KindRecovery)
}

func TestTotalMembersStartOver(t *testing.T) {
	s := newTotalTest(t, weekWindow(), 60, 60)
	s.want(s.read(5, 5), SeverityCritical)
	// Another account: neither a recovery nor, when it leaves, a fall.
	two := s.total.Members
	s.total.Members = append(append([]TotalMember(nil), two...), TotalMember{Key: "codex:z:codex:main", Weight: 1, Window: weekWindow()})
	s.want(s.read(5, 5, 100))
	s.total.Members = two
	s.want(s.read(5, 5))
	s.want(s.read(5, 80), KindRecovery)
	// Another weight.
	s.total.Members[0].Weight = 20
	s.want(s.read(5, 80))
	s.total.Members[0].Weight = 1
	s.want(s.read(5, 80))
	// Another account in place of one.
	s.total.Members[1].Key = "codex:y:codex:main"
	s.want(s.read(5, 5))
	// Another plan of the same weight; one read for the first time is none.
	s.total.Members[1].Plan = "Enterprise"
	s.want(s.read(5, 100))
	s.total.Members[1].Plan = ""
	s.want(s.read(5, 20), SeverityLow)
}

func TestTotalThresholdChange(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	s.want(s.read(55, 55))
	s.a.Cfg.NoticeThreshold = 70
	s.want(s.read(55, 55))
	s.want(s.read(54, 54))
	s.a.Cfg.NoticeThreshold = 50
	s.want(s.read(54, 54))
	s.want(s.read(49, 49), SeverityNotice)
	s.want(s.read(8, 8), SeverityCritical)
	s.want(s.read(9, 9))
	// Out of critical by the threshold alone.
	s.a.Cfg.CriticalThreshold = 5
	s.want(s.read(9, 9))
	s.want(s.read(14, 14))
	s.want(s.read(4, 4), SeverityCritical)
}

func TestTotalHidden(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	s.total.Hidden = true
	s.want(s.read(5, 5))
	s.total.Hidden = false
	s.want(s.read(0, 0))
	s.want(s.read(0, 0))
	s.want(s.read(50, 50), KindRecovery)
}

func TestTotalRetriesFailedDelivery(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	failed := 0
	s.a.OnError = func(Message, error) { failed++ }
	s.err = errors.New("down")
	s.read(5, 5)
	s.read(5, 5)
	if failed != 1 {
		t.Fatalf("tried %d times within totalRetryGap", failed)
	}
	s.err = nil
	s.want(s.read(5, 5))
	s.now = s.now.Add(totalRetryGap)
	s.want(s.read(5, 5), SeverityCritical)
	s.err = errors.New("down")
	s.read(60, 60)
	s.err = nil
	s.now = s.now.Add(totalRetryGap)
	s.want(s.read(60, 60), KindRecovery)
	// One that waited too long is given up.
	s.err = errors.New("down")
	s.read(5, 5)
	s.now = s.now.Add(totalRetryGap)
	s.read(60, 60)
	s.err = nil
	s.now = s.now.Add(pendingRecoveryAge)
	s.want(s.read(60, 60))
	// Without a channel, the baseline goes on as if delivered.
	s.err = ErrNotConfigured
	s.read(5, 5)
	s.err = nil
	s.want(s.read(5, 5))
}

// The reminder goes by the resets of the accounts, and says that only some
// of them reset.
func TestTotalReminder(t *testing.T) {
	s := newTotalTest(t, weekWindow(), 60, 60, 100)
	first, second := s.now.Add(25*time.Hour), s.now.Add(60*time.Hour)
	s.total.Members[0].Window.Reset = first
	s.total.Members[1].Window.Reset = second
	// Unused: its reset brings nothing back.
	s.total.Members[2].Window.Reset = first
	s.want(s.read(60, 60, 100))
	s.now = first.Add(-24 * time.Hour)
	s.want(s.read(60, 60, 100), KindReminder)
	if got := s.sent[0]; got.Title != "⏰ GPT 合计 · 7d 部分账号即将重置" || !strings.HasPrefix(got.Body, "3 个账号中有 1 个即将重置，合计只恢复一部分：\n") ||
		strings.Count(got.Body, FormatTime(first, time.UTC, LangZH)) != 1 || strings.Contains(got.Body, FormatTime(second, time.UTC, LangZH)) {
		t.Fatalf("message %+v", got)
	}
	s.total.Members[0].Window.Reset = first.Add(time.Minute)
	s.want(s.read(60, 60, 100))
	// Nothing worth using up is left of the second account.
	s.now = second.Add(-24 * time.Hour)
	s.total.Members[0].Window.Reset = time.Time{}
	s.want(s.read(60, 8, 100))
	s.a.Cfg.ResetReminder.SevenDay = config.ReminderAll
	s.want(s.read(60, 8, 100), KindReminder)
	s.a.Cfg.ResetReminder.SevenDay = config.ReminderOff
	s.total.Members[0].Window.Reset = s.now.Add(time.Hour)
	s.want(s.read(60, 8, 100))
}

func TestTotalEnglish(t *testing.T) {
	s := newTotalTest(t, weekWindow(), 60, 60)
	s.a.Lang = LangEN
	s.total.Members[0].Window.Reset = s.now.Add(75 * time.Hour)
	s.want(s.read(20, 60), SeverityNotice)
	got := s.sent[0]
	if got.Title != "🟡 GPT total · 7d 40%" || got.Body != "Total remaining: 40% (weighted average of 2 accounts)\nNext account reset: 03d | 12/04 Fri 15:01" {
		t.Fatalf("message %+v", got)
	}
	for key := range totalTexts[LangZH] {
		if totalTexts[LangEN][key] == "" || len(totalTexts[LangEN]) != len(totalTexts[LangZH]) {
			t.Fatalf("text %s", key)
		}
	}
}

// partialTest is a totalTest whose totals go to Bark and to the MCP inbox,
// each of which can fail. The state is read back before every reading, as
// after a restart.
type partialTest struct {
	*totalTest
	bark *fakeSender
	in   *inbox
}

func newPartialTest(t *testing.T, window quota.Window, remaining ...float64) *partialTest {
	p := &partialTest{totalTest: newTotalTest(t, window, remaining...), bark: &fakeSender{}, in: &inbox{}}
	all := filter("total", "notice low critical exhausted recovery reminder")
	p.a.Sender = &Fanout{Channels: []Channel{{Name: "Bark", Sender: p.bark, Filter: all}}, Inbox: p.in.with(all)}
	return p
}

func (p *partialTest) fail(bark, inbox bool) {
	p.bark.fail, p.in.err = bark, nil
	if inbox {
		p.in.err = errors.New("disk full")
	}
}

// read processes a reading an hour or after later, past every retry gap.
func (p *partialTest) read(after time.Duration, remaining ...float64) {
	p.t.Helper()
	p.st = reload(p.t, p.st)
	p.now = p.now.Add(after - time.Minute)
	p.totalTest.read(remaining...)
}

// want checks what Bark and the inbox got since the last check.
func (p *partialTest) want(bark, inbox string) {
	p.t.Helper()
	var pushed, queued []string
	for _, msg := range p.bark.sent {
		pushed = append(pushed, msg.Items[0].Type)
	}
	for _, item := range p.in.items {
		queued = append(queued, item.Type)
	}
	if got := strings.Join(pushed, " "); got != bark {
		p.t.Fatalf("Bark got %q, want %q", got, bark)
	}
	if got := strings.Join(queued, " "); got != inbox {
		p.t.Fatalf("the inbox got %q, want %q", got, inbox)
	}
	p.bark.sent, p.in.items = nil, nil
}

// The finished half of a threshold alert is not repeated, however long the
// other one is retried.
func TestTotalThresholdProgress(t *testing.T) {
	for _, pushFails := range []bool{true, false} {
		p := newPartialTest(t, fiveHourWindow(), 60, 60)
		p.fail(pushFails, !pushFails)
		want := func(finished, other string) {
			t.Helper()
			if pushFails {
				p.want(other, finished)
			} else {
				p.want(finished, other)
			}
		}
		p.read(time.Hour, 19, 19)
		want("low", "")
		for range 3 {
			p.read(24*time.Hour, 19, 19)
		}
		// Around the threshold it is the same alert.
		p.read(time.Hour, 21, 21)
		p.read(time.Hour, 19, 19)
		want("", "")
		// A lower total is news, and covers the higher ones.
		p.read(time.Hour, 9, 9)
		want("critical", "")
		p.read(time.Hour, 11, 11)
		want("", "")
		p.fail(false, false)
		p.read(time.Hour, 11, 11)
		want("", "low")
		// Critical again: only the half that never got it does.
		p.read(time.Hour, 9, 9)
		want("", "critical")
		p.read(time.Hour, 9, 9)
		want("", "")
		if ts := p.st.Totals[p.total.Key]; ts.Undelivered != (store.TotalAlerts{}) {
			t.Fatalf("progress left: %+v", ts.Undelivered)
		}
	}
}

// After a recovery the thresholds are notified anew, and each recovery is
// its own.
func TestTotalRecoveryProgress(t *testing.T) {
	p := newPartialTest(t, weekWindow(), 90, 90)
	p.fail(true, false)
	p.read(time.Hour, 5, 5)
	p.want("", "critical")
	p.read(10*time.Minute, 90, 5)
	p.want("", "recovery")
	p.read(10*time.Minute, 90, 5)
	p.want("", "")
	// The second account comes back before the first recovery was pushed:
	// news for the inbox, one push for both.
	p.read(10*time.Minute, 90, 90)
	p.want("", "recovery")
	p.fail(false, true)
	p.read(10*time.Minute, 90, 90)
	p.want("recovery", "")
	p.read(10*time.Minute, 5, 5)
	p.want("critical", "")
	p.fail(false, false)
	p.read(10*time.Minute, 5, 5)
	p.want("", "critical")

	// The other way round.
	p.fail(false, true)
	p.read(10*time.Minute, 90, 90)
	p.want("recovery", "")
	p.read(10*time.Minute, 90, 90)
	p.want("", "")
	p.fail(false, false)
	p.read(10*time.Minute, 90, 90)
	p.want("", "recovery")
	// A pending alert the total rose from to another level was told.
	p.fail(true, false)
	p.read(time.Hour, 9, 9)
	p.want("", "critical")
	p.a.Cfg.RecoveryNotify.SevenDay = config.RecoveryOff
	p.read(time.Hour, 16, 16)
	p.want("", "")
	p.read(time.Hour, 9, 9)
	p.want("", "critical")
}

// With after_critical a further rise is no news: the inbox keeps its one
// recovery while the push is retried.
func TestTotalRecoveryProgressAfterCritical(t *testing.T) {
	p := newPartialTest(t, fiveHourWindow(), 90, 90)
	p.read(time.Hour, 5, 5)
	p.want("critical", "critical")
	p.fail(true, false)
	p.read(time.Hour, 60, 5)
	p.want("", "recovery")
	p.read(10*time.Minute, 60, 60)
	p.want("", "")
	p.fail(false, false)
	p.read(10*time.Minute, 60, 60)
	p.want("recovery", "")
	p.fail(true, false)
	p.read(time.Hour, 5, 5)
	p.read(time.Hour, 60, 60)
	p.want("", "critical recovery")
	// Critical again within totalRetryGap, and out of it: another recovery.
	p.read(time.Minute, 5, 5)
	p.read(time.Minute, 60, 60)
	p.read(totalRetryGap, 60, 60)
	p.want("", "recovery")
}

// Other members and thresholds do not take over the progress of an alert of
// the same name.
func TestTotalProgressStartsOver(t *testing.T) {
	p := newPartialTest(t, fiveHourWindow(), 60, 60)
	p.fail(true, false)
	p.read(time.Hour, 9, 9)
	p.want("", "critical")
	p.total.Members[1].Key = "codex:z:codex:main"
	p.read(time.Hour, 60, 60)
	p.read(time.Hour, 9, 9)
	p.want("", "critical")
	// Low under the new thresholds, and told already; critical is news.
	p.a.Cfg.CriticalThreshold = 5
	p.read(time.Hour, 9, 9)
	p.want("", "")
	p.read(time.Hour, 4, 4)
	p.want("", "critical")
	// Hidden, it is done with.
	p.total.Hidden = true
	p.read(time.Hour, 4, 4)
	p.total.Hidden = false
	p.fail(false, false)
	p.read(time.Hour, 4, 4)
	p.read(time.Hour, 4, 4)
	p.want("", "")
}

// The progress of a reminder is that of one account and one reset.
func TestTotalReminderProgress(t *testing.T) {
	for _, pushFails := range []bool{true, false} {
		p := newPartialTest(t, weekWindow(), 60, 60)
		want := func(finished, other string) {
			t.Helper()
			if pushFails {
				p.want(other, finished)
			} else {
				p.want(finished, other)
			}
		}
		first := p.now.Add(25 * time.Hour)
		p.total.Members[0].Window.Reset = first
		p.total.Members[1].Window.Reset = first.Add(4 * time.Hour)
		p.read(time.Minute, 60, 60)
		p.fail(pushFails, !pushFails)
		p.read(2*time.Hour, 60, 60)
		want("reminder", "")
		// The reset time of a reading differs a little.
		p.total.Members[0].Window.Reset = first.Add(time.Minute)
		p.read(time.Hour, 60, 60)
		want("", "")
		// The second account comes due: news, without the first again.
		p.read(3*time.Hour, 60, 60)
		want("reminder", "")
		p.fail(false, false)
		p.read(time.Hour, 60, 60)
		want("", "reminder")
		p.read(time.Hour, 60, 60)
		want("", "")
		// The next cycle of both, whose reminders fail and then lapse.
		p.a.Cfg.RecoveryNotify.SevenDay = config.RecoveryOff
		second := first.Add(7 * 24 * time.Hour)
		p.total.Members[0].Window.Reset, p.total.Members[1].Window.Reset = second, second
		p.fail(pushFails, !pushFails)
		p.now = second.Add(-10 * time.Hour)
		p.read(time.Hour, 60, 60)
		want("reminder", "")
		third := second.Add(7 * 24 * time.Hour)
		p.total.Members[0].Window.Reset, p.total.Members[1].Window.Reset = third, third
		p.now = second
		p.read(time.Hour, 60, 60)
		for _, m := range p.st.Totals[p.total.Key].Members {
			if len(m.Undelivered) != 0 {
				t.Fatalf("progress of a past reset: %+v", m.Undelivered)
			}
		}
		p.now = third.Add(-10 * time.Hour)
		p.read(time.Hour, 60, 60)
		want("reminder", "")
		// Other members start without it, and owe no reminder due before.
		p.total.Members[1].Weight = 2
		p.fail(false, false)
		p.read(time.Hour, 60, 60)
		p.read(time.Hour, 60, 60)
		want("", "")
	}
}

// Other thresholds judge anew what was delivered and what is still to be
// delivered, each by its own total, and are no crossing themselves.
func TestTotalThresholdChangeProgress(t *testing.T) {
	type step struct {
		levels          [3]float64
		remaining       float64
		finished, other string // what the working and the failing half get
		repaired        bool   // both halves work from this step on
	}
	old, lower := [3]float64{50, 20, 10}, [3]float64{50, 5, 2}
	for name, steps := range map[string][]step{
		// 15% was delivered as low and 8% in part as critical. Both are
		// notice under the lower thresholds, so 4% is the first low.
		"pending alert lapses": {
			{levels: lower, remaining: 8},
			{levels: lower, remaining: 4, finished: "low", other: "low", repaired: true},
			{levels: lower, remaining: 4},
			{levels: lower, remaining: 1, finished: "critical", other: "critical"},
		},
		"lapses with the fall": {
			{levels: lower, remaining: 4, finished: "low", other: "low", repaired: true},
		},
		// 8% is low, and 15% no longer: the other half still has to get it.
		"pending alert changes its level": {
			{levels: [3]float64{50, 12, 5}, remaining: 8},
			{levels: [3]float64{50, 12, 5}, remaining: 8, other: "low", repaired: true},
			{levels: [3]float64{50, 12, 5}, remaining: 4, finished: "critical", other: "critical"},
		},
		// Both are low: nothing is left to tell.
		"pending alert is covered": {
			{levels: [3]float64{50, 20, 5}, remaining: 8, repaired: true},
			{levels: [3]float64{50, 20, 5}, remaining: 4, finished: "critical", other: "critical"},
		},
		// 15% is critical under the higher thresholds, but was told as low.
		"raised over the delivered total": {
			{levels: [3]float64{50, 30, 16}, remaining: 8},
			{levels: [3]float64{50, 30, 16}, remaining: 8, other: "critical", repaired: true},
			{levels: [3]float64{50, 30, 16}, remaining: 7},
		},
		// Back above the critical threshold, the alert of 8% is not pending,
		// but its finished half stays done, also through a change and back.
		"not pending": {
			{levels: old, remaining: 11},
			{levels: lower, remaining: 11},
			{levels: old, remaining: 11},
			{levels: [3]float64{50, 9, 5}, remaining: 11},
			{levels: [3]float64{50, 9, 5}, remaining: 8, other: "low", repaired: true},
			{levels: [3]float64{50, 9, 5}, remaining: 8},
		},
		"changed back": {
			{levels: lower, remaining: 11},
			{levels: old, remaining: 8, other: "critical", repaired: true},
			{levels: old, remaining: 8},
		},
	} {
		for _, pushFails := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/push fails", false: "/inbox fails"}[pushFails], func(t *testing.T) {
				p := newPartialTest(t, fiveHourWindow(), 60, 60)
				want := func(finished, other string) {
					t.Helper()
					if pushFails {
						finished, other = other, finished
					}
					p.want(finished, other)
				}
				p.read(time.Hour, 15, 15)
				want("low", "low")
				p.fail(pushFails, !pushFails)
				p.read(time.Hour, 8, 8)
				want("critical", "")
				for _, s := range steps {
					if s.repaired {
						p.fail(false, false)
					}
					p.a.Cfg.NoticeThreshold, p.a.Cfg.LowThreshold, p.a.Cfg.CriticalThreshold = s.levels[0], s.levels[1], s.levels[2]
					p.read(time.Hour, s.remaining, s.remaining)
					want(s.finished, s.other)
				}
			})
		}
	}
}

// The same with alerts of which no half was delivered.
func TestTotalThresholdChangeUndelivered(t *testing.T) {
	s := newTotalTest(t, fiveHourWindow(), 60, 60)
	s.want(s.read(15, 15), SeverityLow)
	s.err = errors.New("down")
	s.read(8, 8)
	s.err = nil
	s.a.Cfg.LowThreshold, s.a.Cfg.CriticalThreshold = 5, 2
	s.now = s.now.Add(totalRetryGap)
	s.want(s.read(8, 8))
	s.want(s.read(4, 4), SeverityLow)
	// A pending one that the delivered total would cover under the new
	// thresholds is still sent.
	s.want(s.read(45, 45))
	s.err = errors.New("down")
	s.read(4, 4)
	s.err = nil
	s.a.Cfg.LowThreshold = 46
	s.now = s.now.Add(totalRetryGap)
	s.want(s.read(4, 4), SeverityLow)
}

// The members of an exhausted total stay used up under other thresholds.
func TestTotalThresholdChangeExhausted(t *testing.T) {
	p := newPartialTest(t, fiveHourWindow(), 60, 60)
	p.fail(true, false)
	p.read(time.Hour, 0, 0)
	p.want("", "exhausted")
	p.a.Cfg.LowThreshold, p.a.Cfg.CriticalThreshold = 5, 2
	p.read(time.Hour, 0, 0)
	p.want("", "")
	p.fail(false, false)
	p.read(time.Hour, 0, 0)
	p.want("exhausted", "")
	p.a.Cfg.CriticalThreshold = 1
	p.read(time.Hour, 0, 0)
	p.want("", "")
}

// eachReminderHalf runs a partialTest with one account that comes due an hour
// after the start, and another one that resets long after. finished is the
// half that works, other the one that fails.
func eachReminderHalf(t *testing.T, run func(t *testing.T, p *partialTest, reset time.Time, want func(finished, other string))) {
	for name, pushFails := range map[string]bool{"push fails": true, "inbox fails": false} {
		t.Run(name, func(t *testing.T) {
			p := newPartialTest(t, weekWindow(), 60, 60)
			reset := p.now.Add(25 * time.Hour)
			p.total.Members[0].Window.Reset = reset
			p.total.Members[1].Window.Reset = reset.Add(72 * time.Hour)
			p.read(time.Minute, 60, 60)
			p.fail(pushFails, !pushFails)
			run(t, p, reset, func(finished, other string) {
				t.Helper()
				if pushFails {
					finished, other = other, finished
				}
				p.want(finished, other)
			})
		})
	}
}

// Each reading moves the reset by less than the tolerance. The progress
// stays with the reset of the first try, and a reset out of its tolerance
// is another reminder for both halves.
func TestTotalReminderProgressDrift(t *testing.T) {
	eachReminderHalf(t, func(t *testing.T, p *partialTest, reset time.Time, want func(finished, other string)) {
		at := func(drift time.Duration) {
			p.total.Members[0].Window.Reset = reset.Add(drift)
			p.read(time.Hour, 60, 60)
		}
		at(0)
		at(0)
		want("reminder", "")
		at(time.Minute)
		at(2 * time.Minute)
		want("", "")
		at(2*time.Minute + time.Second)
		want("reminder", "")
		if got := p.st.Totals[p.total.Key].Members[p.total.Members[0].Key].Undelivered["24"].Reset; got != formatReset(reset.Add(2*time.Minute+time.Second)) {
			t.Fatalf("progress for %s", got)
		}
		at(4 * time.Minute)
		want("", "")
		p.fail(false, false)
		at(4 * time.Minute)
		want("", "reminder")
		at(4 * time.Minute)
		want("", "")
	})
}

// Of two accounts, only the one whose reset moved away is reminded again.
func TestTotalReminderProgressDriftOfOneAccount(t *testing.T) {
	eachReminderHalf(t, func(t *testing.T, p *partialTest, reset time.Time, want func(finished, other string)) {
		p.total.Members[1].Window.Reset = reset
		p.read(2*time.Hour, 60, 60)
		want("reminder", "")
		for i := range 2 {
			p.total.Members[0].Window.Reset = reset.Add(time.Duration(i+1) * 90 * time.Second)
			p.read(time.Hour, 60, 60)
			if i == 0 {
				want("", "")
			}
		}
		if len(p.bark.sent) == 1 && !strings.Contains(p.bark.sent[0].Body, "2 个账号中有 1 个即将重置") {
			t.Fatalf("body %q", p.bark.sent[0].Body)
		}
		want("reminder", "")
		p.fail(false, false)
		p.read(time.Hour, 60, 60)
		// Both still lack the same half, so one message covers them.
		want("", "reminder")
	})
}

// A reading just after the recorded reset can report the same reset a
// little later and still be before it.
func TestTotalReminderProgressOutlivesItsReset(t *testing.T) {
	eachReminderHalf(t, func(t *testing.T, p *partialTest, reset time.Time, want func(finished, other string)) {
		p.read(2*time.Hour, 60, 60)
		want("reminder", "")
		p.fail(false, false)
		p.now = reset.Add(30*time.Second - time.Hour)
		p.total.Members[0].Window.Reset = reset.Add(90 * time.Second)
		p.read(time.Hour, 60, 60)
		want("", "reminder")
	})
}

// The progress is kept for the tolerance after the reset, and no longer.
func TestTotalReminderProgressDropped(t *testing.T) {
	eachReminderHalf(t, func(t *testing.T, p *partialTest, reset time.Time, want func(finished, other string)) {
		p.read(2*time.Hour, 60, 60)
		want("reminder", "")
		p.total.Members[0].Window.Reset = time.Time{}
		for _, after := range []time.Duration{2*time.Minute - time.Second, 2 * time.Minute} {
			p.now = reset.Add(after - time.Hour)
			p.read(time.Hour, 60, 60)
			if got := len(p.st.Totals[p.total.Key].Members[p.total.Members[0].Key].Undelivered); (got == 1) != (after < 2*time.Minute) {
				t.Fatalf("%d left %s after the reset", got, after)
			}
		}
	})
}
