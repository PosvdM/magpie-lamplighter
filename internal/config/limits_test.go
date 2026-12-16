package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A NaN or infinite UTC offset is no offset.
func TestTimezoneOffsetMustBeFinite(t *testing.T) {
	for _, v := range []string{".nan", ".inf", "-.inf"} {
		cfg, err := Parse([]byte("timezone_offset_hours: " + v + "\n"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.TimezoneOffsetHours != nil {
			t.Errorf("%s: offset %v kept", v, *cfg.TimezoneOffsetHours)
		}
	}
}

// The hold after a success and the first retry wait at most a day.
func TestIgnitionWaitsHaveAnUpperLimit(t *testing.T) {
	cfg, err := Parse([]byte("ignition:\n  post_success_hold_seconds: 10000000000\n  failure_retry_seconds: 99999999\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Ignition.PostSuccessHoldSeconds != MaxIgnitionWaitSeconds || cfg.Ignition.FailureRetrySeconds != MaxIgnitionWaitSeconds {
		t.Fatalf("hold %d, retry %d", cfg.Ignition.PostSuccessHoldSeconds, cfg.Ignition.FailureRetrySeconds)
	}
	cfg, _ = Parse([]byte("ignition:\n  post_success_hold_seconds: 86400\n  failure_retry_seconds: 600\n"))
	if cfg.Ignition.PostSuccessHoldSeconds != 86400 || cfg.Ignition.FailureRetrySeconds != 600 {
		t.Fatalf("hold %d, retry %d", cfg.Ignition.PostSuccessHoldSeconds, cfg.Ignition.FailureRetrySeconds)
	}
}

// A config.json saved with a UTF-8 byte order mark, as old Notepad does,
// is read; the mark is not written back.
func TestOpenSkipsByteOrderMark(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("\xEF\xBB\xBF{\"poll_interval_seconds\": 600}"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, cfg, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PollIntervalSeconds != 600 {
		t.Fatalf("poll %d", cfg.PollIntervalSeconds)
	}
	if _, err := store.Patch(map[string]json.RawMessage{"poll_interval_seconds": json.RawMessage("300")}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.HasPrefix(raw, []byte("\xEF\xBB\xBF")) {
		t.Fatalf("written back with the mark: %q", raw)
	}
}
