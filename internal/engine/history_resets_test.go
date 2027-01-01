package engine

import (
	"slices"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func TestHistoryResetsPreserveRawChangesAndRangePredecessor(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	c := &clock{t: now}
	e, _ := newTestEngine(t, standardHost(c), c)
	knowGroups(e, "codex:1:gpt", "codex:2:gpt")
	from := now.Add(-8 * 24 * time.Hour)
	reset := from.Add(5 * time.Hour).Unix()
	times := []int64{from.Add(-48 * time.Hour).Unix(), from.Add(-time.Hour).Unix(), from.Unix() + 1, from.Unix() + 2, from.Unix() + 3, from.Unix() + 4, from.Unix() + 5, from.Unix() + 6}
	resets := []int64{reset, reset + 30, reset + 90, reset - 3600, reset - 3570, 0, 0, reset + 7200}
	records := []store.Record{}
	for i, at := range times {
		records = append(records, store.Record{Kind: "s", Time: at, Group: "codex:1:gpt", Window: "five-hour", Remaining: 80 - float64(i), Reset: resets[i]})
	}
	// 无重置时间的系列必须输出 []，避免把未知时间当作有效周期。
	records = append(records, store.Record{Kind: "s", Time: from.Unix() + 1, Group: "codex:2:gpt", Window: "five-hour", Remaining: 80})
	if err := e.history.Append(records...); err != nil {
		t.Fatal(err)
	}
	resp, err := e.History(8*24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Series) != 2 {
		t.Fatalf("series: %+v", resp.Series)
	}
	var got Series
	for _, series := range resp.Series {
		if series.Group == "codex:1:gpt" {
			got = series
		} else if series.Resets == nil || len(series.Resets) != 0 {
			t.Fatalf("unknown resets must be an empty array: %+v", series)
		}
	}
	want := [][2]int64{{times[1], reset + 30}, {times[3], reset - 3600}, {times[5], 0}, {times[7], reset + 7200}}
	if !slices.Equal(got.Resets, want) {
		t.Fatalf("resets=%v want=%v", got.Resets, want)
	}
	if len(got.Points) != 2 || int64(got.Points[1][0]) != times[7] {
		t.Fatalf("point downsampling changed: %v", got.Points)
	}
	// 范围前使用最后一个样本的时间和值，不追溯该 x 首次出现的时间。
	if got.Resets[0][0] != times[1] {
		t.Fatal("reset predecessor must use the last pre-range sample")
	}
}

func TestHistoryResetsIncludeUnknownStateAtRangeStart(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	knowGroups(e, "g")
	from := c.t.Add(-time.Hour).Unix()
	e.history.Append(
		store.Record{Kind: "s", Time: from - 100, Group: "g", Window: "five-hour", Reset: from + 1000},
		store.Record{Kind: "s", Time: from - 50, Group: "g", Window: "five-hour"},
		store.Record{Kind: "s", Time: from + 50, Group: "g", Window: "five-hour"},
	)
	resp, err := e.History(time.Hour, "")
	if err != nil || len(resp.Series) != 1 {
		t.Fatalf("history=%+v err=%v", resp, err)
	}
	if want := [][2]int64{{from - 50, 0}}; !slices.Equal(resp.Series[0].Resets, want) {
		t.Fatalf("resets=%v want=%v", resp.Series[0].Resets, want)
	}
}

// 回放 8 天视图。02:05 的首次回满和 02:10 的分段末值必须同时存在。
func TestChartKeepsFirstResetSample(t *testing.T) {
	at := time.Date(2027, 1, 2, 2, 0, 0, 0, time.UTC)
	c := &clock{t: at.Add(40 * time.Minute)}
	e, _ := newTestEngine(t, standardHost(c), c)
	knowGroups(e, "g")
	e.groups["g"].Provider = "codex"
	for _, s := range []struct{ offset, remaining, due int64 }{{-300, 82, 540000}, {1, 82, 540000}, {300, 100, 605100}, {600, 100, 605127}, {900, 99, 605127}} {
		if err := e.history.Append(store.Record{Kind: "s", Group: "g", Window: "seven-day", Time: at.Unix() + s.offset, Remaining: float64(s.remaining), Reset: at.Unix() + s.due, Source: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.History(8*24*time.Hour, "7d")
	if err != nil || len(got.Series) != 1 {
		t.Fatalf("history: %+v %v", got, err)
	}
	var offsets []int64
	for _, p := range got.Series[0].Points {
		offsets = append(offsets, int64(p[0])-at.Unix())
	}
	if !slices.Equal(offsets, []int64{-300, 1, 300, 600, 900}) {
		t.Fatalf("sample offsets = %v", offsets)
	}
}
