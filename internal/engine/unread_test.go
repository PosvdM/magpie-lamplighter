package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// The tests of this file cover a Claude account that is still in Magpie's
// account list while Magpie cannot read it.

const claudeMain = "claude:3:claude:main"

// keptClaudeEngineIn is newKeptClaudeEngine on the data directory dir.
func keptClaudeEngineIn(t *testing.T, c *clock, dir string, cards ...host.KeptQuota) (*Engine, *fakeHost, *fakeSender) {
	t.Helper()
	old := confirmDelays
	confirmDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { confirmDelays = old })
	h := claudeIgnitionHost(c, nil)
	h.keptOnly = true
	h.kept = cards
	e, sender := newTestEngineIn(t, h, c, dir)
	cfg := e.config()
	cfg.Providers["codex"] = config.Provider{Monitor: true}
	e.Configure(cfg, nil)
	return e, h, sender
}

func statusAccount(t *testing.T, e *Engine, pin string) AccountStatus {
	t.Helper()
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == pin {
			return a
		}
	}
	t.Fatalf("no account %s", pin)
	return AccountStatus{}
}

func statusTarget(e *Engine, key string) (TargetView, bool) {
	e.refreshTargets(e.config())
	for _, v := range e.Status().Targets {
		if v.Key == key {
			return v, true
		}
	}
	return TargetView{}, false
}

// signInLapsed is Magpie's card of a Claude account whose sign-in Anthropic
// refused: only an error, no reading.
func signInLapsed() host.KeptQuota {
	return host.KeptQuota{Pin: "3", Plan: "max", Unreadable: true, SignInRequired: true,
		Reason: "Claude Code could not authenticate this account; sign in again in magpie"}
}

// A card with only an error removes the windows and keeps the account in
// its group, with the group's key and label, and its ignition target,
// held. The history keeps the group's label, and the readings return to
// it.
func TestUnreadAccountKeepsItsGroup(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(5*time.Hour), 40))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.flushSamples(c.t, true)
	before := statusAccount(t, e, "3")
	if len(before.Groups) != 1 || before.Groups[0].Key != claudeMain {
		t.Fatalf("groups %+v", before.Groups)
	}
	label := before.Groups[0].Label

	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "Claude Code's /usage is temporarily unavailable"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	a := statusAccount(t, e, "3")
	if len(a.Groups) != 1 || a.Groups[0].Key != claudeMain || a.Groups[0].Label != label || a.Groups[0].SourceLabel != "Claude" ||
		!a.Groups[0].Unread || len(a.Groups[0].Windows) != 0 {
		t.Fatalf("groups %+v", a.Groups)
	}
	if a.Unread != unreadFailed || a.UnreadReason != "Claude Code's /usage is temporarily unavailable" || a.CredentialProblem != "" {
		t.Fatalf("account %+v", a)
	}
	// An error of the moment is no credential problem.
	if len(eventsOf(e, "credential_invalid")) != 0 {
		t.Fatal("credential problem for a temporary error")
	}
	target, ok := statusTarget(e, claudeMain)
	if !ok || target.Held != heldUnread || target.Unread != unreadFailed || !target.NextDue.IsZero() {
		t.Fatalf("target %+v, %v", target, ok)
	}
	c.t = time.Date(2026, 12, 1, 17, 0, 0, 0, shanghai)
	e.pollKept(ctx)
	e.performDue(ctx, e.config())
	if len(h.executed) != 0 {
		t.Fatalf("ignited %+v", h.executed)
	}
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == claudeMain && (s.Label != label || s.SourceLabel != "Claude" || s.Provider != "claude" || s.AuthIndex != "3") {
			t.Fatalf("series %+v", s)
		}
	}

	// A reading ends it: the account has its windows again, and is
	// ignited at the next slot, not at once.
	c.t = time.Date(2026, 12, 1, 17, 25, 0, 0, shanghai)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, time.Time{}, 100)}
	e.pollKept(ctx)
	a = statusAccount(t, e, "3")
	if a.Unread != "" || len(a.Groups) != 1 || a.Groups[0].Unread || len(a.Groups[0].Windows) != 2 {
		t.Fatalf("after a reading: %+v", a)
	}
	e.performDue(ctx, e.config())
	if len(h.executed) != 0 {
		t.Fatalf("ignited between slots %+v", h.executed)
	}
	if target, _ := statusTarget(e, claudeMain); target.Held != "" || target.Unread != "" ||
		!target.NextDue.Equal(time.Date(2026, 12, 1, 22, 0, 0, 0, shanghai).UTC()) {
		t.Fatalf("target %+v", target)
	}
}

// Started while Magpie cannot read the account, Lamplighter makes its
// groups: the main group always, the others when state.json has them,
// whatever groups the card's earlier reading holds.
func TestUnreadAccountGroupsAfterARestart(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	dir := t.TempDir()
	fable := claudeCard("3", c.t, c.t.Add(5*time.Hour), 40)
	fable.Groups = append(fable.Groups, quota.RawGroup{Key: providers.FableGroupKey, SourceLabel: "Fable", Windows: []quota.Window{
		{ID: quota.WindowFable, Label: quota.LabelFable, Remaining: 70, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays}}})
	e, _, _ := keptClaudeEngineIn(t, c, dir, fable)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	label := statusAccount(t, e, "3").Groups[0].Label
	e.saveState()

	keys := func(e *Engine) []string {
		var out []string
		for _, g := range statusAccount(t, e, "3").Groups {
			if !g.Unread || len(g.Windows) != 0 {
				t.Fatalf("group %+v", g)
			}
			out = append(out, g.Key+"|"+g.SourceLabel)
		}
		return out
	}
	e2, _, _ := keptClaudeEngineIn(t, c, dir, signInLapsed())
	e2.poll(ctx, e2.config(), c.t, "", false)
	if got := strings.Join(keys(e2), ","); got != claudeMain+"|Claude,claude:3:"+providers.FableGroupKey+"|Fable" {
		t.Fatalf("groups %s", got)
	}
	if statusAccount(t, e2, "3").Groups[0].Label != label {
		t.Fatal("label")
	}
	if target, ok := statusTarget(e2, claudeMain); !ok || target.Held != heldUnread || target.Unread != unreadSignIn {
		t.Fatalf("target %+v, %v", target, ok)
	}
	if _, ok := statusTarget(e2, "claude:3:"+providers.FableGroupKey); ok {
		t.Fatal("a group without a 5-hour window is no target")
	}

	// Without state.json, only the main group.
	e3, _, _ := keptClaudeEngineIn(t, c, t.TempDir(), signInLapsed())
	e3.poll(ctx, e3.config(), c.t, "", false)
	if got := strings.Join(keys(e3), ","); got != claudeMain+"|Claude" {
		t.Fatalf("groups %s", got)
	}

	// A card with an earlier reading and an error: the same groups,
	// without its windows.
	old := claudeCard("3", c.t.Add(-time.Hour), c.t.Add(time.Hour), 40)
	old.Unreadable, old.Reason = true, "Claude Code's /usage is temporarily unavailable"
	e4, h4, _ := keptClaudeEngineIn(t, c, t.TempDir(), old)
	e4.poll(ctx, e4.config(), c.t, "", false)
	if got := strings.Join(keys(e4), ","); got != claudeMain+"|Claude" {
		t.Fatalf("groups %s", got)
	}
	// Its reading returns, and the groups have their windows.
	h4.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(time.Hour), 30)}
	e4.pollKept(ctx)
	if w := statusWindow(e4, "3", quota.WindowFiveHour); w.Remaining != 30 || statusAccount(t, e4, "3").Groups[0].Unread {
		t.Fatalf("window %+v", w)
	}
}

// Magpie's word that the account has to be signed in again is a credential
// problem: an event and a notification, credential_invalid in list_quotas,
// and the account stays in its pool there. A reading after the new sign-in
// ends it.
func TestSignInRequiredIsACredentialProblem(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(5*time.Hour), 40))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.flushSamples(c.t, true)

	h.kept = []host.KeptQuota{signInLapsed()}
	c.add(time.Minute)
	e.pollKept(ctx)
	invalid := eventsOf(e, "credential_invalid")
	if len(invalid) != 1 || invalid[0].Params["reason"] != failure.ReasonAuth || invalid[0].Params["source"] != sourceQuery ||
		invalid[0].Group != claudeMain || !strings.Contains(invalid[0].Params["summary"], "sign in again in magpie") {
		t.Fatalf("events %+v", invalid)
	}
	if got := messagesOf(sender, notify.KindCredential); len(got) != 1 {
		t.Fatalf("notifications %+v", sender.sent)
	}
	a := statusAccount(t, e, "3")
	if a.CredentialProblem != failure.ReasonAuth || a.Unread != unreadSignIn {
		t.Fatalf("account %+v", a)
	}
	// Again: no second event or notification.
	c.add(time.Minute)
	e.pollKept(ctx)
	e.poll(ctx, e.config(), c.t, "", false)
	if len(eventsOf(e, "credential_invalid")) != 1 || len(messagesOf(sender, notify.KindCredential)) != 1 {
		t.Fatal("the problem was reported again")
	}

	e.running, e.lastPoll = true, c.t
	b := NewMCPBackend(e)
	out, err := b.CallTool(ctx, "list_quotas", map[string]string{"provider": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	var list struct {
		Groups []struct {
			Provider string                       `json:"provider"`
			Group    string                       `json:"group"`
			Accounts []map[string]json.RawMessage `json:"accounts"`
			Totals   []json.RawMessage            `json:"totals"`
		} `json:"groups"`
		Without []json.RawMessage `json:"accounts_without_windows"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Groups) != 1 || list.Groups[0].Provider != "claude" || list.Groups[0].Group != "Claude" || len(list.Groups[0].Accounts) != 1 ||
		len(list.Groups[0].Totals) != 0 || len(list.Without) != 0 {
		t.Fatalf("list %s", raw)
	}
	account := list.Groups[0].Accounts[0]
	if string(account["credential_invalid"]) != "true" || string(account["quota_unreadable"]) != "true" || string(account["windows"]) != "[]" ||
		!strings.Contains(string(account["unreadable_reason"]), "sign in again in magpie") {
		t.Fatalf("account %s", raw)
	}
	history, err := b.CallTool(ctx, "get_quota_history", map[string]string{"provider": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(history); strings.Contains(string(raw), "retired quota pool") || !strings.Contains(string(raw), `"group":"Claude"`) {
		t.Fatalf("history %s", raw)
	}
	events, err := b.CallTool(ctx, "get_quota_events", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(events); !strings.Contains(string(raw), `"kind":"credential_invalid"`) || !strings.Contains(string(raw), `"group":"Claude"`) {
		t.Fatalf("events %s", raw)
	}

	// Signed in again: Magpie's new reading ends the problem.
	c.add(time.Hour)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(4*time.Hour), 90)}
	e.poll(ctx, e.config(), c.t, "", false)
	if a := statusAccount(t, e, "3"); a.CredentialProblem != "" || a.Unread != "" {
		t.Fatalf("account %+v", a)
	}
	if len(eventsOf(e, "credential_restored")) != 1 || len(messagesOf(sender, notify.KindCredentialOK)) != 1 {
		t.Fatalf("restored events %+v, notifications %+v", eventsOf(e, "credential_restored"), sender.sent)
	}
	if st := e.state.Credentials["3"]; st != nil && st.Reason != "" {
		t.Fatalf("credential state %+v", st)
	}
}

// The groups an unread account gets after a restart follow the rule
// whatever the card's earlier reading holds: the main group and its
// ignition target even when the card has only the Opus window; no group
// the card has that state.json never had; and the groups state.json has
// that the card lacks.
func TestRestartGroupsIgnoreTheCardsReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	ctx := context.Background()
	opus := func(at time.Time) quota.RawGroup {
		return quota.RawGroup{Key: "claude:seven-day-opus", SourceLabel: "Claude", Windows: []quota.Window{
			{ID: "seven-day-opus", Label: "7 Day Opus", Remaining: 60, Reset: at.Add(48 * time.Hour), Period: quota.SevenDays}}}
	}
	keys := func(e *Engine) string {
		var out []string
		for _, g := range statusAccount(t, e, "3").Groups {
			if !g.Unread || len(g.Windows) != 0 {
				t.Fatalf("group %+v", g)
			}
			out = append(out, strings.TrimPrefix(g.Key, "claude:3:"))
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}

	// A card with only the Opus window, on a new data directory.
	onlyOpus := host.KeptQuota{Pin: "3", ReadAt: c.t.Add(-time.Hour), Unreadable: true, Reason: "Claude Code's /usage failed",
		Groups: []quota.RawGroup{opus(c.t)}}
	e, _, _ := keptClaudeEngineIn(t, c, t.TempDir(), onlyOpus)
	e.poll(ctx, e.config(), c.t, "", false)
	if got := keys(e); got != "claude:main" {
		t.Fatalf("groups %s", got)
	}
	if _, ok := statusTarget(e, claudeMain); !ok {
		t.Fatal("no ignition target")
	}

	// state.json has the main and Sonnet groups; the card has the main
	// and Opus groups.
	dir := t.TempDir()
	good := claudeCard("3", c.t, c.t.Add(5*time.Hour), 40)
	good.Groups = append(good.Groups, quota.RawGroup{Key: "claude:seven-day-sonnet", SourceLabel: "Claude", Windows: []quota.Window{
		{ID: "seven-day-sonnet", Label: "7 Day Sonnet", Remaining: 80, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays}}})
	e, _, _ = keptClaudeEngineIn(t, c, dir, good)
	e.poll(ctx, e.config(), c.t, "", false)
	e.saveState()
	card := claudeCard("3", c.t.Add(-time.Hour), c.t.Add(4*time.Hour), 40)
	card.Groups = append(card.Groups, opus(c.t))
	card.Unreadable, card.Reason = true, "Claude Code's /usage failed"
	e, _, _ = keptClaudeEngineIn(t, c, dir, card)
	e.poll(ctx, e.config(), c.t, "", false)
	if got := keys(e); got != "claude:main,claude:seven-day-sonnet" {
		t.Fatalf("groups %s", got)
	}
}

// A card that says the account has to be signed in again, with an earlier
// reading, is handled as one with only the error, running or after a
// restart: the windows go, the groups stay unread with the sign-in, and
// nothing of the account counts in list_quotas' totals.
func TestSignInCardWithWindowsDropsThem(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	ctx := context.Background()
	dir := t.TempDir()
	e, h, sender := keptClaudeEngineIn(t, c, dir, claudeCard("3", c.t, c.t.Add(5*time.Hour), 40))
	e.poll(ctx, e.config(), c.t, "", false)
	e.saveState()

	lapsed := claudeCard("3", c.t, c.t.Add(5*time.Hour), 40)
	lapsed.Unreadable, lapsed.SignInRequired = true, true
	lapsed.Reason = signInLapsed().Reason
	h.kept = []host.KeptQuota{lapsed}
	c.add(time.Minute)
	e.pollKept(ctx)
	check := func(e *Engine) {
		t.Helper()
		a := statusAccount(t, e, "3")
		if a.Unread != unreadSignIn || a.CredentialProblem != failure.ReasonAuth {
			t.Fatalf("account %+v", a)
		}
		for _, g := range a.Groups {
			if !g.Unread || len(g.Windows) != 0 {
				t.Fatalf("group %+v", g)
			}
		}
		if target, ok := statusTarget(e, claudeMain); !ok || target.Unread != unreadSignIn {
			t.Fatalf("target %+v", target)
		}
		e.running, e.lastPoll = true, c.t
		out, err := NewMCPBackend(e).CallTool(ctx, "list_quotas", map[string]string{"provider": "claude"})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(out)
		if !strings.Contains(string(raw), `"totals":[]`) || strings.Contains(string(raw), `"remaining"`) {
			t.Fatalf("list %s", raw)
		}
	}
	check(e)
	if len(messagesOf(sender, notify.KindCredential)) != 1 {
		t.Fatalf("notifications %+v", sender.sent)
	}
	e.saveState()
	e2, _, _ := keptClaudeEngineIn(t, c, dir, lapsed)
	e2.poll(ctx, e2.config(), c.t, "", false)
	check(e2)
}

// A sign-in Magpie reads again ends the problem at the next reading of
// Magpie's kept quotas, as a full poll does: credential_restored with its
// notification, and a later lapse is a new problem, reported again.
func TestKeptReadingEndsTheSignInProblem(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(5*time.Hour), 40))
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	h.kept = []host.KeptQuota{signInLapsed()}
	c.add(time.Minute)
	e.pollKept(ctx)

	c.add(time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", c.t, c.t.Add(4*time.Hour), 90)}
	e.pollKept(ctx)
	if a := statusAccount(t, e, "3"); a.CredentialProblem != "" {
		t.Fatalf("account %+v", a)
	}
	if len(eventsOf(e, "credential_restored")) != 1 || len(messagesOf(sender, notify.KindCredentialOK)) != 1 {
		t.Fatalf("restored events %+v, notifications %+v", eventsOf(e, "credential_restored"), sender.sent)
	}

	c.add(time.Minute)
	h.kept = []host.KeptQuota{signInLapsed()}
	e.pollKept(ctx)
	if len(eventsOf(e, "credential_invalid")) != 2 || len(messagesOf(sender, notify.KindCredential)) != 2 {
		t.Fatalf("the second lapse: events %+v, notifications %+v", eventsOf(e, "credential_invalid"), sender.sent)
	}
}

// The confirmation of a manual ignition reads Magpie's card untracked: a
// card that says the account has to be signed in again, or that Magpie
// cannot read the account, changes nothing there: no credential state,
// notification, read trouble, unread group, removed window or account
// error, and automatic ignition goes on. The next tracked reading reports
// it.
func TestManualConfirmationLeavesTheCredential(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, sender := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(-time.Minute), 100))
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		h.kept = []host.KeptQuota{signInLapsed()}
		return host.ModelResponse{StatusCode: 200}, nil
	}
	_ = e.igniteTarget(ctx, cfg, claudeTarget(t, e), true)
	if len(h.executed) != 1 {
		t.Fatalf("executed %+v", h.executed)
	}
	if len(eventsOf(e, "credential_invalid")) != 0 || len(messagesOf(sender, notify.KindCredential)) != 0 {
		t.Fatalf("events %+v, notifications %+v", eventsOf(e, "credential_invalid"), sender.sent)
	}
	if st := e.state.Credentials["3"]; st != nil && st.Reason != "" {
		t.Fatalf("credential state %+v", st)
	}
	if e.credentialBlocked("3") {
		t.Fatal("automatic ignition paused")
	}
	if trouble := e.keptTroubleOf("3"); trouble != "" || claudeHeld(t, e) != "" || claudeError(e) != "" {
		t.Fatalf("trouble %q, held %q, error %q", trouble, claudeHeld(t, e), claudeError(e))
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.ID == "" {
		t.Fatal("the confirmation removed the window")
	}
	if u, _ := e.unreadOfLocked("3"); u != "" {
		t.Fatalf("unread %q", u)
	}
	e.pollKept(ctx)
	if len(eventsOf(e, "credential_invalid")) != 1 {
		t.Fatal("the tracked reading did not report the problem")
	}
}

// A new reading the confirmation of a manual ignition takes, while the
// account has the credential problem of a lapsed sign-in, counts as a
// tracked one would: it ends the unread state and lets automatic ignition
// try again (noteKeptReading), though the ignition itself is not
// confirmed. The same card, read again, is skipped, and the state stays.
func TestManualConfirmationTakesANewReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	e, h, _ := newKeptClaudeEngine(t, c, signInLapsed())
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if !e.credentialBlocked("3") || claudeHeld(t, e) != heldUnread {
		t.Fatalf("credential %+v, held %q", e.state.Credentials["3"], claudeHeld(t, e))
	}
	c.add(time.Minute)
	// Read a second before the request: no confirmation of it.
	good := claudeCard("3", c.t.Add(-time.Second), c.t.Add(2*time.Hour), 70)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		h.kept = []host.KeptQuota{good}
		return host.ModelResponse{StatusCode: 200}, nil
	}
	if err := e.igniteTarget(ctx, cfg, claudeTarget(t, e), true); !errors.Is(err, ignite.ErrNotConfirmed) {
		t.Fatalf("err = %v", err)
	}
	check := func(when string) {
		t.Helper()
		if e.credentialBlocked("3") || claudeHeld(t, e) != "" {
			t.Fatalf("%s: credential %+v, held %q", when, e.state.Credentials["3"], claudeHeld(t, e))
		}
		if u, _ := e.unreadOfLocked("3"); u != "" || statusWindow(e, "3", quota.WindowFiveHour).Remaining != 70 {
			t.Fatalf("%s: unread %q, window %+v", when, u, statusWindow(e, "3", quota.WindowFiveHour))
		}
	}
	check("after the confirmation")
	e.pollKept(ctx)
	check("after the same card again")
}

// The history of an account Magpie cannot read, with no sample in the
// range: each window of its kept groups still has a series, of the kind
// and label its ID tells (Opus a 7-day window of its own), whose only
// point is the sample before the range within a day, or none. The MCP
// tools' window=7d keeps the Opus samples of the group without windows.
func TestUnreadGroupsKeepTheirHistorySeries(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	card := claudeCard("3", c.t, c.t.Add(5*time.Hour), 40)
	card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:seven-day-opus", SourceLabel: "Claude", Windows: []quota.Window{
		{ID: "seven-day-opus", Label: "7 Day Opus", Remaining: 60, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays}}})
	e, h, _ := newKeptClaudeEngine(t, c, card)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.flushSamples(c.t, true)
	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "Claude Code's /usage failed"}}
	c.add(time.Minute)
	e.pollKept(ctx)

	opus := "claude:3:claude:seven-day-opus"
	// The Claude account's series; the readable accounts have theirs too.
	describe := func(resp HistoryResponse) map[string]string {
		out := map[string]string{}
		for _, s := range resp.Series {
			if s.Provider != "claude" {
				continue
			}
			out[s.Group+"|"+s.Window] = s.Kind + "|" + s.WindowLabel + "|" + s.SourceLabel + "|" + strconv.Itoa(len(s.Points))
		}
		return out
	}
	// 10 hours later, the samples are before the 6-hour range: lead points.
	c.add(10 * time.Hour)
	resp, err := e.History(6*time.Hour, "7d")
	if err != nil {
		t.Fatal(err)
	}
	if got := describe(resp); len(got) != 2 || got[claudeMain+"|seven-day"] != "7d|7d|Claude|1" || got[opus+"|seven-day-opus"] != "7d|7 Day Opus|Claude|1" {
		t.Fatalf("7d series %v", got)
	}
	if resp, _ = e.History(6*time.Hour, "5h"); describe(resp)[claudeMain+"|five-hour"] != "5h|5h|Claude|1" || len(describe(resp)) != 1 {
		t.Fatalf("5h series %v", describe(resp))
	}
	// Two days later, older than the lead: series without points.
	c.add(38 * time.Hour)
	resp, _ = e.History(6*time.Hour, "7d")
	if got := describe(resp); len(got) != 2 || got[opus+"|seven-day-opus"] != "7d|7 Day Opus|Claude|0" {
		t.Fatalf("7d series %v", got)
	}
	raw, _ := json.Marshal(resp.Series)
	if strings.Contains(string(raw), `"points":null`) {
		t.Fatalf("series %s", raw)
	}

	// The MCP tools' 7-day history has the Opus window.
	e.running, e.lastPoll = true, c.t
	out, err := NewMCPBackend(e).CallTool(ctx, "get_quota_history", map[string]string{"provider": "claude", "window": "7d", "range": "4d"})
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(out); !strings.Contains(string(raw), "seven-day-opus") {
		t.Fatalf("history %s", raw)
	}
}

// list_quotas lists an account once in a quota pool that several of its
// groups share, such as Claude's main, Opus and Sonnet groups: one entry
// with all their windows, the main group's next ignition, and, while
// Magpie cannot read the account, one entry without windows.
func TestListQuotasListsAnAccountOncePerPool(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	card := claudeCard("3", c.t, c.t.Add(5*time.Hour), 40)
	for _, id := range []string{"seven-day-opus", "seven-day-sonnet"} {
		card.Groups = append(card.Groups, quota.RawGroup{Key: "claude:" + id, SourceLabel: "Claude", Windows: []quota.Window{
			{ID: id, Label: providers.WindowLabel(id), Remaining: 60, Reset: c.t.Add(48 * time.Hour), Period: quota.SevenDays}}})
	}
	e, h, _ := newKeptClaudeEngine(t, c, card)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	e.refreshTargets(e.config())
	list := func() []map[string]json.RawMessage {
		t.Helper()
		e.running, e.lastPoll = true, c.t
		out, err := NewMCPBackend(e).CallTool(ctx, "list_quotas", map[string]string{"provider": "claude"})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(out)
		var l struct {
			Groups []struct {
				Group    string                       `json:"group"`
				Accounts []map[string]json.RawMessage `json:"accounts"`
			} `json:"groups"`
		}
		if err := json.Unmarshal(raw, &l); err != nil || len(l.Groups) != 1 || l.Groups[0].Group != "Claude" {
			t.Fatalf("list %s", raw)
		}
		return l.Groups[0].Accounts
	}
	accounts := list()
	if len(accounts) != 1 {
		t.Fatalf("accounts %v", accounts)
	}
	var windows []struct {
		ID string `json:"id"`
	}
	json.Unmarshal(accounts[0]["windows"], &windows)
	if len(windows) != 4 || string(accounts[0]["next_ignition"]) == "null" {
		t.Fatalf("account %v", accounts[0])
	}

	h.kept = []host.KeptQuota{{Pin: "3", Unreadable: true, Reason: "Claude Code's /usage failed"}}
	c.add(time.Minute)
	e.pollKept(ctx)
	if accounts = list(); len(accounts) != 1 || string(accounts[0]["windows"]) != "[]" || string(accounts[0]["quota_unreadable"]) != "true" {
		t.Fatalf("accounts %v", accounts)
	}
}
