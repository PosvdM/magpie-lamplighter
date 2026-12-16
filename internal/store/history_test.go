package store

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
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

// Of the samples of a window of a group merge accepts, one with the same
// time, remaining, reset and source as the one before it is left out;
// other samples, samples of other groups and events are kept.
func TestMergeRepeatedSamples(t *testing.T) {
	s := func(t int64, group, window string, remaining float64, reset int64) Record {
		return Record{Kind: "s", Time: t, Group: group, Window: window, Remaining: remaining, Reset: reset, Source: "passive"}
	}
	active := func(r Record) Record { r.Source = "active"; return r }
	merge := func(group string) bool { return group != "other" }
	event := Record{Kind: "e", Time: 100, Group: "a", Event: "reset"}
	in := []Record{
		s(100, "a", "5h", 40, 500),
		s(100, "b", "5h", 40, 500),
		event,
		event,
		s(100, "a", "5h", 40, 500), // repeat of the first, which it replaces
		s(100, "a", "7d", 40, 500),
		s(100, "a", "5h", 30, 500),         // another value in the same second
		active(s(100, "a", "5h", 30, 500)), // another source: replaces the one before
		s(160, "a", "5h", 30, 500),         // same value, another time
		s(160, "a", "5h", 30, 500),         // repeat, which replaces the one before
		s(160, "other", "5h", 30, 500),
		s(160, "other", "5h", 30, 500), // a group merge does not accept
	}
	want := []Record{in[1], event, event, in[4], in[5], in[7], in[9], in[10], in[11]}
	if got := MergeRepeatedSamples(in, merge); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if len(in) != 12 || !reflect.DeepEqual(in[4], s(100, "a", "5h", 40, 500)) {
		t.Fatal("the input was changed")
	}
	// Nothing to leave out: the records themselves, not a copy.
	if got := MergeRepeatedSamples(in[4:7], merge); &got[0] != &in[4] || len(got) != 3 {
		t.Fatal("copied without a sample to leave out")
	}
	if got := MergeRepeatedSamples(in, func(string) bool { return false }); &got[0] != &in[0] || len(got) != len(in) {
		t.Fatal("copied without a group to merge")
	}
}

// A write broken off in the middle of a line leaves that line; the retry
// writes the record again as a line of its own, and the record is read
// once.
func TestAppendRetryAfterAShortWrite(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	at := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
	first := Record{Kind: "s", Time: at.Unix(), Group: "g", Window: "w", Remaining: 40}
	if err := h.Append(first); err != nil {
		t.Fatal(err)
	}
	h.write = func(file *os.File, lines []byte) (int, error) {
		n, _ := file.Write(lines[:len(lines)/2])
		return n, errors.New("disk full")
	}
	second := Record{Kind: "s", Time: at.Unix() + 60, Group: "g", Window: "w", Remaining: 30}
	if err := h.Append(second); err == nil {
		t.Fatal("short write succeeded")
	}
	h.write = nil
	if err := h.Append(second); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(h.fileFor(at))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n"); len(lines) != 3 {
		t.Fatalf("lines %q", lines)
	}
	got, err := h.Query(at.Add(-time.Hour), at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []Record{first, second}) {
		t.Fatalf("records %+v", got)
	}
}
