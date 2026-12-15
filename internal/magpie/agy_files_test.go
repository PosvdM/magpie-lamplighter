package magpie

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// The token files of a home, relative to it, as agy-cli 0.1.262 names
// them (account.mjs tokenFile, unifiedTokenFile, unifiedFlagFile).
const (
	legacyToken  = ".gemini/antigravity-cli/antigravity-oauth-token"
	unifiedToken = legacyToken + "-unified"
	unifiedFlag  = legacyToken + "-unified-session"
)

// agyStateHome is the home of agyFixture's account with a home of its own.
func agyStateHome(t *testing.T) string {
	t.Helper()
	return filepath.Join(os.Getenv("XDG_STATE_HOME"), "agy-bridge", "accounts", "0123456789abcdef")
}

// agy reads the unified file first while the flag is there, the legacy
// one first while it is not, and the other one only while the first does
// not exist (readTokenText in agy-cli 0.1.262): in an account's own home
// and in agy's own on Linux alike.
func TestAgyUnifiedSignIn(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	goos = "linux"
	for _, c := range []struct {
		name               string
		flag               bool
		legacy, unified    bool
		want               string
		notFound, isFormat bool
	}{
		{name: "flag, both", flag: true, legacy: true, unified: true, want: "1//unified"},
		{name: "flag, unified only", flag: true, unified: true, want: "1//unified"},
		{name: "flag, legacy only", flag: true, legacy: true, want: "1//legacy"},
		{name: "no flag, both", legacy: true, unified: true, want: "1//legacy"},
		{name: "no flag, unified only", unified: true, want: "1//unified"},
		{name: "flag, neither", flag: true, notFound: true},
		{name: "no flag, neither", notFound: true},
	} {
		for _, own := range []bool{false, true} {
			h, userHome := agyFixture(t, "{}")
			home, account, email := agyStateHome(t), agyAccount, "c@example.com"
			if own {
				home, account, email = userHome, agyOwn, "d@example.com"
			}
			if err := os.Remove(filepath.Join(agyStateHome(t), legacyToken)); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{}
			if c.flag {
				files[unifiedFlag] = ""
			}
			if c.legacy {
				files[legacyToken] = agySignIn("ya29.legacy", "1//legacy", testNow.Add(time.Hour), email)
			}
			if c.unified {
				files[unifiedToken] = agySignIn("ya29.unified", "1//unified", testNow.Add(time.Hour), email)
			}
			writeFiles(t, home, files)
			fp, err := h.ConfirmIdentity(context.Background(), account)
			name := c.name + map[bool]string{false: " (home)", true: " (agy's own)"}[own]
			if c.notFound {
				if !errors.Is(err, fs.ErrNotExist) || fp != "" {
					t.Errorf("%s: %q, err = %v, want not found", name, fp, err)
				}
				continue
			}
			if err != nil || fp != fingerprint(c.want) {
				t.Errorf("%s: %q, %v; want %s", name, fp, err, c.want)
			}
		}
	}
}

// A file agy reads first that cannot be read or parsed is an error: the
// other file, which may hold an older sign-in, is not read in its place.
func TestAgyUnifiedSignInErrors(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"flag, unified not JSON":      {unifiedFlag: "", unifiedToken: "not json"},
		"no flag, legacy not JSON":    {legacyToken: "not json", unifiedToken: agyToken("ya29.u", "1//u", testNow.Add(time.Hour))},
		"flag, unified without token": {unifiedFlag: "", unifiedToken: `{"unified":true}`},
	} {
		h, _ := agyFixture(t, agyToken("ya29.legacy", "1//legacy", testNow.Add(time.Hour)))
		writeFiles(t, agyStateHome(t), files)
		if fp, err := h.ConfirmIdentity(context.Background(), agyAccount); !errors.Is(err, host.ErrFormat) || fp != "" {
			t.Errorf("%s: %q, err = %v, want ErrFormat", name, fp, err)
		}
	}
	// A unified file that cannot be read (a folder in its place).
	h, _ := agyFixture(t, agyToken("ya29.legacy", "1//legacy", testNow.Add(time.Hour)))
	writeFiles(t, agyStateHome(t), map[string]string{unifiedFlag: "", unifiedToken + "/x": ""})
	if fp, err := h.ConfirmIdentity(context.Background(), agyAccount); err == nil || errors.Is(err, fs.ErrNotExist) || fp != "" {
		t.Errorf("unified file that cannot be read: %q, err = %v", fp, err)
	}
}

// A flag that cannot be looked at is an error: which file agy reads is
// not known. A symbolic link to itself gives ELOOP on Linux and macOS;
// Windows, where links need a privilege, is skipped.
func TestAgyUnifiedFlagError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	h, _ := agyFixture(t, agyToken("ya29.legacy", "1//legacy", testNow.Add(time.Hour)))
	flag := filepath.Join(agyStateHome(t), unifiedFlag)
	if err := os.Symlink(filepath.Base(flag), flag); err != nil {
		t.Fatal(err)
	}
	if fp, err := h.ConfirmIdentity(context.Background(), agyAccount); err == nil || errors.Is(err, fs.ErrNotExist) || fp != "" {
		t.Fatalf("flag that cannot be looked at: %q, err = %v", fp, err)
	}
}

// agy's own account is read without the plugin's state folder: a state
// folder that cannot be looked at refuses an account with a home of its
// own, and leaves agy's own on Linux as it is. A symbolic link to itself
// gives ELOOP on Linux and macOS; Windows, where links need a privilege,
// is skipped.
func TestAgyOwnAccountWithoutStateFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	defer func(was string) { goos = was }(goos)
	goos = "linux"
	for _, loop := range []string{"agy-bridge", "magpie-agy-bridge"} {
		h, home := agyFixture(t, "{}")
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		if err := os.Symlink(loop, filepath.Join(state, loop)); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, home, map[string]string{legacyToken: agySignIn("ya29.own", "1//own", testNow.Add(time.Hour), "d@example.com")})
		if fp, err := h.ConfirmIdentity(context.Background(), agyOwn); err != nil || fp != fingerprint("1//own") {
			t.Errorf("%s cannot be looked at: agy's own: %q, %v", loop, fp, err)
		}
		if fp, err := h.ConfirmIdentity(context.Background(), agyAccount); err == nil || errors.Is(err, fs.ErrNotExist) || fp != "" {
			t.Errorf("%s cannot be looked at: home: %q, %v", loop, fp, err)
		}
	}
}
