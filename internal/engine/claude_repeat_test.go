package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

func TestClaudeRepeatedReading(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(13, 0, 0, 0)}
	at := round3At(12, 59, 16, 487712029)
	card := claudeCard("3", at, c.t.Add(time.Hour), 99)
	card.Plan = "team"
	e, h, _ := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	before := claudeRecords(t, e)
	// The two timestamps of one Claude response can straddle a millisecond.
	// Each comparison must use the original time, not the previous echo.
	for _, delta := range []time.Duration{80 * time.Nanosecond, 40 * time.Nanosecond, time.Millisecond, time.Millisecond + time.Nanosecond} {
		card.ReadAt = at.Add(-delta)
		setKept(h, card)
		c.add(5 * time.Minute)
		e.poll(ctx, e.config(), c.t, "", false)
		want := ""
		if delta > time.Millisecond {
			want = errOlderKeptCard.Error()
		}
		if got := claudeError(e); got != want {
			t.Errorf("%s earlier: got %q, want %q", delta, got, want)
		}
		if w := statusWindow(e, "3", quota.WindowFiveHour); !w.ReadAt.Equal(at) || w.Remaining != 99 {
			t.Fatalf("%s earlier: %+v", delta, w)
		}
	}
	card.ReadAt = at.Add(-80 * time.Nanosecond)
	setKept(h, card)
	e.pollKept(ctx)
	if got := claudeError(e); got != "" {
		t.Errorf("passive repeat: %q", got)
	}
	e.pollErrs["3"] = "other failure"
	e.pollKept(ctx)
	if got := claudeError(e); got != "other failure" {
		t.Errorf("lost unrelated error: %q", got)
	}
	if got := claudeRecords(t, e); got != before {
		t.Errorf("history records: got %d, want %d", got, before)
	}
	// The next real reading still applies even if it follows by only 1 ns.
	card.ReadAt = at.Add(time.Nanosecond)
	card.Groups[0].Windows[0].Remaining = 95
	setKept(h, card)
	e.pollKept(ctx)
	if w := statusWindow(e, "3", quota.WindowFiveHour); !w.ReadAt.Equal(card.ReadAt) || w.Remaining != 95 {
		t.Fatalf("new reading: %+v", w)
	}
}

func TestClaudeRepeatAfterReset(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(13, 0, 0, 0)}
	at, reset := c.t.Add(-time.Minute), c.t.Add(30*time.Minute)
	card := claudeCard("3", at, reset, 90)
	e, h, _ := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	elapsed := claudeCard("3", at, time.Time{}, 100)
	elapsed.ReadAt = at.Add(-80 * time.Nanosecond)
	poll := func(since time.Time, want string) {
		t.Helper()
		elapsed.Groups[0].Windows[0].Elapsed = since
		setKept(h, elapsed)
		e.poll(ctx, e.config(), c.t, "", false)
		if got := claudeError(e); got != want {
			t.Fatalf("now %s, notReadSince %s: got %q, want %q", c.t, since, got, want)
		}
	}
	poll(reset, errOlderKeptCard.Error()) // The reset is still in the future.
	c.add(35 * time.Minute)
	poll(reset, "")
	if w := statusWindow(e, "3", quota.WindowFiveHour); !w.ReadAt.Equal(at) || w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("renewed window: %+v", w)
	}
	poll(time.Time{}, errOlderKeptCard.Error())
	poll(reset.Add(-time.Second), errOlderKeptCard.Error())
	elapsed.Groups[0].Windows[1].Remaining++
	poll(reset, errOlderKeptCard.Error())
}

func TestClaudeRepeatRequiresIdenticalContent(t *testing.T) {
	for name, change := range map[string]func(*host.KeptQuota){
		"plan":           func(k *host.KeptQuota) { k.Plan = "max" },
		"remaining":      func(k *host.KeptQuota) { k.Groups[0].Windows[1].Remaining++ },
		"reset":          func(k *host.KeptQuota) { k.Groups[0].Windows[0].Reset = time.Time{} },
		"missing window": func(k *host.KeptQuota) { k.Groups[0].Windows = k.Groups[0].Windows[:1] },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			c := &clock{t: round3At(13, 0, 0, 0)}
			card := claudeCard("3", c.t, c.t.Add(time.Hour), 90)
			e, h, _ := newKeptClaudeEngine(t, c, card)
			e.poll(ctx, e.config(), c.t, "", false)
			// A host can reuse the slices it returned last time.
			card.ReadAt = c.t.Add(-time.Nanosecond)
			change(&card)
			setKept(h, card)
			if err := e.queryCred(ctx, e.config(), e.creds["3"], true); err != errOlderKeptCard {
				t.Fatalf("changed card: %v", err)
			}
		})
	}
}

func TestClaudeRepeatIsNotARefreshOrSignIn(t *testing.T) {
	ctx := context.Background()
	at := round3At(11, 56, 0, 0)
	card := claudeCard("3", at, round3At(13, 0, 0, 0), 40)
	c := &clock{t: round3At(12, 0, 0, 0)}
	e, _, _ := newKeptClaudeEngine(t, c, card)
	e.poll(ctx, e.config(), c.t, "", false)
	card.ReadAt = at.Add(-40 * time.Nanosecond)
	for _, r := range []refreshResult{
		{cards: true, answered: true, card: card},
		{kept: []host.KeptQuota{card}},
	} {
		err := e.settleRefresh(ctx, e.creds["3"], at, r)
		var failure *refreshFailure
		if !errors.As(err, &failure) || !failure.stale || strings.Contains(err.Error(), errOlderKeptCard.Error()) {
			t.Fatalf("refresh: %v", err)
		}
	}
	e, h, _ := signedOutClaude(t, at)
	setKept(h, card)
	e.pollKept(ctx)
	if err := e.queryCred(ctx, e.config(), e.creds["3"], true); err == nil {
		t.Fatal("repeat hid a sign-in error")
	}
	stillSignedOut(t, e, "repeat")

	// A manual confirmation can clear keptTrouble but not the credential
	// problem. A repeat must not call noteCredentialOK through either path.
	card.ReadAt = at
	setKept(h, card)
	if err := e.queryCred(ctx, e.config(), e.creds["3"], false); err != nil || e.keptTroubleOf("3") != "" || e.credentialProblem("3") == "" {
		t.Fatal("expected only the credential problem after manual confirmation")
	}
	card.ReadAt = at.Add(-40 * time.Nanosecond)
	setKept(h, card)
	e.pollKept(ctx)
	e.poll(ctx, e.config(), e.now(), "", false)
	if e.credentialProblem("3") == "" {
		t.Fatal("repeat cleared the credential problem")
	}
}

func TestClaudeRepeatRuleDoesNotApplyToAgy(t *testing.T) {
	ctx := context.Background()
	c := &clock{t: round3At(13, 0, 0, 0)}
	h, e := agyHost(t, c)
	card := agyCard(c.t, 90)
	setKept(h, card)
	e.pollKept(ctx)
	card.ReadAt = c.t.Add(-40 * time.Nanosecond)
	setKept(h, card)
	if err := e.queryCred(ctx, e.config(), e.creds["4"], true); err != errOlderKeptCard {
		t.Fatalf("older agy card: %v", err)
	}
}
