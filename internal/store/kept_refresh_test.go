package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The limits of Magpie refreshes survive a restart in state.json, and a
// state.json written before they were kept still loads.
func TestKeptRefreshSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	file := &StateFile{Path: filepath.Join(dir, "state.json")}
	state := NewState()
	r := state.KeptRefreshFor("claude/3")
	r.Sent, r.Tried, r.Failures, r.Unreadable = 1000, 2000, 2, true
	refreshed := time.Date(2026, 12, 14, 10, 0, 30, 0, time.FixedZone("UTC+8", 8*3600))
	r.Refreshed = refreshed
	if err := file.Save(state); err != nil {
		t.Fatal(err)
	}
	loaded, fresh, err := file.Load()
	if err != nil || fresh {
		t.Fatalf("fresh %v, err %v", fresh, err)
	}
	got := *loaded.KeptRefreshFor("claude/3")
	if !got.Refreshed.Equal(refreshed) {
		t.Fatalf("refreshed %s", got.Refreshed)
	}
	got.Refreshed = time.Time{}
	if got != (KeptRefreshState{Sent: 1000, Tried: 2000, Failures: 2, Unreadable: true}) {
		t.Fatalf("kept refresh %+v", got)
	}

	old := filepath.Join(dir, "old.json")
	if err := os.WriteFile(old, []byte(`{"groups":{},"scheduler":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, fresh, err = (&StateFile{Path: old}).Load()
	if err != nil || fresh {
		t.Fatalf("old state.json: fresh %v, err %v", fresh, err)
	}
	if got := loaded.KeptRefreshFor("claude/3"); *got != (KeptRefreshState{}) {
		t.Fatalf("kept refresh of an old state.json %+v", got)
	}
}
