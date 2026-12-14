package store

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// A record appended after a write that broke off in the middle of a line
// is a line of its own: the scan skips only the broken line.
func TestAppendAfterABrokenLine(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	at := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
	first := Record{Kind: "s", Time: at.Unix(), Group: "g", Window: "w", Remaining: 40}
	if err := h.Append(first); err != nil {
		t.Fatal(err)
	}
	path := h.fileFor(at)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	file.WriteString(`{"k":"s","t":17972`)
	file.Close()
	second := Record{Kind: "s", Time: at.Unix() + 60, Group: "g", Window: "w", Remaining: 30}
	if err := h.Append(second); err != nil {
		t.Fatal(err)
	}
	got, err := h.Query(at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []Record{first, second}) {
		t.Fatalf("records %+v", got)
	}
}

// A line written by 0.1.16's first build with "n", the fraction of the
// second, is read without it.
func TestRecordWithNanosIsRead(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	at := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
	if err := os.MkdirAll(h.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"k":"s","t":1797213600,"n":800000000,"g":"g","w":"w","r":40,"s":"passive"}` + "\n"
	if err := os.WriteFile(filepath.Join(h.Dir, "2026-12-14.jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := h.Query(at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil || len(got) != 1 || got[0].Time != 1797213600 || got[0].Remaining != 40 {
		t.Fatalf("records %+v, %v", got, err)
	}
}

// Of the samples of a window, one with the same time, remaining and reset
// as the one before it is left out; other samples and events are kept.
func TestMergeRepeatedSamples(t *testing.T) {
	s := func(t int64, group, window string, remaining float64, reset int64) Record {
		return Record{Kind: "s", Time: t, Group: group, Window: window, Remaining: remaining, Reset: reset, Source: "passive"}
	}
	event := Record{Kind: "e", Time: 100, Group: "a", Event: "reset"}
	in := []Record{
		s(100, "a", "5h", 40, 500),
		s(100, "b", "5h", 40, 500),
		event,
		event,
		s(100, "a", "5h", 40, 500), // repeat of the first
		s(100, "a", "7d", 40, 500),
		s(100, "a", "5h", 30, 500), // another value in the same second
		s(160, "a", "5h", 30, 500), // same value, another time
		s(160, "a", "5h", 30, 500), // repeat
	}
	want := []Record{in[0], in[1], event, event, in[5], in[6], in[7]}
	if got := MergeRepeatedSamples(in); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if len(in) != 9 || !reflect.DeepEqual(in[4], s(100, "a", "5h", 40, 500)) {
		t.Fatal("the input was changed")
	}
}
