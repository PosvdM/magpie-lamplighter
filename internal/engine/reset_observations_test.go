package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func TestResetObservations(t *testing.T) {
	c := &clock{t: time.Date(2027, 1, 2, 2, 40, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	knowGroups(e, "one", "two", "agy", "withheld", "claude")
	for _, g := range e.groups {
		g.Provider = "codex"
	}
	e.groups["agy"].Provider = "antigravity"
	e.groups["claude"].Provider = "claude"
	e.groups["withheld"].withheld = true
	at := c.t.Add(-35 * time.Minute).Unix()
	sample := func(g, w string, offset, due int64, v float64) store.Record {
		return store.Record{Kind: "s", Group: g, Window: w, Time: at + offset, Reset: at + due, Remaining: v, Source: "active"}
	}
	for _, key := range []string{"one", "two", "withheld", "deleted", "claude"} {
		// 先落盘的可能是新样本。前一次读数恢复并未改变 Codex 窗口。
		if err := e.history.Append(sample(key, "seven-day", 0, 604800, 100), sample(key, "seven-day", -600, 540000, 82),
			sample(key, "seven-day", -500, 540000, 98), sample(key, "seven-day", -300, 540000, 82), sample(key, "seven-day", 300, 604827, 100),
			sample(key, "five-hour", -300, 0, 20), sample(key, "five-hour", 0, 18000, 100)); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.history.Append(sample("agy", "gemini-weekly", -600, 50000, 23), sample("agy", "gemini-weekly", -60, 50000, 100),
		sample("agy", "gemini-weekly", -60, 50000, 100), sample("agy", "gemini-5h", -120, 15, 30), sample("agy", "gemini-5h", 0, 18000, 100)); err != nil {
		t.Fatal(err)
	}
	want := []ResetObservation{{"agy", "7d", at - 60}, {"one", "7d", at}, {"two", "7d", at}}
	check := func() {
		t.Helper()
		got, err := e.ResetObservations(t.Context())
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("observations = %+v, err=%v, want %+v", got, err, want)
		}
	}
	check()
	delete(e.groups, "two")
	want = want[:2]
	check()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := e.ResetObservations(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestEarlyResetRequiresPriorWindow(t *testing.T) {
	for _, tc := range []struct {
		provider  string
		due, next int64
		left, now float64
		want      bool
	}{
		{"codex", 0, 7000, 65, 100, false}, {"codex", 200, 7000, 65, 100, false}, {"codex", 1000, 1010, 75, 100, false},
		{"codex", 1000, 7000, 99, 100, true}, {"codex", 1000, 7000, 100, 100, false}, {"codex", 1000, 7000, 97, 98, false},
		{"antigravity", 1000, 1000, 50, 100, true}, {"antigravity", 1000, 1000, 99, 100, false}, {"antigravity", 1000, 1000, 30, 50, false},
	} {
		if got := earlyReset(tc.provider, resetReading{100, tc.due, tc.left}, resetReading{200, tc.next, tc.now}); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}
