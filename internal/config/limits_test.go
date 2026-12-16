package config

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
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

// The standard logger already writes the "lamplighter: " prefix (main.go,
// setupLog); the messages of Parse do not repeat it.
func TestParseLogsWithoutPrefix(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	flags := log.Flags()
	log.SetFlags(0)
	defer func() { log.SetOutput(os.Stderr); log.SetFlags(flags) }()
	if _, err := Parse([]byte("notice_threshold: 10\nlow_threshold: 30\nignition:\n  grace_seconds: 900\n")); err != nil {
		t.Fatal(err)
	}
	if buf.Len() == 0 || strings.Contains(buf.String(), "lamplighter:") {
		t.Fatalf("log %q", buf.String())
	}
}
