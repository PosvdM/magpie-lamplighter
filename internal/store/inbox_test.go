package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var inboxStart = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

func levelItem(kind, window string) InboxItem {
	return InboxItem{Type: kind, Scope: "total", Provider: "codex", Group: "ChatGPT", Window: window}
}

func openInbox(t *testing.T, path string) *Inbox {
	t.Helper()
	b := &Inbox{}
	if err := b.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if err := b.Open(path, inboxStart); err != nil {
		t.Fatal(err)
	}
	return b
}

// fill adds n items about windows of their own, a minute apart.
func fill(t *testing.T, b *Inbox, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		if err := b.Append([]InboxItem{levelItem("critical", fmt.Sprint("w", i))}, inboxStart.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
}

func readPage(t *testing.T, b *Inbox, q InboxQuery) InboxPage {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 50
	}
	page, err := b.Page(q, inboxStart.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if page.Cursor == "" || page.Notifications == nil {
		t.Fatalf("a page has a cursor and a list: %+v", page)
	}
	return page
}

func windows(page InboxPage) string {
	var out []string
	for _, item := range page.Notifications {
		out = append(out, item.Window)
	}
	return strings.Join(out, " ")
}

func TestInboxPagesForwardWithoutConsuming(t *testing.T) {
	b := openInbox(t, filepath.Join(t.TempDir(), "n.json"))
	start := readPage(t, b, InboxQuery{After: InboxLatest})
	fill(t, b, 0, 5)

	if page := readPage(t, b, InboxQuery{Limit: 2}); windows(page) != "w3 w4" || page.HasMore || page.Gap {
		t.Fatalf("the newest page: %+v", page)
	}
	if page := readPage(t, b, InboxQuery{After: InboxLatest}); len(page.Notifications) != 0 || page.HasMore {
		t.Fatalf("latest replays nothing: %+v", page)
	}
	for range 2 { // two clients read the same items
		cursor, got := start.Cursor, []string{}
		for {
			page := readPage(t, b, InboxQuery{After: cursor, Limit: 2})
			got, cursor = append(got, windows(page)), page.Cursor
			if page.Gap {
				t.Fatal("gap without a loss")
			}
			if !page.HasMore {
				break
			}
		}
		if strings.Join(got, "|") != "w0 w1|w2 w3|w4" {
			t.Fatalf("pages: %q", got)
		}
		if page := readPage(t, b, InboxQuery{After: cursor}); len(page.Notifications) != 0 || page.Cursor != cursor {
			t.Fatalf("nothing new keeps the cursor: %+v", page)
		}
	}
}

func TestInboxSinceIsInclusiveAndContinuesWithAfter(t *testing.T) {
	b := openInbox(t, filepath.Join(t.TempDir(), "n.json"))
	fill(t, b, 0, 5)
	// A fraction of a second is not kept in the item times.
	page := readPage(t, b, InboxQuery{Since: inboxStart.Add(time.Minute + 300*time.Millisecond), Limit: 2})
	if windows(page) != "w1 w2" || !page.HasMore || page.Gap {
		t.Fatalf("since: %+v", page)
	}
	if page = readPage(t, b, InboxQuery{After: page.Cursor}); windows(page) != "w3 w4" || page.HasMore {
		t.Fatalf("after since: %+v", page)
	}
	if page = readPage(t, b, InboxQuery{Since: inboxStart.Add(time.Hour)}); len(page.Notifications) != 0 {
		t.Fatalf("since a later time: %+v", page)
	}
}

func TestInboxSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	b := openInbox(t, path)
	fill(t, b, 0, 2)
	first := readPage(t, b, InboxQuery{})
	b = openInbox(t, path)
	again := readPage(t, b, InboxQuery{})
	was, _ := json.Marshal(first)
	is, _ := json.Marshal(again)
	if string(was) != string(is) {
		t.Fatalf("ids, times or cursor changed:\n%s\n%s", was, is)
	}
	fill(t, b, 2, 1)
	if page := readPage(t, b, InboxQuery{After: first.Cursor}); windows(page) != "w2" || page.Gap {
		t.Fatalf("after a restart: %+v", page)
	}
}

func TestInboxIsBounded(t *testing.T) {
	b := openInbox(t, filepath.Join(t.TempDir(), "n.json"))
	start := readPage(t, b, InboxQuery{After: InboxLatest}).Cursor
	items := make([]InboxItem, inboxMaxItems+3)
	for i := range items {
		items[i] = levelItem("low", fmt.Sprint("w", i))
	}
	if err := b.Append(items, inboxStart); err != nil {
		t.Fatal(err)
	}
	if len(b.file.Items) != inboxMaxItems {
		t.Fatalf("%d items kept", len(b.file.Items))
	}
	page := readPage(t, b, InboxQuery{After: start, Limit: 1})
	if !page.Gap || windows(page) != "w3" || !page.HasMore {
		t.Fatalf("a cursor before the oldest item: %+v", page)
	}
	if page = readPage(t, b, InboxQuery{After: page.Cursor, Limit: 1}); page.Gap || windows(page) != "w4" {
		t.Fatalf("the gap is reported once: %+v", page)
	}
	if page = readPage(t, b, InboxQuery{Since: inboxStart}); !page.Gap {
		t.Fatal("since reaches back to dropped items")
	}
	old, err := b.Page(InboxQuery{Limit: 50}, inboxStart.Add(inboxMaxAge+time.Second))
	if err != nil || len(old.Notifications) != 0 {
		t.Fatalf("items past the age limit: %+v %v", old, err)
	}
}

func TestInboxOffDropsItems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	b := openInbox(t, path)
	before := readPage(t, b, InboxQuery{After: InboxLatest}).Cursor
	fill(t, b, 0, 2)
	read := readPage(t, b, InboxQuery{}).Cursor
	if err := b.SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := b.Append([]InboxItem{levelItem("critical", "off")}, inboxStart); err != nil {
		t.Fatalf("off drops items without an error: %v", err)
	}
	for _, q := range []InboxQuery{{}, {After: before}, {Since: inboxStart}, {After: InboxLatest}} {
		if page := readPage(t, b, q); page.Enabled || len(page.Notifications) != 0 || page.HasMore || page.Gap {
			t.Fatalf("off %+v: %+v", q, page)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), "critical") {
		t.Fatalf("items left on disk: %v %s", err, raw)
	}
	if err := b.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if page := readPage(t, b, InboxQuery{}); !page.Enabled || len(page.Notifications) != 0 {
		t.Fatalf("on again shows old items: %+v", page)
	}
	fill(t, b, 5, 1)
	if page := readPage(t, b, InboxQuery{After: read}); page.Gap || windows(page) != "w5" {
		t.Fatalf("a client that had read everything: %+v", page)
	}
	if page := readPage(t, b, InboxQuery{After: before}); !page.Gap || windows(page) != "w5" {
		t.Fatalf("a client that missed the dropped items: %+v", page)
	}
}

// The inbox drops the items of the file when it was turned off before the
// file was read, also when it is on again by then.
func TestInboxOffBeforeOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	fill(t, openInbox(t, path), 0, 2)
	b := &Inbox{}
	for _, on := range []bool{false, true} {
		if err := b.SetEnabled(on); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Page(InboxQuery{Limit: 1}, inboxStart); !errors.Is(err, ErrInboxUnavailable) {
		t.Fatalf("not open: %v", err)
	}
	if err := b.Open(path, inboxStart); err != nil {
		t.Fatal(err)
	}
	if page := readPage(t, b, InboxQuery{}); len(page.Notifications) != 0 {
		t.Fatalf("old items: %+v", page)
	}
}

func TestInboxOffWritesNoFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	b := &Inbox{}
	if err := b.Open(path, inboxStart); err != nil {
		t.Fatal(err)
	}
	cursor := readPage(t, b, InboxQuery{}).Cursor
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file written while off: %v", err)
	}
	if err := b.SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	if page := readPage(t, openInbox(t, path), InboxQuery{After: cursor}); page.Gap {
		t.Fatal("the cursor given while off is lost")
	}
}

func TestInboxRebuiltFileIsAGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	b := openInbox(t, path)
	fill(t, b, 0, 2)
	cursor := readPage(t, b, InboxQuery{}).Cursor
	if err := os.WriteFile(path, []byte(`{"stream":`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = &Inbox{}
	b.SetEnabled(true)
	if err := b.Open(path, inboxStart.Add(10*time.Minute)); !errors.Is(err, ErrStateCorrupt) {
		t.Fatalf("corrupt file: %v", err)
	}
	if backups, _ := filepath.Glob(path + ".corrupt-*"); len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	if page := readPage(t, b, InboxQuery{Since: inboxStart}); !page.Gap {
		t.Fatal("since before the loss is no gap")
	}
	fill(t, b, 20, 3)
	if page := readPage(t, b, InboxQuery{After: cursor}); !page.Gap || windows(page) != "w20 w21 w22" {
		t.Fatalf("a cursor of the lost file: %+v", page)
	}
	if page := readPage(t, b, InboxQuery{After: cursorAt(b.file.Stream, 99)}); !page.Gap || len(page.Notifications) != 3 {
		t.Fatalf("a cursor past the end: %+v", page)
	}
	for _, bad := range []string{"x", "LATEST", "!!", cursorAt("", 1), cursorAt("s", -1)} {
		if _, err := b.Page(InboxQuery{After: bad, Limit: 1}, inboxStart); !errors.Is(err, ErrInboxCursor) {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
}

// An unreadable file is left alone and read again later; items that cannot
// be written are not kept.
func TestInboxFailuresKeepNothingHalfDone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	b := &Inbox{}
	b.SetEnabled(true)
	if err := b.Open(path, inboxStart); !errors.Is(err, ErrInboxUnavailable) {
		t.Fatalf("open: %v", err)
	}
	item := []InboxItem{levelItem("critical", "w")}
	if err := b.Append(item, inboxStart); !errors.Is(err, ErrInboxUnavailable) {
		t.Fatalf("append: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(inboxStart); err != nil {
		t.Fatal(err)
	}
	// A directory in place of the file makes the rename fail.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := b.Append(item, inboxStart); err == nil {
		t.Fatal("a failed write is no success")
	}
	if page := readPage(t, b, InboxQuery{}); len(page.Notifications) != 0 {
		t.Fatalf("an unwritten item is shown: %+v", page)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := b.Append(item, inboxStart); err != nil {
		t.Fatal(err)
	}
	if page := readPage(t, b, InboxQuery{}); windows(page) != "w" {
		t.Fatalf("handed over again: %+v", page)
	}
}

// Every item handed over is a notification of its own. Equal items minutes
// apart, or in one call, are separate events; only the caller knows a retry.
func TestInboxKeepsEqualItems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.json")
	b := openInbox(t, path)
	remaining := 40.0
	recovery, critical, reminder := levelItem("recovery", "w"), levelItem("critical", "w"), levelItem("reminder", "w")
	recovery.RemainingPercent = &remaining
	signal := InboxItem{Type: "reset_completed", Scope: "global", Provider: "codex", Source: "codex_reset"}
	want := 0
	for _, batch := range [][]InboxItem{{recovery}, {critical}, {reminder}, {signal}, {reminder, reminder}} {
		for _, after := range []time.Duration{0, 0, time.Second, 6 * time.Minute} {
			if err := b.Append(batch, inboxStart.Add(after)); err != nil {
				t.Fatal(err)
			}
			want += len(batch)
		}
	}
	b = openInbox(t, path)
	if err := b.Append([]InboxItem{recovery}, inboxStart.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, item := range readPage(t, b, InboxQuery{}).Notifications {
		ids[item.ID] = true
	}
	if len(ids) != want+1 {
		t.Fatalf("%d notifications, want %d", len(ids), want+1)
	}
}

func TestInboxConcurrentUse(t *testing.T) {
	b := openInbox(t, filepath.Join(t.TempDir(), "n.json"))
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 5 {
				if err := b.Append([]InboxItem{levelItem("low", fmt.Sprint(i, "-", j))}, inboxStart); err != nil {
					t.Error(err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := b.Page(InboxQuery{Limit: 10}, inboxStart); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	ids := map[string]bool{}
	for _, item := range readPage(t, b, InboxQuery{}).Notifications {
		ids[item.ID] = true
	}
	if len(ids) != 20 {
		t.Fatalf("%d ids, want 20", len(ids))
	}
}
