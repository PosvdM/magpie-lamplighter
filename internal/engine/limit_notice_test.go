package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

const agyClaude = "antigravity:4:antigravity:claude-and-gpt-models"

// noticeHost is a host that keeps limit notices, by pin.
type noticeHost struct {
	*fakeHost
	e       *Engine
	notices map[string][]host.LimitNotice
	err     error
	reads   int
	asked   []host.Account
	locked  bool
}

func (h *noticeHost) AgyLimitNotices(accounts []host.Account, now time.Time) (map[string][]host.LimitNotice, error) {
	h.reads++
	h.asked = accounts
	if h.e.mu.TryLock() {
		h.e.mu.Unlock()
	} else {
		h.locked = true
	}
	return h.notices, h.err
}

// refusedCard is Magpie's card of the account "4" while agy's usage command
// refuses it.
func refusedCard() host.KeptQuota {
	return host.KeptQuota{Pin: "4", Unreadable: true, UsageRefused: true, Reason: "agy's usage command reports that this account is not eligible for Antigravity"}
}

// noticeEngine is agyHost with limit notices of three models, two of them
// Gemini's, and the account's usage refused.
func noticeEngine(t *testing.T, c *clock) (*noticeHost, *Engine) {
	t.Helper()
	base, e := agyHost(t, c)
	until := time.Date(2027, 2, 3, 14, 48, 17, 0, time.UTC)
	h := &noticeHost{fakeHost: base, e: e, notices: map[string][]host.LimitNotice{"4": {
		{Model: "claude-sonnet-4-6", Until: until}, {Model: "gemini-3.5-flash", Until: until.Add(time.Hour)},
		{Model: "gemini-4-neon", Until: until}, {Model: "other-model", Until: until},
	}}}
	e.host = h
	setKept(base, refusedCard())
	e.pollKept(context.Background())
	return h, e
}

// pageNotices are the models of the limit notices the page gets, by group.
func pageNotices(e *Engine) map[string][]string {
	s := e.Status()
	e.AddLimitNotices(&s)
	out := map[string][]string{}
	for _, a := range s.Accounts {
		for _, g := range a.Groups {
			for _, n := range g.LimitNotices {
				out[g.Key] = append(out[g.Key], n.Model)
			}
		}
	}
	return out
}

// While agy's usage command refuses the account, each group without
// windows shows the notices of its own models, beside the account's error.
// A reading of a group replaces that group's alone.
func TestLimitNoticesStandInForARefusedReading(t *testing.T) {
	c := &clock{t: time.Date(2027, 2, 1, 10, 0, 0, 0, shanghai)}
	h, e := noticeEngine(t, c)
	want := map[string][]string{agyGemini: {"gemini-3.5-flash", "gemini-4-neon"}, agyClaude: {"claude-sonnet-4-6"}}
	if got := pageNotices(e); !reflect.DeepEqual(got, want) || h.reads != 1 || h.locked {
		t.Fatalf("notices %v, %d reads, engine locked %v", got, h.reads, h.locked)
	}
	if len(h.asked) != 1 || h.asked[0].Pin != "4" || h.asked[0].Provider != "agy-cli" {
		t.Fatalf("asked for %+v", h.asked)
	}
	s := e.Status()
	e.AddLimitNotices(&s)
	a := s.Accounts[0]
	if raw, _ := json.Marshal(a); a.Error == "" || len(a.Groups[0].Windows) != 0 || !strings.Contains(string(raw), `"limit_notices":[{"model":"gemini-3.5-flash","until":"2027-02-03T15:48:17Z"},{"model":"gemini-4-neon","until":"2027-02-03T14:48:17Z"}]`) {
		t.Fatalf("account %s", raw)
	}

	// An earlier reading of the Gemini group that Magpie still gives.
	partial := agyCard(c.t.Add(-time.Minute), 40)
	partial.Unreadable, partial.UsageRefused, partial.Reason = true, true, refusedCard().Reason
	setKept(h.fakeHost, partial)
	e.pollKept(context.Background())
	if got := pageNotices(e); !reflect.DeepEqual(got, map[string][]string{agyClaude: {"claude-sonnet-4-6"}}) {
		t.Fatalf("beside a reading: %v", got)
	}

	// A notice that ended, or no file, leaves the error as it was.
	setKept(h.fakeHost, refusedCard())
	e.pollKept(context.Background())
	for _, err := range []error{nil, errors.New("unreadable")} {
		h.notices, h.err = nil, err
		if got := pageNotices(e); len(got) != 0 || agyStatus(t, e).Error == "" {
			t.Fatalf("without notices: %v, error %q", got, agyStatus(t, e).Error)
		}
	}
}

// Nothing but the refused usage command lets notices show: not an account
// Magpie has not read or has no card of, a good reading, another failure,
// a credential problem, or an account switched off. The file is not read
// then.
func TestLimitNoticesNeedARefusedReading(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: time.Date(2027, 2, 1, 10, 0, 0, 0, shanghai)}
	for name, change := range map[string]func(h *noticeHost, e *Engine){
		"not read yet": func(h *noticeHost, e *Engine) { setKept(h.fakeHost, host.KeptQuota{Pin: "4", NotRead: true}) },
		"no card":      func(h *noticeHost, e *Engine) { setKept(h.fakeHost) },
		"good reading": func(h *noticeHost, e *Engine) { setKept(h.fakeHost, agyCard(c.t, 0)) },
		"signed out": func(h *noticeHost, e *Engine) {
			setKept(h.fakeHost, host.KeptQuota{Pin: "4", Unreadable: true, Reason: "agy usage needs authentication."})
		},
		"credential problem": func(h *noticeHost, e *Engine) { e.publishCredential("4", failure.ReasonAuth) },
		"suspended":          func(h *noticeHost, e *Engine) { e.publishCredential("4", failure.ReasonSuspended) },
		"switched off": func(h *noticeHost, e *Engine) {
			h.auths[0].Disabled = true
			e.poll(ctx, e.config(), c.t, "", false)
		},
	} {
		h, e := noticeEngine(t, c)
		if len(pageNotices(e)) != 2 {
			t.Fatalf("%s: no notices before", name)
		}
		h.reads = 0
		change(h, e)
		e.pollKept(ctx)
		got := pageNotices(e)
		if name == "good reading" {
			// The card has only the Gemini group, and no failure.
			if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 0 {
				t.Errorf("window %+v", w)
			}
		}
		if len(got) != 0 || h.reads != 0 {
			t.Errorf("%s: %v, %d reads", name, got, h.reads)
		}
	}
}

// The notices are in the page's status alone: no window, sample, event,
// target, notification, kept state or MCP answer comes of them, and no
// request is sent for them.
func TestLimitNoticesChangeNothingElse(t *testing.T) {
	c := &clock{t: time.Date(2027, 2, 1, 10, 0, 0, 0, shanghai)}
	h, e := noticeEngine(t, c)
	snapshot := func() string {
		t.Helper()
		e.saveState()
		state, err := os.ReadFile(filepath.Join(e.defaultDataDir, "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		history, err := e.History(24*time.Hour, "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal([]any{e.Status(), history, listQuotas(t, e, c), len(h.requests), len(h.executed), len(h.refreshed)})
		if err != nil {
			t.Fatal(err)
		}
		return string(state) + string(raw)
	}
	snapshot() // listQuotas marks the engine as running.
	before, reads := snapshot(), h.reads
	if reads != 0 {
		t.Fatalf("%d reads without the page", reads)
	}
	if len(pageNotices(e)) != 2 {
		t.Fatal("no notices")
	}
	if after := snapshot(); after != before || strings.Contains(after, "gemini-4-neon") || strings.Contains(after, "limit_notices") {
		t.Fatalf("before %s\nafter %s", before, after)
	}
	if sent := e.alerts.Sender.(*fakeSender); len(sent.sent) != 0 {
		t.Fatalf("notifications %+v", sent.sent)
	}
}

// Status shows an account as one card left it, never the error of one card
// with the marks of another: with no limit notices beside the error of a
// card that says something else than the refusal.
//
// Each change waits for the engine's mutex, with a Status waiting behind
// it. A waiter of over 1 ms that wakes to find the mutex taken again turns
// on its starvation mode, which hands it to the waiters in their order: a
// change made under more than one lock would let that Status in between. The
// Status may also run before the change, which passes too: the test fails
// only for a mixed state, whatever the scheduling.
func TestKeptCardIsShownAsAWhole(t *testing.T) {
	type shown struct {
		err      string
		notRead  bool
		notices  bool
		problems string
	}
	signedOut := host.KeptQuota{Pin: "4", Unreadable: true, Reason: "agy usage needs authentication."}
	notRead := host.KeptQuota{Pin: "4", NotRead: true}
	refused := refusedCard()
	trouble := func(k host.KeptQuota) string { return keptUnreadable(k).Error() }
	for name, c := range map[string]struct {
		from host.KeptQuota
		// other is the error the account shows instead of the card's.
		other string
		// to is the next card, nil for none.
		to   *host.KeptQuota
		want shown
	}{
		"refused, then signed out":              {from: refused, to: &signedOut, want: shown{err: trouble(signedOut)}},
		"refused in a refresh, then signed out": {from: refused, other: "Magpie 刷新额度失败：" + trouble(refused), to: &signedOut, want: shown{err: trouble(signedOut)}},
		"refused, then not read":                {from: refused, to: &notRead, want: shown{notRead: true}},
		"refused, then no card":                 {from: refused, want: shown{err: errNoKeptCard.Error()}},
		"signed out, then refused":              {from: signedOut, to: &refused, want: shown{err: trouble(refused), notices: true}},
		"signed out in a refresh, then refused": {from: signedOut, other: "Magpie 刷新额度失败：" + trouble(signedOut), to: &refused, want: shown{err: trouble(refused), notices: true}},
		"not read, then refused":                {from: notRead, to: &refused, want: shown{err: trouble(refused), notices: true}},
		"not read, then no card":                {from: notRead, want: shown{err: errNoKeptCard.Error()}},
	} {
		t.Run(name, func(t *testing.T) {
			h, e := noticeEngine(t, &clock{t: time.Date(2027, 2, 1, 10, 0, 0, 0, shanghai)})
			setKept(h.fakeHost, c.from)
			e.pollKept(context.Background())
			if c.other != "" {
				e.mu.Lock()
				e.pollErrs["4"] = c.other
				e.mu.Unlock()
			}
			show := func(s Status) shown {
				e.AddLimitNotices(&s)
				a := s.Accounts[0]
				out := shown{err: a.Error, notRead: a.UsageNotRead, problems: a.CredentialProblem}
				for _, g := range a.Groups {
					out.notices = out.notices || len(g.LimitNotices) > 0
				}
				return out
			}
			before := show(e.Status())

			e.mu.Lock()
			cred := e.creds["4"]
			changed, seen := make(chan struct{}), make(chan Status, 1)
			go func() {
				defer close(changed)
				if c.to == nil {
					e.noteNoKeptCard(cred)
				} else {
					e.noteKeptCard(cred, *c.to)
				}
			}()
			time.Sleep(10 * time.Millisecond)
			go func() { seen <- e.Status() }()
			time.Sleep(10 * time.Millisecond)
			e.mu.Unlock()
			e.mu.Lock() // The change wakes to a taken mutex.
			time.Sleep(10 * time.Millisecond)
			e.mu.Unlock()
			<-changed
			between, after := show(<-seen), show(e.Status())
			if after != c.want {
				t.Fatalf("after the change %+v, want %+v", after, c.want)
			}
			if between != before && between != after {
				t.Fatalf("a mixed state %+v, between %+v and %+v", between, before, after)
			}

			// The whole card leaves the same.
			setKept(h.fakeHost)
			if c.to != nil {
				setKept(h.fakeHost, *c.to)
			}
			e.pollKept(context.Background())
			if got := show(e.Status()); got != c.want {
				t.Fatalf("after the next reading %+v, want %+v", got, c.want)
			}
		})
	}
}
