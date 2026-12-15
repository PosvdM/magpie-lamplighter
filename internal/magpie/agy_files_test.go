package magpie

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

// The kept home of agy's own account is named as keptHome in agy-cli
// 0.1.262's signin.mjs names it: "own" and the first 24 hex digits of the
// SHA-256 of the trimmed, lower-case email. The value was computed with
// the plugin's own code (whoOf, then slice(0, 24)).
func TestAgyKeptHomeName(t *testing.T) {
	for _, email := range []string{"d@example.com", " D@Example.COM "} {
		if got := agyKeptHome("accounts", email); got != filepath.Join("accounts", "own5fe5806a804c99a33dd1dfb1") {
			t.Errorf("%q: %s", email, got)
		}
	}
}

// keptHome is the kept home of agyOwn, d@example.com, in agyFixture's
// state folder.
func keptHome(t *testing.T) string {
	t.Helper()
	return filepath.Join(os.Getenv("XDG_STATE_HOME"), "agy-bridge", "accounts", "own5fe5806a804c99a33dd1dfb1")
}

// The plugin runs agy's own account with agy's own sign-in while that
// names the account's email, else in its kept home while that holds a
// sign-in of this email that can be renewed (ownHome and keptFor in
// agy-cli 0.1.262); without one, the error of agy's own sign-in stands.
func TestAgyOwnKeptHome(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	kept := agySignIn("ya29.kept", "1//kept", testNow.Add(-time.Hour), "D@example.com")
	for _, c := range []struct {
		name, system string
		// own is agy's own token file on Linux, "-" for none.
		own, kept string
		want      string
		err       error
	}{
		{name: "own names the account", system: "linux", own: agySignIn("ya29.own", "1//own", testNow.Add(time.Hour), "d@example.com"), kept: kept, want: "1//own"},
		{name: "own signed in to another", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), "someone.else@example.org"), kept: kept, want: "1//kept"},
		{name: "own without id_token_email", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), ""), kept: kept, want: "1//kept"},
		{name: "no own file", system: "linux", own: "-", kept: kept, want: "1//kept"},
		{name: "keyring on macOS", system: "darwin", own: "-", kept: kept, want: "1//kept"},
		{name: "keyring on Windows", system: "windows", own: "-", kept: kept, want: "1//kept"},
		{name: "another, no kept home", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), "someone.else@example.org"), err: errAgyOtherAccount},
		{name: "unknown, no kept home", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), ""), err: errAgyUnproven},
		{name: "no own file, no kept home", system: "linux", own: "-", err: fs.ErrNotExist},
		{name: "keyring, no kept home", system: "darwin", own: "-", err: errAgyKeyring},
		{name: "kept without refresh token", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), "someone.else@example.org"),
			kept: agySignIn("ya29.kept", "", testNow.Add(time.Hour), "d@example.com"), err: errAgyOtherAccount},
		{name: "kept of another email", system: "darwin", own: "-", kept: agySignIn("ya29.kept", "1//kept", testNow.Add(time.Hour), "e@example.com"), err: errAgyKeyring},
		{name: "kept without id_token_email", system: "darwin", own: "-", kept: agySignIn("ya29.kept", "1//kept", testNow.Add(time.Hour), ""), err: errAgyKeyring},
		{name: "kept not JSON", system: "linux", own: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), "someone.else@example.org"), kept: "not json", err: host.ErrFormat},
		{name: "own not JSON", system: "linux", own: "not json", kept: kept, err: host.ErrFormat},
	} {
		h, home := agyFixture(t, "{}")
		goos = c.system
		if c.own != "-" {
			writeFiles(t, home, map[string]string{legacyToken: c.own})
		}
		if c.kept != "" {
			writeFiles(t, keptHome(t), map[string]string{legacyToken: c.kept})
		}
		fp, err := h.ConfirmIdentity(context.Background(), agyOwn)
		if c.err != nil {
			if !errors.Is(err, c.err) || fp != "" {
				t.Errorf("%s: %q, err = %v, want %v", c.name, fp, err, c.err)
			}
			continue
		}
		if err != nil || fp != fingerprint(c.want) {
			t.Errorf("%s: %q, %v; want %s", c.name, fp, err, c.want)
		}
	}
}

// agy's own sign-in signed out is agy's own all the same: the plugin runs
// the account there, so the kept home is not read.
func TestAgyOwnSignedOut(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	goos = "linux"
	h, home := agyFixture(t, "{}")
	writeFiles(t, home, map[string]string{legacyToken: agySignIn("", "", testNow.Add(time.Hour), "d@example.com")})
	writeFiles(t, keptHome(t), map[string]string{legacyToken: agySignIn("ya29.kept", "1//kept", testNow.Add(time.Hour), "d@example.com")})
	if fp, err := h.ConfirmIdentity(context.Background(), agyOwn); err == nil || !strings.Contains(err.Error(), "没有登录") || fp != "" {
		t.Fatalf("agy's own signed out: %q, %v", fp, err)
	}
}

// A kept sign-in on the unified track is read as agy reads it there.
func TestAgyOwnKeptUnified(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	goos = "windows"
	h, _ := agyFixture(t, "{}")
	writeFiles(t, keptHome(t), map[string]string{
		unifiedFlag:  "",
		unifiedToken: agySignIn("ya29.u", "1//unified", testNow.Add(time.Hour), "d@example.com"),
		legacyToken:  agySignIn("ya29.l", "1//legacy", testNow.Add(time.Hour), "d@example.com"),
	})
	if fp, err := h.ConfirmIdentity(context.Background(), agyOwn); err != nil || fp != fingerprint("1//unified") {
		t.Fatalf("kept on the unified track: %q, %v", fp, err)
	}
}

// The plugin keeps agy's own account only by its metadata.email: an entry
// without one, named by an email in logins.json, has no kept home.
func TestAgyOwnKeptOnlyByMetadataEmail(t *testing.T) {
	defer func(was string) { goos = was }(goos)
	goos = "linux"
	h, home := agyFixture(t, "{}")
	writeFiles(t, h.ConfigDir, map[string]string{"plugin-auth.json": `{"agy-cli":{"type":"api","key":"agy"}}`})
	writeFiles(t, home, map[string]string{legacyToken: agySignIn("ya29.o", "1//other", testNow.Add(time.Hour), "someone.else@example.org")})
	writeFiles(t, keptHome(t), map[string]string{legacyToken: agySignIn("ya29.kept", "1//kept", testNow.Add(time.Hour), "d@example.com")})
	if fp, err := h.ConfirmIdentity(context.Background(), agyOwn); !errors.Is(err, errAgyOtherAccount) || fp != "" {
		t.Fatalf("entry without metadata.email: %q, %v", fp, err)
	}
}
