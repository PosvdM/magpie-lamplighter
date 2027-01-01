package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func TestNextIgnitionReflectsWindowsDuringPoll(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	card := claudeCard("3", c.t, c.t.Add(time.Hour), 70)
	e, h, _ := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	e.refreshTargets(e.config())
	key := claudeTarget(t, e).group.Key
	for _, remaining := range []float64{50, 0, 40} {
		c.add(time.Minute)
		card.ReadAt = c.t
		card.Groups[0].Windows[1].Remaining = remaining
		setKept(h, card)
		e.pollKept(ctx)
		// 还没等到本轮结束的 refreshTargets。
		found := false
		for _, view := range e.Status().Targets {
			if view.Key == key {
				found = true
				if view.NextDue.IsZero() != (remaining == 0) || (view.BlockedWindow != "") != (remaining == 0) {
					t.Fatalf("weekly=%v, target=%+v", remaining, view)
				}
			}
		}
		if !found {
			t.Fatal("missing Claude target")
		}
		out, err := NewMCPBackend(e).list(map[string]string{"provider": "claude"})
		text, _ := json.Marshal(out)
		if err != nil || strings.Contains(string(text), `"next_ignition":null`) != (remaining == 0) {
			t.Fatalf("weekly=%v, list=%s, err=%v", remaining, text, err)
		}
	}
}

func TestNewerKeptCardClearsOnlyOlderCardError(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	card := claudeCard("3", c.t, c.t.Add(time.Hour), 70)
	e, h, _ := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	card.ReadAt = c.t.Add(-time.Minute)
	setKept(h, card)
	e.poll(ctx, e.config(), c.t, "3", true)
	if e.pollErrs["3"] != errOlderKeptCard.Error() {
		t.Fatalf("missing older card error: %v", e.pollErrs)
	}
	e.pollKept(ctx)
	if e.pollErrs["3"] == "" {
		t.Fatal("older card cleared error")
	}
	c.add(time.Minute)
	card.ReadAt = c.t
	setKept(h, card)
	e.pollKept(ctx)
	if e.pollErrs["3"] != "" {
		t.Fatalf("stale error: %v", e.pollErrs)
	}
	e.pollErrs["3"] = "other failure"
	e.pollKept(ctx)
	if e.pollErrs["3"] != "other failure" {
		t.Fatal("lost unrelated error")
	}
}

type unavailableKeptHost struct{ *fakeHost }

func (*unavailableKeptHost) KeptQuotas(context.Context) ([]host.KeptQuota, error) {
	return nil, context.DeadlineExceeded
}

func TestKeptTransportErrorPreservesIgnitionDecision(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	e, h, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(time.Hour), 70))
	e.poll(ctx, e.config(), c.t, "", false)
	e.host = &unavailableKeptHost{h}
	for _, trouble := range []string{"", errNoKeptCard.Error()} {
		e.setKeptTrouble("3", keptSaid{trouble: trouble})
		e.pollKept(ctx)
		err := e.refreshCred(ctx, e.config(), e.creds["3"])
		if !errors.Is(err, context.DeadlineExceeded) || (claudeHeld(t, e) == heldUnread) != (trouble != "") {
			t.Fatalf("trouble=%q, error=%v, held=%q", trouble, err, claudeHeld(t, e))
		}
	}
}

func TestSkippedSnapshotBelongsToRefreshCommand(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	h, e := agyHost(t, c)
	e.running = true
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	b := NewMCPBackend(e)
	done := make(chan any, 1)
	go func() { out, _ := b.refresh(ctx, nil); done <- out }()
	var cmd command
	select {
	case cmd = <-e.cmdCh:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// 暂存本轮回复，下一轮移除账号后才让工具读取。
	reply := cmd.reply
	cmd.reply = make(chan commandReply, 1)
	e.runCommand(ctx, cmd)
	h.auths = nil
	e.poll(ctx, e.config(), c.t, "", false)
	reply <- <-cmd.reply
	out, _ := (<-done).(map[string]any)
	if out["skipped"] == nil {
		t.Fatalf("lost skipped account: %v", out)
	}
}

func TestSuspensionRecoveryHintWithAndWithoutWindows(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	h, e := agyHost(t, c)
	e.noteCredentialProblem(context.Background(), e.creds["4"], agyGemini, failure.Diagnosis{Reason: failure.ReasonSuspended}, sourceIgnite, "fp")
	for _, windows := range []bool{false, true} {
		if windows {
			setKept(h, agyCard(c.t, 55))
			e.pollKept(context.Background())
		}
		out, err := NewMCPBackend(e).list(nil)
		text, _ := json.Marshal(out)
		if err != nil || !strings.Contains(string(text), `"account_suspended":true`) || !strings.Contains(string(text), `"suspension_note"`) || !e.credentialBlocked("4") || len(h.executed) != 0 {
			t.Fatalf("suspension: %v %s", err, text)
		}
	}
	e.noteFingerprint(e.creds["4"], "new-sign-in")
	e.refreshTargets(e.config())
	text := mcpText(t, e, "list_quotas", nil)
	if !strings.Contains(text, `"account_suspended":true`) || !strings.Contains(text, "no longer blocks scheduled ignition") || strings.Contains(text, "manual ignition") {
		t.Fatalf("changed sign-in: %s", text)
	}
}

func TestQueryRejectionsDoNotCarryAcrossUnconfirmedCredentials(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	e, _ := newTestEngine(t, standardHost(c), c)
	cred := &Cred{AuthIndex: "1", Provider: "codex"}
	rejected := &quota.HTTPError{Status: 401}
	for _, blocked := range []bool{false, true} {
		e.state = store.NewState()
		if blocked {
			e.noteCredentialProblem(ctx, cred, "", failure.Diagnosis{Reason: failure.ReasonAuth}, sourceIgnite, "A")
		}
		e.noteFingerprint(cred, "B")
		e.noteQueryFailure(ctx, cred, "B", rejected)
		c.add(queryProblemAge)
		e.noteQueryFailure(ctx, cred, "B", rejected)
		raw, _ := json.Marshal(e.state)
		e.state = store.NewState()
		if err := json.Unmarshal(raw, e.state); err != nil {
			t.Fatal(err)
		}
		e.noteFingerprint(cred, "C")
		e.noteQueryFailure(ctx, cred, "C", rejected)
		if st := e.state.Credentials["1"]; st == nil || st.QueryCount != 1 || st.QuerySince != c.t.Unix() || e.credentialBlocked("1") {
			t.Errorf("previously blocked=%v: %+v", blocked, st)
		}
	}
}

func TestKeptAlertsSaveOnlyChanges(t *testing.T) {
	c := &clock{t: round3At(13, 0, 0, 0)}
	ctx := context.Background()
	e, _, _ := newKeptClaudeEngine(t, c, claudeCard("3", c.t, c.t.Add(time.Hour+2*time.Minute), 70))
	e.alerts.Cfg.ResetReminder = config.WindowModes{FiveHour: config.ReminderAll}
	e.poll(ctx, e.config(), c.t, "", false)
	e.saveState()
	for i, want := range []bool{false, false, true, false} {
		if i > 0 {
			c.add(time.Minute)
		}
		e.pollKept(ctx)
		if e.dirty != want {
			t.Errorf("minute %d: dirty=%t, want %t", i, e.dirty, want)
		}
		e.saveState()
	}
}
