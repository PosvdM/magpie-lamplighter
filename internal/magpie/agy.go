package magpie

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// agyCLI is Magpie's provider id of the agy-cli plugin.
const agyCLI = "agy-cli"

// The agy-cli plugin (@magpie-community/opencode-agy-cli-auth, read at
// version 0.1.151 of magpie-community/plugins) runs the agy CLI on each
// Google account. Magpie lists each account under logins.json with agent
// "plugin:agy-cli" and the account's key in plugin-auth.json as home, such
// as "agy-cli" or "agy-cli#k3x9a2"; host.js saves the plugin's sign-in
// there (signedInAs in index.mjs):
//
//   - {"type": "api", "key": "agy:<home>", "metadata": {"email", "agyHome": "<home>"}}
//     is an account with a home of its own, whose agy keeps its sign-in in
//     a file under <state>/accounts/<home>, where <state> is the plugin's
//     state folder (agyStateFolder; stateDir in account.mjs);
//   - {"type": "api", "key": "agy", "metadata": {"email"}} is agy's own
//     account: agy keeps it in the system keyring on macOS and Windows, and
//     in ~/.gemini/antigravity-cli on Linux without a keyring, such as
//     Magpie's Docker image. Lamplighter does not read a keyring, which can
//     ask the user for permission. The plugin may also run it in a kept
//     home of its own (agyOwnSignIn).
//
// In a home, agy reads one of two token files (readAgyToken). The plugin
// runs agy on its own ~/.gemini also through the folder agy-own in its
// state folder (gatewayFreeDir in gateway-free.mjs, when Antigravity's app
// has its gateway on), which links every entry of ~/.gemini but
// config/config.json: agy reads the same token file there, and
// Lamplighter reads it in ~/.gemini.
//
// The gateway sends an agy-cli account's requests through agy, with
// whichever Google account agy is signed in to. Before ignition, the
// engine has the sign-in confirmed (ConfirmIdentity) from these local
// files alone: nothing here sends a request, and the tokens read serve
// only to tell one sign-in from another (agyFingerprint). They leave this
// file only as that fingerprint.
//
// Any other entry wraps host.ErrFormat: the default token file is read only
// for an entry known to be agy's own, as it holds whichever account agy
// itself is signed in to. Its sign-in is confirmed only when the file's
// id_token_email, which agy writes at sign-in (emailOf in the plugin's
// signin.mjs), is the entry's email, or else by the plugin's kept copy of
// the account's sign-in (agyOwnSignIn). A home's file belongs to its
// account alone; it is refused only when both emails are known and differ.
//
// The refusals, and agy's own account in a keyring, wrap host.ErrIdentity,
// and the engine does not ignite the account. The entry's email is written
// only by a sign-in through Magpie; signing in to agy again does not add
// it.

// goos is runtime.GOOS; tests replace it.
var goos = runtime.GOOS

var agyHomeID = regexp.MustCompile(`^[a-z0-9]{8,32}$`)

// identityError is an error that wraps host.ErrIdentity: the sign-in read
// for an agy-cli account cannot be told to be that account's.
type identityError string

func (e identityError) Error() string { return string(e) }

func (identityError) Is(target error) bool { return target == host.ErrIdentity }

// errAgyKeyring is returned for agy's own account where agy keeps its
// sign-in in the system keyring and the plugin keeps no copy of it
// (agyOwnSignIn). Without reading it, the account agy is signed in to now
// cannot be confirmed. The plugin's "添加另一个 Google
// 账号" signs in in a home of its own, whose file Lamplighter reads.
var errAgyKeyring error = identityError("这个 Antigravity 账号是 agy 自己登录的账号，凭证在系统钥匙串中，Lamplighter 不读取钥匙串，无法确认 agy 当前登录的账号；在 Magpie 中用“添加另一个 Google 账号”重新添加该账号后即可点火")

// errAgyOtherAccount is returned when agy's token file is signed in to
// another Google account than the agy-cli account.
var errAgyOtherAccount error = identityError("agy 的凭证属于另一个 Google 账号")

// errAgyUnproven is returned when it cannot be told whether agy's default
// token file is signed in to agy's own account.
var errAgyUnproven error = identityError("无法确认 agy 当前登录的是这个 Google 账号")

// notFound is a file that does not exist, with a text of its own; it
// wraps fs.ErrNotExist.
type notFound string

func (e notFound) Error() string { return string(e) }

func (notFound) Is(target error) bool { return target == fs.ErrNotExist }

// The agy-cli plugin's state folder under XDG_STATE_HOME, and its name
// before plugin 0.1.258 (STATE_DIR and OLD_STATE_DIR in account.mjs, read
// at plugin 0.1.262).
const (
	agyStateDir    = "agy-bridge"
	agyOldStateDir = "magpie-agy-bridge"
)

// agyStateFolder is the agy-cli plugin's state folder under base, chosen
// by folder as the plugin's stateDir chooses it: agyStateDir while it
// exists, else agyOldStateDir while that exists, which the plugin uses
// where it cannot rename it. With both there, only agyStateDir is read,
// as the plugin reads only it: a sign-in left in the old folder may be
// stale. With neither, it is agyStateDir, whose token file is then not
// found. An error other than a folder that does not exist is returned.
func agyStateFolder(base string) (string, error) {
	dir := filepath.Join(base, agyStateDir)
	switch _, err := os.Stat(dir); {
	case err == nil:
		return dir, nil
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	old := filepath.Join(base, agyOldStateDir)
	switch _, err := os.Stat(old); {
	case err == nil:
		return old, nil
	case errors.Is(err, fs.ErrNotExist):
		return dir, nil
	default:
		return "", err
	}
}

// agyTokenFiles are the token files agy in home reads, the one it reads
// first: agy 1.5.30 and later sign in on a "unified" track, whose sign-in
// is the legacy file's name with "-unified", and read it first while the
// empty flag file, the legacy name with "-unified-session", is there. The
// order is tokenFiles in the plugin's account.mjs (plugin 0.1.262, commit
// 972fa51b of magpie-community/plugins, after agy's slottedTokenStorage).
// A flag that cannot be looked at is an error, as which file agy reads is
// not known.
func agyTokenFiles(home string) ([]string, error) {
	legacy := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	unified := legacy + "-unified"
	switch _, err := os.Stat(legacy + "-unified-session"); {
	case err == nil:
		return []string{unified, legacy}, nil
	case errors.Is(err, fs.ErrNotExist):
		return []string{legacy, unified}, nil
	default:
		return nil, err
	}
}

// readAgyToken reads the sign-in agy in home reads, as readTokenText in
// the plugin's account.mjs does: the first of agyTokenFiles, else the
// other one while the first does not exist. So with the flag there and no
// unified file, the legacy file is read, as the plugin reads it; the
// plugin writes the unified file before the flag (writeTokenText), and
// leaves the other file as it is. With neither file there, the error is
// fs.ErrNotExist; a file that cannot be read for another reason is an
// error, and the other one is not read in its place.
func readAgyToken(home string) ([]byte, error) {
	files, err := agyTokenFiles(home)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if !errors.Is(err, fs.ErrNotExist) {
			return b, err
		}
	}
	return nil, fs.ErrNotExist
}

// agyKeptHome is the folder in which the plugin keeps a copy of agy's own
// sign-in of the account email: "own" and the first 24 hex digits of the
// SHA-256 of the email, trimmed and in lower case (keptHome and whoOf in
// the plugin's signin.mjs), under accounts.
func agyKeptHome(accounts, email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return filepath.Join(accounts, "own"+hex.EncodeToString(sum[:])[:24])
}

// agyFile is where agy keeps the sign-in of an agy-cli account.
type agyFile struct {
	// home is the folder whose .gemini agy reads: the account's own home,
	// or the user's home for agy's own account; "" where agy keeps its
	// own sign-in in the system keyring.
	home string
	// own is agy's own account: home's file holds whichever account agy
	// is signed in to now.
	own bool
	// email is the account's Google email as Magpie keeps it, "" when
	// Magpie has none.
	email string
	// kept is the kept home of agy's own account (agyKeptHome), "" when
	// the entry has no metadata.email, as the plugin then keeps none.
	kept string
	// keptEmail is the entry's metadata.email, whose sign-in kept holds.
	keptEmail string
}

// agyTokenFile is where agy keeps the sign-in of the agy-cli account l,
// kept at l.Home in plugin-auth.json.
func (h *Host) agyTokenFile(l savedLogin) (agyFile, error) {
	var auth map[string]json.RawMessage
	if err := h.readJSONFile("plugin-auth.json", &auth); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return agyFile{}, notFound("Magpie 配置目录中没有 plugin-auth.json")
		}
		return agyFile{}, err
	}
	key := l.Home
	if key == "" {
		return agyFile{}, fmt.Errorf("logins.json 的 agy-cli 账号：%w: no home", host.ErrFormat)
	}
	raw, ok := auth[key]
	if !ok {
		return agyFile{}, errors.New("plugin-auth.json 中没有这个 agy-cli 账号")
	}
	var entry struct {
		Type     string         `json:"type"`
		Key      string         `json:"key"`
		Metadata map[string]any `json:"metadata"`
	}
	if !isJSONObject(raw) {
		return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: not an object", host.ErrFormat)
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: %v", host.ErrFormat, err)
	}
	if entry.Type != "api" {
		return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: type is not api", host.ErrFormat)
	}
	home := ""
	if v, ok := entry.Metadata["agyHome"]; ok {
		s, isString := v.(string)
		if !isString || !agyHomeID.MatchString(s) {
			return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: agyHome is not a home id", host.ErrFormat)
		}
		home = s
	}
	switch {
	case home != "" && entry.Key != "agy:"+home:
		return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: key does not name agyHome", host.ErrFormat)
	case home == "" && entry.Key != "agy":
		return agyFile{}, fmt.Errorf("plugin-auth.json 中这个 agy-cli 账号的条目：%w: neither agy's own account nor one with an agyHome", host.ErrFormat)
	}
	// The plugin names the account by its email in metadata, and Magpie
	// lists it by that name.
	email, _ := entry.Metadata["email"].(string)
	email = strings.TrimSpace(email)
	if email == "" {
		email = emailOf(l.User)
	}
	// The plugin keeps a copy of agy's own account only by the email in
	// metadata (accountOfAuth in index.mjs), never by Magpie's name.
	keptEmail, _ := entry.Metadata["email"].(string)
	keptEmail = strings.TrimSpace(keptEmail)
	if home == "" && keptEmail == "" {
		return h.agyOwnFile(agyFile{own: true, email: email})
	}
	// The plugin takes XDG_STATE_HOME as it is, else ~/.local/state. A
	// relative one depends on the plugin's working directory, which is
	// not known here, so ~/.local/state is read in its place.
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return agyFile{}, err
		}
		state = filepath.Join(userHome, ".local", "state")
	}
	folder, err := agyStateFolder(state)
	if err != nil {
		return agyFile{}, err
	}
	accounts := filepath.Join(folder, "accounts")
	if home != "" {
		return agyFile{home: filepath.Join(accounts, home), email: email}, nil
	}
	return h.agyOwnFile(agyFile{own: true, email: email, kept: agyKeptHome(accounts, keptEmail), keptEmail: keptEmail})
}

// agyOwnFile completes f, agy's own account, with the user's home, where
// agy keeps its sign-in on Linux; on macOS and Windows it is in the
// keyring, and f.home stays "".
func (h *Host) agyOwnFile(f agyFile) (agyFile, error) {
	if goos == "darwin" || goos == "windows" {
		return f, nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return agyFile{}, err
	}
	f.home = userHome
	return f, nil
}

// belongs checks that the sign-in in f, whose id_token_email is signedIn,
// is f's account. agy's default file must name the account's email; a
// home's file is refused only when it names another one. Emails are told
// apart case-insensitively, and an error shows only the last two
// characters of the other account's name.
func (f agyFile) belongs(signedIn string) error {
	signedIn = strings.TrimSpace(signedIn)
	if f.email != "" && signedIn != "" && !strings.EqualFold(f.email, signedIn) {
		if f.own {
			return fmt.Errorf("%w（%s）：agy 已改登其他账号，在 agy 中改回这个账号登录，或在 Magpie 中用“添加另一个 Google 账号”重新添加这个账号", errAgyOtherAccount, maskEmail(signedIn))
		}
		return fmt.Errorf("%w（%s）：需要在 Magpie 中重新登录这个账号", errAgyOtherAccount, maskEmail(signedIn))
	}
	if !f.own {
		return nil
	}
	switch {
	case f.email == "":
		return fmt.Errorf("%w：Magpie 没有记下这个账号的邮箱，在 agy 中重新登录不能补上，需在 Magpie 中用“添加另一个 Google 账号”重新添加这个账号", errAgyUnproven)
	case signedIn == "":
		return fmt.Errorf("%w：agy 的凭证文件没有记下所属账号（id_token_email），需在 Magpie 中用“添加另一个 Google 账号”重新添加这个账号", errAgyUnproven)
	}
	return nil
}

// agyStored is agy's stored sign-in, as go-keyring writes it.
type agyStored struct {
	Token *struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		// Expiry is RFC 3339, as Go writes a time.Time; Go's zero time
		// is a token that does not end.
		Expiry *string `json:"expiry"`
	} `json:"token"`
	// IDTokenEmail is the Google account agy signed in to, which agy
	// takes from the sign-in's ID token.
	IDTokenEmail string `json:"id_token_email"`
}

// parseAgyStored reads agy's token file: JSON, or JSON behind
// go-keyring's "go-keyring-base64:" or "go-keyring-encoded:" prefix. A
// file of another shape wraps host.ErrFormat and quotes no value.
func parseAgyStored(b []byte) (agyStored, error) {
	text := strings.TrimSpace(string(b))
	switch {
	case strings.HasPrefix(text, "go-keyring-base64:"):
		d, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(text, "go-keyring-base64:"))
		if err != nil {
			return agyStored{}, fmt.Errorf("%w: %v", host.ErrFormat, err)
		}
		text = string(d)
	case strings.HasPrefix(text, "go-keyring-encoded:"):
		d, err := hex.DecodeString(strings.TrimPrefix(text, "go-keyring-encoded:"))
		if err != nil {
			return agyStored{}, fmt.Errorf("%w: %v", host.ErrFormat, err)
		}
		text = string(d)
	}
	var s agyStored
	if err := json.Unmarshal([]byte(text), &s); err != nil {
		return agyStored{}, fmt.Errorf("%w: %v", host.ErrFormat, err)
	}
	if s.Token == nil {
		return agyStored{}, fmt.Errorf("%w: no token", host.ErrFormat)
	}
	if s.Token.Expiry == nil {
		return agyStored{}, fmt.Errorf("%w: token without expiry", host.ErrFormat)
	}
	if _, err := time.Parse(time.RFC3339Nano, *s.Token.Expiry); err != nil {
		// The value is left out: the file is a credential.
		return agyStored{}, fmt.Errorf("%w: token expiry is not RFC 3339", host.ErrFormat)
	}
	return s, nil
}

// agySignIn reads agy's sign-in of the agy-cli account l from local files
// alone, and refuses one that is not l's (agyFile.belongs).
func (h *Host) agySignIn(l savedLogin) (agyStored, error) {
	file, err := h.agyTokenFile(l)
	if err != nil {
		return agyStored{}, err
	}
	if file.own {
		return agyOwnSignIn(file)
	}
	s, err := readAgyStored(file.home)
	if err != nil {
		return agyStored{}, err
	}
	if err := file.belongs(s.IDTokenEmail); err != nil {
		return agyStored{}, err
	}
	return s, nil
}

// readAgyStored reads the sign-in agy in home reads (readAgyToken), which
// must be signed in.
func readAgyStored(home string) (agyStored, error) {
	b, err := readAgyToken(home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return agyStored{}, notFound("找不到 agy 的凭证文件，账号可能已在 Magpie 中退出登录")
		}
		return agyStored{}, err
	}
	s, err := parseAgyStored(b)
	if err != nil {
		return agyStored{}, fmt.Errorf("agy 的凭证文件：%w", err)
	}
	if s.Token.AccessToken == "" && s.Token.RefreshToken == "" {
		return agyStored{}, errors.New("agy 没有登录这个账号")
	}
	return s, nil
}

// agyOwnSignIn reads the sign-in with which the plugin runs agy's own
// account f, chosen as ownHome and ownChoice in the plugin's index.mjs
// choose it. agy's own sign-in serves while it names the account's email.
// Otherwise, when agy is signed in to another account, its sign-in does
// not say whose it is, or the plugin cannot read it (a keyring
// Lamplighter does not read, or no file), the plugin runs the account in
// its kept home while that holds a sign-in of this email that can be
// renewed (keptFor in signin.mjs); a kept home only ever holds that
// account's sign-in, so it is confirmed there. Without one, the error of
// agy's own sign-in stands. A file of agy's own that cannot be read or
// parsed, other than one that does not exist, is an error, and the kept
// home is not read in its place; agy's own signed out is agy's own as
// well. A kept home's file that cannot be read or parsed is an error,
// where the plugin would take it as none.
func agyOwnSignIn(f agyFile) (agyStored, error) {
	own := errAgyKeyring
	if f.home != "" {
		s, err := readAgyStored(f.home)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			own = err
		case err != nil:
			return agyStored{}, err
		default:
			if own = f.belongs(s.IDTokenEmail); own == nil {
				return s, nil
			}
		}
	}
	if f.kept == "" {
		return agyStored{}, own
	}
	b, err := readAgyToken(f.kept)
	if errors.Is(err, fs.ErrNotExist) {
		return agyStored{}, own
	}
	if err != nil {
		return agyStored{}, fmt.Errorf("agy-cli 插件为这个账号保留的凭证：%w", err)
	}
	s, err := parseAgyStored(b)
	if err != nil {
		return agyStored{}, fmt.Errorf("agy-cli 插件为这个账号保留的凭证：%w", err)
	}
	if s.Token.RefreshToken == "" || strings.ToLower(strings.TrimSpace(s.IDTokenEmail)) != strings.ToLower(f.keptEmail) {
		return agyStored{}, own
	}
	return s, nil
}

// agyFingerprint is the fingerprint of the sign-in s: of its refresh
// token, else of its access token.
func agyFingerprint(s agyStored) string {
	if fp := fingerprint(s.Token.RefreshToken); fp != "" {
		return fp
	}
	return fingerprint(s.Token.AccessToken)
}

// ConfirmIdentity implements host.IdentityChecker. The gateway sends an
// agy-cli account's requests with whichever Google account its agy is
// signed in to; the sign-in is read from local files alone and must be
// the account's (agyFile.belongs). Codex and Claude requests use the
// account's own sign-in, which needs no check: they return "" and nil
// without reading any file. Any error means the account is not confirmed.
func (h *Host) ConfirmIdentity(_ context.Context, account host.Account) (string, error) {
	if accountProvider(account) != agyCLI {
		return "", nil
	}
	_, l, err := h.accountLogin(account)
	if err != nil {
		return "", err
	}
	s, err := h.agySignIn(l)
	if err != nil {
		return "", err
	}
	return agyFingerprint(s), nil
}
