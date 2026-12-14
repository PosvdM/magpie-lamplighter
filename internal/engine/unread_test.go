package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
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
// groups: the main group always, the others when state.json has them, and
// from the card's groups when the card still has an earlier reading.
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

	// A card with an earlier reading and an error gives its groups,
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
