package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// FileName is the configuration file in the data directory.
const FileName = "config.json"

// DataDir returns the data directory: LAMPLIGHTER_DATA_DIR when set, else
// lamplighter under XDG_STATE_HOME (in Magpie's Docker image /config/state,
// which survives an upgrade), else ~/.local/state/lamplighter, or
// %LOCALAPPDATA%\lamplighter on Windows.
//
// It refuses a LAMPLIGHTER_DATA_DIR or XDG_STATE_HOME such as D: or
// D:state on Windows: such a path is relative to the current directory of
// the drive, which each process keeps for itself, so the plugin host
// (dataDir in npm/lamplighter.js) could find the API token elsewhere.
func DataDir() (string, error) {
	if dir := os.Getenv("LAMPLIGHTER_DATA_DIR"); dir != "" {
		if err := driveRelative("LAMPLIGHTER_DATA_DIR", dir); err != nil {
			return "", err
		}
		return dir, nil
	}
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		if err := driveRelative("XDG_STATE_HOME", dir); err != nil {
			return "", err
		}
		return filepath.Join(dir, PluginID), nil
	}
	if runtime.GOOS == "windows" {
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			return filepath.Join(dir, PluginID), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("no data directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", PluginID), nil
}

// driveRelative refuses dir, the value of the environment variable name,
// when it names a drive but not its root, as D: and D:state do. Only
// Windows paths have a drive.
func driveRelative(name, dir string) error {
	drive := filepath.VolumeName(dir)
	if drive == "" || filepath.IsAbs(dir) {
		return nil
	}
	return fmt.Errorf("%s=%s is relative to the current directory of drive %s; set a full path such as %s\\", name, dir, drive, drive)
}

// Store keeps the configuration in a JSON file. The page saves settings with
// Patch, which replaces whole top-level keys, the way the settings page
// expects.
type Store struct {
	path string

	mu  sync.Mutex
	raw map[string]json.RawMessage
}

// Open reads the configuration file at path. A missing file is an empty
// configuration; a file that does not parse is an error, and the caller
// keeps the defaults without writing over the file.
//
// A configuration that Check refuses is still returned: an invalid
// timezone falls back to the time zone of the process (see
// Config.Location) with a warning, and the caller handles SameKeys.
func Open(path string) (*Store, Config, error) {
	s := &Store{path: path, raw: map[string]json.RawMessage{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, Default(), nil
	}
	if err != nil {
		return nil, Default(), err
	}
	// A file saved by an editor that writes a UTF-8 byte order mark, as
	// old Notepad does, is read without it; saving writes no mark.
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	if err := json.Unmarshal(data, &s.raw); err != nil {
		return nil, Default(), fmt.Errorf("parse %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, Default(), err
	}
	if !cfg.TimezoneValid() {
		log.Printf("warning: %s: %v; using the time zone of the process", path, ErrTimezone)
	}
	if err := cfg.NotificationChannels.check(); err != nil {
		log.Printf("warning: %s: %v; the unknown values are ignored", path, err)
	}
	return s, cfg, nil
}

// Raw returns the saved keys, secrets included, for the settings page.
func (s *Store) Raw() map[string]json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]json.RawMessage, len(s.raw))
	for key, value := range s.raw {
		out[key] = append(json.RawMessage(nil), value...)
	}
	return out
}

// Patch replaces the given top-level keys, a null value deleting the key.
// hidden_groups is saved as Parse reads it, and deleted when that leaves
// it empty.
// chart_view and chart_expanded are dropped while remember_chart_filters
// and remember_chart_expanded are off. The result must parse and pass
// Config.Check; it is then written to the file whole (a temporary file and
// a rename) and returned.
//
// Patch does not apply the result; a caller that applies it holds its own
// lock across Patch and the apply, so that the order of the saved
// configurations is also the order in which they are applied.
func (s *Store) Patch(patch map[string]json.RawMessage) (Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]json.RawMessage, len(s.raw)+len(patch))
	for key, value := range s.raw {
		next[key] = value
	}
	for key, value := range patch {
		if key == "hidden_groups" {
			value = hiddenGroupsRaw(value)
		}
		if string(value) == "null" {
			delete(next, key)
			continue
		}
		next[key] = value
	}
	// The state a remember switch keeps is not kept while the switch is
	// off: a page opened before the switch was turned off elsewhere may
	// still write it. It is dropped before parsing, so that a state the
	// switch would not keep cannot fail the patch either.
	for state, on := range rememberSwitches {
		if next[state] != nil && !switchOn(next[on]) {
			delete(next, state)
		}
	}
	cfg, err := parseKeys(next)
	if err != nil {
		return Config{}, err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return Config{}, err
	}
	if err := cfg.Check(); err != nil {
		return Config{}, err
	}
	if err := writeFile(s.path, data); err != nil {
		return Config{}, err
	}
	s.raw = next
	return cfg, nil
}

// hiddenGroupsRaw returns raw hidden_groups trimmed, without empty entries
// and duplicates, and null when none are left. A value that is not a list
// of strings is returned as it is, for parsing to refuse.
func hiddenGroupsRaw(raw json.RawMessage) json.RawMessage {
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil || ids == nil {
		return raw
	}
	ids = hiddenGroups(ids)
	if len(ids) == 0 {
		return json.RawMessage("null")
	}
	out, err := json.Marshal(ids)
	if err != nil {
		return raw
	}
	return out
}

// rememberSwitches maps the page state kept by a remember switch to the
// switch.
var rememberSwitches = map[string]string{
	"chart_view":     "remember_chart_filters",
	"chart_expanded": "remember_chart_expanded",
}

// switchOn reports whether the raw value of a switch is true. A value that
// is not a boolean counts as off; parsing the config then refuses it.
func switchOn(raw json.RawMessage) bool {
	var on bool
	return raw != nil && json.Unmarshal(raw, &on) == nil && on
}

func parseKeys(keys map[string]json.RawMessage) (Config, error) {
	data, err := json.MarshalIndent(keys, "", "  ")
	if err != nil {
		return Config{}, err
	}
	return Parse(data)
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
