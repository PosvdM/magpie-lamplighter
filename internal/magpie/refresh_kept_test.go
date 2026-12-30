package magpie

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// RefreshKept answers the account's card of the refresh as a KeptQuota,
// as KeptQuotas would read it, so that the caller need not read the kept
// quota again.
func TestRefreshKeptAnswersTheCard(t *testing.T) {
	clock := time.Date(2026, 11, 21, 8, 0, 30, 0, time.UTC)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	refreshed := func(readAt string) string {
		return `{"object":"list","data":[
 {"provider":"codex","name":"Codex","user":"a@example.com · Team","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"5 hours","used":99}]},
 {"provider":"claude","name":"Claude Code","user":"B@example.com","readAt":"` + readAt + `","windows":[
  {"name":"5 hours","used":40,"resetsAt":"2026-11-21T12:00:00Z"},
  {"name":"7 days","used":10,"resetSecs":3600},
  {"name":"Extra usage","used":5,"lane":"extra"}]}]}`
	}
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": refreshed("2026-11-21T08:00:00Z"),
	})
	k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if k.Pin != "claude/0f0e0d0c0b0a0908" || !k.ReadAt.Equal(time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)) || len(k.Groups) != 1 || k.Groups[0].Key != "claude:main" {
		t.Fatalf("kept = %+v", k)
	}
	want := map[string]quota.Window{
		quota.WindowFiveHour: {Remaining: 60, Reset: time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)},
		quota.WindowSevenDay: {Remaining: 90, Reset: clock.Add(time.Hour)},
	}
	if len(k.Groups[0].Windows) != len(want) {
		t.Fatalf("windows = %+v", k.Groups[0].Windows)
	}
	for _, w := range k.Groups[0].Windows {
		if wanted, ok := want[w.ID]; !ok || w.Remaining != wanted.Remaining || !w.Reset.Equal(wanted.Reset) {
			t.Errorf("window %+v, want %+v", w, wanted)
		}
	}

	// A card that is no new reading comes with refresh_stale.
	clock = clock.Add(claudeRefreshGap)
	_, h = newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": refreshed("2026-11-21T07:00:00Z"),
	})
	k, found, err = h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
	var hostErr *host.Error
	if !errors.As(err, &hostErr) || hostErr.Code != codeRefreshStale || !found || !k.ReadAt.Equal(time.Date(2026, 11, 21, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("stale: %+v found=%v err=%v", k, found, err)
	}

}

// A new Codex card with no window Lamplighter reads, such as one with
// only a text row, is no refresh to apply: a format error, neither success
// nor refresh_stale. The engine would otherwise take a kept reading from
// before the refresh for the refresh's. A new Claude card without such a
// window is a reading that the account has none (keptOf), and a refresh.
func TestRefreshKeptNewCardWithoutWindows(t *testing.T) {
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": `{"object":"list","data":[{"provider":"claude","user":"b@example.com","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"Extra usage","used":100,"text":true}]}]}`,
	})
	k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
	if !found || err != nil || len(k.Groups) != 0 || k.Unreadable || k.ReadAt.IsZero() {
		t.Errorf("Claude, a text row only: %+v found=%v err=%v", k, found, err)
	}
	for _, c := range []struct{ name, accounts, pin, after string }{
		{"Codex, a text row only", claudeOn, "codex/1a2b3c4d5e6f7a8b",
			`{"object":"list","data":[{"provider":"codex","user":"a@example.com · Team","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"Allowance","used":100,"text":true}]}]}`},
	} {
		_, h := newGateway(t, map[string]string{
			"GET /v1/magpie/accounts":        c.accounts,
			"GET /v1/magpie/quotas":          cardsBefore,
			"POST /v1/magpie/quotas/refresh": c.after,
		})
		k, found, err := h.RefreshKept(context.Background(), c.pin)
		var hostErr *host.Error
		if found || !errors.Is(err, host.ErrFormat) || errors.As(err, &hostErr) {
			t.Errorf("%s: %+v found=%v err=%v", c.name, k, found, err)
		}
	}
}

// The new card of a Claude account none of whose windows has started is
// a refresh: its 5-hour window is full, with no reset. It carries the plan
// Magpie names.
func TestRefreshKeptClaudeNothingStarted(t *testing.T) {
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": `{"object":"list","data":[{"provider":"claude","user":"b@example.com","plan":"ultra","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"5 hours","used":0}]}]}`,
	})
	k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
	if err != nil || !found || k.Plan != "ultra" || len(k.Groups) != 1 || len(k.Groups[0].Windows) != 1 {
		t.Fatalf("%+v found=%v err=%v", k, found, err)
	}
	if w := k.Groups[0].Windows[0]; w.ID != quota.WindowFiveHour || w.Remaining != 100 || !w.Reset.IsZero() {
		t.Fatalf("window %+v", w)
	}
}

// A card of the refresh that is no new reading and does not convert is a
// format error, not refresh_stale: the kept quota, which the engine reads
// after a stale refresh, holds the same card.
func TestRefreshKeptStaleCardThatDoesNotConvert(t *testing.T) {
	for name, after := range map[string]string{
		"old reading":    `{"object":"list","data":[{"provider":"claude","user":"b@example.com","readAt":"2026-11-21T07:00:00Z","windows":[{"name":"5 hours","resetsAt":"2026-11-21T12:00:00Z"}]}]}`,
		"failed reading": `{"object":"list","data":[{"provider":"claude","user":"b@example.com","readAt":"2026-11-21T07:00:00Z","readError":"timeout","windows":[{"name":"7 days"}]}]}`,
	} {
		_, h := newGateway(t, map[string]string{
			"GET /v1/magpie/accounts":        claudeOn,
			"GET /v1/magpie/quotas":          cardsBefore,
			"POST /v1/magpie/quotas/refresh": after,
		})
		k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
		var hostErr *host.Error
		if found || !errors.Is(err, host.ErrFormat) || errors.As(err, &hostErr) {
			t.Errorf("%s: %+v found=%v err=%v", name, k, found, err)
		}
	}
}

// eofBody calls atEOF once its body has been read to the end.
type eofBody struct {
	io.ReadCloser
	atEOF func()
}

func (b eofBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) && b.atEOF != nil {
		b.atEOF()
	}
	return n, err
}

// A caller that ends after the readings before the refresh sends no
// refresh, and does not start the account's gap: a Claude account is
// refreshed at once by the next call.
func TestRefreshSendsNothingAfterTheCallerEnds(t *testing.T) {
	g, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": cardsAfter,
	})
	ctx, cancel := context.WithCancel(context.Background())
	old := gatewayClient
	gatewayClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp, err := gatewayTransport.RoundTrip(r)
		if err == nil && r.Method == http.MethodGet && r.URL.Path == "/v1/magpie/quotas" {
			// The kept reading arrives whole; the caller ends right after.
			resp.Body = eofBody{ReadCloser: resp.Body, atEOF: cancel}
		}
		return resp, err
	})}
	t.Cleanup(func() { gatewayClient = old })

	if err := h.RefreshQuota(ctx, "claude/0f0e0d0c0b0a0908"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	for _, r := range g.requests {
		if r.Method == http.MethodPost {
			t.Fatalf("sent %s %s after the caller ended", r.Method, r.URL)
		}
	}
	if err := h.RefreshQuota(context.Background(), "claude/0f0e0d0c0b0a0908"); err != nil {
		t.Fatalf("the next refresh: %v", err)
	}
}

// A new card of the refresh that does not convert is a format error,
// unless Magpie's kept quota, read again, holds a reading newer than the
// one before the refresh that converts: the old reading is neither a
// refresh that worked nor a stale one. The newer kept card is then the
// refresh's.
func TestRefreshKeptCardThatDoesNotConvert(t *testing.T) {
	const noUsed = `{"object":"list","data":[{"provider":"claude","user":"b@example.com","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"5 hours","resetsAt":"2026-11-21T12:00:00Z"}]}]}`
	const fresh = `{"object":"list","data":[{"provider":"claude","kind":"subscription","user":"b@example.com","readAt":"2026-11-21T08:00:00Z","windows":[{"name":"5 hours","used":40,"resetsAt":"2026-11-21T12:00:00Z"}]}]}`
	freshNoUsed := strings.Replace(noUsed, `"user"`, `"kind":"subscription","user"`, 1)
	for _, tc := range []struct {
		name   string
		reread string // the kept quota after the refresh
		found  bool
	}{
		{"old reading", cardsBefore, false},
		{"new reading", fresh, true},
		{"new reading that does not convert", freshNoUsed, false},
		{"no answer", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/magpie/accounts":
					w.Write([]byte(claudeOn))
				case "GET /v1/magpie/quotas":
					reads++
					switch {
					case reads == 1:
						w.Write([]byte(cardsBefore))
					case tc.reread == "":
						http.Error(w, "down", http.StatusBadGateway)
					default:
						w.Write([]byte(tc.reread))
					}
				case "POST /v1/magpie/quotas/refresh":
					w.Write([]byte(noUsed))
				}
			}))
			t.Cleanup(srv.Close)
			h := &Host{Addr: strings.TrimPrefix(srv.URL, "http://")}
			k, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908")
			if reads != 2 {
				t.Fatalf("read the kept quota %d times", reads)
			}
			if !tc.found {
				var hostErr *host.Error
				if found || !errors.Is(err, host.ErrFormat) || errors.As(err, &hostErr) {
					t.Fatalf("%+v found=%v err=%v", k, found, err)
				}
				return
			}
			if err != nil || !found || !k.ReadAt.Equal(time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)) || k.Groups[0].Windows[0].Remaining != 60 {
				t.Fatalf("%+v found=%v err=%v", k, found, err)
			}
		})
	}
}

// RefreshKept runs the caller's host.WithBeforeSend function right before
// it sends the refresh, after its readings before it; a refresh it refuses
// runs none.
func TestRefreshKeptTellsWhenItSends(t *testing.T) {
	g, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": cardsAfter,
	})
	var before []string
	calls := 0
	ctx := host.WithBeforeSend(context.Background(), func() error {
		calls++
		for _, r := range g.requests {
			before = append(before, r.Method+" "+r.URL.Path)
		}
		return nil
	})
	if _, found, err := h.RefreshKept(ctx, "claude/0f0e0d0c0b0a0908"); err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if calls != 1 || strings.Join(before, ",") != "GET /v1/magpie/accounts,GET /v1/magpie/quotas" {
		t.Fatalf("%d calls, requests before: %v", calls, before)
	}
	if last := g.requests[len(g.requests)-1]; last.Method != http.MethodPost {
		t.Fatalf("last request %s %s", last.Method, last.URL)
	}

	// Within the gap the refresh is refused before it is sent.
	calls = 0
	if _, _, err := h.RefreshKept(ctx, "claude/0f0e0d0c0b0a0908"); !errors.Is(err, host.ErrRefreshUnsent) || calls != 0 {
		t.Fatalf("err = %v, %d calls", err, calls)
	}
}

// A refresh whose host.WithBeforeSend function fails, or whose caller
// ends while it runs, is not sent, fails as not sent, and does not count
// against the account's gap.
func TestRefreshKeptSendsNothingWhenToldNot(t *testing.T) {
	for _, name := range []string{"error", "ended"} {
		t.Run(name, func(t *testing.T) {
			g, h := newGateway(t, map[string]string{
				"GET /v1/magpie/accounts":        claudeOn,
				"GET /v1/magpie/quotas":          cardsBefore,
				"POST /v1/magpie/quotas/refresh": cardsAfter,
			})
			caller, cancel := context.WithCancel(context.Background())
			defer cancel()
			refused := errors.New("state.json not saved")
			ctx := host.WithBeforeSend(caller, func() error {
				if name == "error" {
					return refused
				}
				cancel()
				return nil
			})
			_, _, err := h.RefreshKept(ctx, "claude/0f0e0d0c0b0a0908")
			if !errors.Is(err, host.ErrRefreshUnsent) || name == "error" && !errors.Is(err, refused) {
				t.Fatalf("err = %v", err)
			}
			for _, r := range g.requests {
				if r.Method == http.MethodPost {
					t.Fatal("the refresh was sent")
				}
			}
			if _, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908"); err != nil || !found {
				t.Fatalf("the next refresh: found=%v err=%v", found, err)
			}
		})
	}
}

// The gap of an account counts from right before the refresh is sent,
// after the caller's host.WithBeforeSend function, however long that
// takes.
func TestRefreshKeptGapCountsFromTheSend(t *testing.T) {
	clock := time.Date(2026, 11, 21, 8, 0, 30, 0, time.UTC)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": cardsAfter,
	})
	slow := host.WithBeforeSend(context.Background(), func() error {
		clock = clock.Add(20 * time.Second)
		return nil
	})
	if _, _, err := h.RefreshKept(slow, "claude/0f0e0d0c0b0a0908"); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(claudeRefreshGap - 10*time.Second)
	if _, _, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908"); !errors.Is(err, ErrRefreshLimited) {
		t.Fatalf("err = %v within the gap of the send", err)
	}
}

// A refresh without a host.WithBeforeSend function, such as of a Codex
// account, is recorded as sent when its gap is checked the second time,
// right before it is sent, as before the function was added.
func TestRefreshWithoutBeforeSendCountsFromTheCheck(t *testing.T) {
	clock := time.Date(2026, 11, 21, 8, 0, 30, 0, time.UTC)
	var times []time.Time
	// Each reading of the clock is a minute later.
	now = func() time.Time {
		clock = clock.Add(time.Minute)
		times = append(times, clock)
		return clock
	}
	t.Cleanup(func() { now = time.Now })
	_, h := newGateway(t, map[string]string{
		"GET /v1/magpie/accounts":        claudeOn,
		"GET /v1/magpie/quotas":          cardsBefore,
		"POST /v1/magpie/quotas/refresh": cardsAfter,
	})
	if _, _, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908"); err != nil {
		t.Fatal(err)
	}
	// The first reading is the first check, the second the check that
	// records the refresh.
	if len(times) < 2 || !h.refreshed["claude/0f0e0d0c0b0a0908"].Equal(times[1]) {
		t.Fatalf("recorded %v, clock read at %v", h.refreshed, times)
	}
}

// A caller with host.WithStaleAge has no refresh sent when the account's
// kept card is a reading younger than that age without an error: the call
// fails as not sent (host.ErrRefreshNotDue), runs no host.BeforeSend and
// does not count against the gap. An older reading, or a card that says
// the last reading failed, is refreshed; a caller without the age, as a
// refresh the user asks for, always is.
func TestRefreshKeptSkipsAFreshCardWhenAsked(t *testing.T) {
	clock := time.Date(2026, 11, 21, 8, 0, 30, 0, time.UTC)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	failed := strings.Replace(cardsBefore, `"user":"b@example.com","readAt":"2026-11-21T07:00:00Z"`,
		`"user":"b@example.com","readAt":"2026-11-21T07:00:00Z","readError":"timeout"`, 1)
	if failed == cardsBefore {
		t.Fatal("no card with an error")
	}
	for _, c := range []struct {
		name  string
		kept  string
		age   time.Duration
		sends bool
	}{
		{"fresh", cardsBefore, 6 * time.Hour, false},
		{"old", cardsBefore, 30 * time.Minute, true},
		{"failed", failed, 6 * time.Hour, true},
		{"no age", cardsBefore, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, h := newGateway(t, map[string]string{
				"GET /v1/magpie/accounts":        claudeOn,
				"GET /v1/magpie/quotas":          c.kept,
				"POST /v1/magpie/quotas/refresh": cardsAfter,
			})
			calls := 0
			ctx := host.WithBeforeSend(context.Background(), func() error { calls++; return nil })
			if c.age > 0 {
				ctx = host.WithStaleAge(ctx, c.age)
			}
			_, found, err := h.RefreshKept(ctx, "claude/0f0e0d0c0b0a0908")
			posted := false
			for _, r := range g.requests {
				posted = posted || r.Method == http.MethodPost
			}
			if c.sends {
				if err != nil || !found || !posted || calls != 1 {
					t.Fatalf("found=%v err=%v posted=%v calls=%d", found, err, posted, calls)
				}
				return
			}
			if !errors.Is(err, host.ErrRefreshNotDue) || !errors.Is(err, host.ErrRefreshUnsent) || posted || calls != 0 {
				t.Fatalf("err=%v posted=%v calls=%d", err, posted, calls)
			}
			// Not counted against the gap: the user's refresh is sent.
			if _, found, err := h.RefreshKept(context.Background(), "claude/0f0e0d0c0b0a0908"); err != nil || !found {
				t.Fatalf("the next refresh: found=%v err=%v", found, err)
			}
		})
	}
}

func TestRefreshCanceledWhenReservingDoesNotStartGap(t *testing.T) {
	const pin = "claude/0f0e0d0c0b0a0908"
	for _, save := range []bool{false, true} {
		_, h := newGateway(t, map[string]string{"GET /v1/magpie/accounts": claudeOn, "GET /v1/magpie/quotas": cardsBefore, "POST /v1/magpie/quotas/refresh": cardsAfter})
		ctx, cancel := context.WithCancel(context.Background())
		if save {
			ctx = host.WithBeforeSend(ctx, func() error { return nil })
		}
		// 在最后一次登记刷新时间时取消，此时还没有发出 POST。
		calls := 0
		now = func() time.Time {
			calls++
			if (!save && calls == 2) || (save && calls == 3) {
				cancel()
			}
			return time.Now()
		}
		_, _, err := h.RefreshKept(ctx, pin)
		now = time.Now
		cancel()
		if !errors.Is(err, host.ErrRefreshUnsent) || !errors.Is(err, context.Canceled) {
			t.Errorf("save=%t: %v", save, err)
		}
		if _, found, err := h.RefreshKept(context.Background(), pin); err != nil || !found {
			t.Errorf("save=%t: next refresh found=%v err=%v", save, found, err)
		}
	}
}

func TestRefreshCanceledBeforeConnectionReleasesGap(t *testing.T) {
	const pin = "claude/0f0e0d0c0b0a0908"
	_, h := newGateway(t, map[string]string{"GET /v1/magpie/accounts": claudeOn, "GET /v1/magpie/quotas": cardsBefore, "POST /v1/magpie/quotas/refresh": cardsAfter})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx = host.WithBeforeSend(ctx, func() error {
		restore := WatchGatewayDials(func(context.Context, string, string) (net.Conn, error) { cancel(); return nil, context.Canceled })
		t.Cleanup(restore)
		return nil
	})
	_, _, err := h.RefreshKept(ctx, pin)
	if !errors.Is(err, host.ErrRefreshUnsent) || !h.refreshed[pin].IsZero() {
		t.Fatalf("err=%v, last=%v", err, h.refreshed[pin])
	}
}
