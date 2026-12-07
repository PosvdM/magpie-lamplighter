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
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// savedLogin is one entry of logins.json (savedLogin in Magpie's
// internal/provider/logins.go). Auth is the agent's own credential blob,
// such as Codex's auth.json; only a Codex account's is read. A plugin's
// account has agent "plugin:<id>" and no Auth; Home is its key among the
// plugin's sign-ins (agy.go).
type savedLogin struct {
	ID    string          `json:"id"`
	Agent string          `json:"agent"`
	User  string          `json:"user"`
	Home  string          `json:"home"`
	Auth  json.RawMessage `json:"auth"`
}

// accountKey is how Magpie tells account names apart.
func accountKey(user string) string { return strings.ToLower(strings.TrimSpace(user)) }

// nameID is the id Magpie gives an account whose logins.json entry has no
// id of its own, and every plugin account (LoginID, loginID).
func nameID(agent, user string) string {
	sum := sha256.Sum256([]byte("magpie login\n" + agent + "\n" + accountKey(user)))
	return hex.EncodeToString(sum[:8])
}

// fingerprint is the first 8 bytes of the SHA-256 of secret, hex.
func fingerprint(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:8])
}

// readJSONFile decodes the file name in Magpie's configuration directory
// into out. A file that does not exist gives an error matching
// fs.ErrNotExist; one that does not decode wraps host.ErrFormat.
func (h *Host) readJSONFile(name string, out any) error {
	if h.ConfigDir == "" {
		return errors.New("找不到 Magpie 的配置目录")
	}
	b, err := os.ReadFile(filepath.Join(h.ConfigDir, name))
	if err != nil {
		return err
	}
	b = []byte(strings.TrimPrefix(string(b), "\ufeff"))
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s: %w: %v", name, host.ErrFormat, err)
	}
	return nil
}

// login is the logins.json entry of the account pin of provider.
// Magpie names a Codex or Claude account by its entry's id, else by
// nameID of the agent and name, and a plugin's account by nameID of the
// plugin's provider id and the name, whatever id its entry has
// (AccountIDs in internal/provider/account_models.go: LoginID looks for
// agent "<provider id>", which no plugin entry has).
//
// Magpie writes "null" for a list without accounts, which is read as
// one; an entry that is not an object wraps host.ErrFormat.
func (h *Host) login(provider, id string) (savedLogin, error) {
	var raw []json.RawMessage
	if err := h.readJSONFile("logins.json", &raw); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return savedLogin{}, errors.New("Magpie 配置目录中没有 logins.json")
		}
		return savedLogin{}, err
	}
	for i, entry := range raw {
		var l savedLogin
		if !isJSONObject(entry) || json.Unmarshal(entry, &l) != nil {
			return savedLogin{}, fmt.Errorf("logins.json: %w: entry %d is not a login", host.ErrFormat, i)
		}
		switch {
		case l.Agent == provider:
			own := l.ID
			if own == "" {
				own = nameID(l.Agent, l.User)
			}
			if strings.EqualFold(own, id) {
				return l, nil
			}
		case l.Agent == "plugin:"+provider:
			if strings.EqualFold(nameID(provider, l.User), id) {
				return l, nil
			}
		}
	}
	return savedLogin{}, fmt.Errorf("logins.json 中没有账号 %s/%s", provider, id)
}

// accountProvider is the Magpie provider id of account: its Provider,
// else the provider of its pin.
func accountProvider(account host.Account) string {
	if provider := strings.ToLower(strings.TrimSpace(account.Provider)); provider != "" {
		return provider
	}
	pinProvider, _, _ := strings.Cut(strings.TrimSpace(account.Pin), "/")
	return strings.ToLower(strings.TrimSpace(pinProvider))
}

// accountLogin is the Magpie provider id of account and its logins.json
// entry.
func (h *Host) accountLogin(account host.Account) (string, savedLogin, error) {
	pinProvider, id, ok := strings.Cut(strings.TrimSpace(account.Pin), "/")
	if !ok || pinProvider == "" || id == "" {
		return "", savedLogin{}, fmt.Errorf("账号 pin %q 不是 <服务>/<id>", account.Pin)
	}
	provider := accountProvider(account)
	l, err := h.login(provider, id)
	return provider, l, err
}

// Credential reads the credential of a Codex account from logins.json,
// with the proxy Magpie uses for it. Tokens are never refreshed here; one
// past its expiry is returned with Expired set. Other accounts have no
// credential, and no file is read for them: a Claude account's quota comes
// only from Magpie's gateway, and an agy-cli account's is not read at all,
// its sign-in only confirmed (ConfirmIdentity).
func (h *Host) Credential(ctx context.Context, account host.Account) (host.Credential, error) {
	if provider := accountProvider(account); provider != "codex" {
		return host.Credential{}, fmt.Errorf("不读取 %s 账号的凭证", provider)
	}
	provider, l, err := h.accountLogin(account)
	if err != nil {
		return host.Credential{}, err
	}
	cred, err := codexCredential(l.Auth)
	if err != nil {
		return host.Credential{}, err
	}
	if cred.ProxyURL, err = h.proxyFor(provider, l.User); err != nil {
		return host.Credential{}, err
	}
	cred.Provider, cred.ID, cred.Name = provider, account.Pin, account.Pin
	return cred, nil
}

// isJSONObject reports whether b is a JSON object, not null or another
// value.
func isJSONObject(b []byte) bool {
	t := strings.TrimSpace(string(b))
	return strings.HasPrefix(t, "{")
}

// codexCredential reads a Codex auth.json kept in logins.json. tokens
// without an access token is a sign-in Magpie imported from its refresh
// token alone: Expired, so the engine reads Magpie's kept quota. tokens
// with neither token wraps host.ErrFormat.
func codexCredential(auth json.RawMessage) (host.Credential, error) {
	var a struct {
		AuthMode string `json:"auth_mode"`
		Tokens   *struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			AccountID    string `json:"account_id"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(auth, &a); err != nil {
		return host.Credential{}, fmt.Errorf("logins.json 的 Codex 凭证：%w: %v", host.ErrFormat, err)
	}
	if strings.EqualFold(a.AuthMode, "apikey") {
		return host.Credential{}, errors.New("Codex 账号用 API key 登录，没有订阅额度")
	}
	if a.Tokens == nil {
		return host.Credential{}, fmt.Errorf("logins.json 的 Codex 凭证：%w: no tokens", host.ErrFormat)
	}
	t := a.Tokens
	if t.AccessToken == "" && t.RefreshToken == "" {
		return host.Credential{}, fmt.Errorf("logins.json 的 Codex 凭证：%w: tokens without access_token or refresh_token", host.ErrFormat)
	}
	cred := host.Credential{AccessToken: t.AccessToken, AccountID: t.AccountID}
	if cred.AccountID == "" {
		if claims, _ := jwtClaims(t.IDToken)["https://api.openai.com/auth"].(map[string]any); claims != nil {
			cred.AccountID, _ = claims["chatgpt_account_id"].(string)
		}
	}
	cred.Fingerprint = fingerprint(t.RefreshToken)
	if cred.Fingerprint == "" {
		cred.Fingerprint = fingerprint(t.AccessToken)
	}
	if t.AccessToken == "" {
		cred.Expired = true
	} else if exp, ok := jwtClaims(t.AccessToken)["exp"].(float64); ok && exp > 0 && !now().Before(time.Unix(int64(exp), 0)) {
		cred.Expired = true
	}
	cred.RenewedByRefresh = cred.Expired
	return cred, nil
}

// jwtClaims are the claims of a JWT, nil when it is not one.
func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(b, &claims) != nil {
		return nil
	}
	return claims
}
