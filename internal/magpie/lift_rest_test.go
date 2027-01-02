package magpie

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
)

// liftReset is the reset of the tests, after the refusal of neonNotice.
var liftReset = time.Date(2027, 2, 1, 8, 0, 0, 0, time.UTC)

const (
	liftAccounts = `{"data":[{"provider":"agy-cli","id":"c","pin":"agy-cli/c","kind":"account","user":"c@example.com","on":true}]}`
	liftTold     = `{"models":["gemini-4-neon"]}`
)

// liftGateway is a fake gateway and the Host that reads it. Its answers
// are by method and path; hook, if set, runs before each answer.
type liftGateway struct {
	mu      sync.Mutex
	h       *Host
	answers map[string]string
	status  map[string]int
	hook    func(route string)
	asked   []string
}

func newLiftGateway(t *testing.T, notices map[string]any) *liftGateway {
	t.Helper()
	now = func() time.Time { return noticeAt }
	t.Cleanup(func() { now = time.Now })
	g := &liftGateway{h: noticeHost(t, notices), status: map[string]int{}, answers: map[string]string{
		"GET " + accountsPath: liftAccounts,
		"GET " + toldPath:     liftTold,
		"POST " + unrestPath:  `{"lifted":true}`,
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := r.Method + " " + r.URL.Path
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.asked = append(g.asked, route)
		hook, code, answer := g.hook, g.status[route], g.answers[route]
		g.mu.Unlock()
		switch route {
		case "GET " + toldPath:
			if q := r.URL.Query(); q.Get("agent") != "plugin:agy-cli" || q.Get("user") != "c@example.com" {
				t.Errorf("told query %s", r.URL.RawQuery)
			}
		case "POST " + unrestPath:
			if string(body) != `{"key":"`+neonKey+`"}` || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("unrest body %s", body)
			}
		}
		if hook != nil {
			hook(route)
		}
		if code != 0 {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(code)
		}
		io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	g.h.Addr = strings.TrimPrefix(srv.URL, "http://")
	return g
}

func (g *liftGateway) lift() (bool, error) {
	// Publish the fixture to the handler, and acquire its request log
	// after a completed answer. The timeout test never reads that log.
	g.mu.Lock()
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.mu.Unlock() }()
	return g.h.LiftAgyRest(context.Background(), noticeAccount, "gemini-4-neon", liftReset)
}

func (g *liftGateway) unrested() bool { return slices.Contains(g.asked, "POST "+unrestPath) }

func writeKept(t *testing.T, h *Host, name string, file any) {
	t.Helper()
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.ConfigDir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The rest of a quota refusal from before the reset is lifted after every
// check, by the key of its model alone.
func TestLiftAgyRest(t *testing.T) {
	g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
	lifted, err := g.lift()
	want := []string{"GET " + accountsPath, "GET " + toldPath, "POST " + unrestPath}
	if !lifted || err != nil || !slices.Equal(g.asked, want) {
		t.Fatalf("%v, %v, asked %v", lifted, err, g.asked)
	}
	g.answers["POST "+unrestPath] = `{"lifted":false}`
	if lifted, err := g.lift(); lifted || err != nil {
		t.Fatalf("not resting: %v, %v", lifted, err)
	}
}

// A refusal that is not a quota refusal of this model from before the
// reset, or an account out as a whole, is left alone without a request.
func TestLiftAgyRestNotices(t *testing.T) {
	const whole = "agy-cli@c@example.com"
	wholeOf := func(change map[string]any) map[string]any {
		n := neonNotice(map[string]any{"key": whole, "model": nil})
		for k, v := range change {
			if v == nil {
				delete(n, k)
			} else {
				n[k] = v
			}
		}
		return n
	}
	for name, c := range map[string]struct {
		change map[string]any
		whole  map[string]any
		rests  map[string]any
		lifts  bool
	}{
		"just before the reset":   {change: map[string]any{"at": "2027-02-01T07:59:59.999Z"}, lifts: true},
		"at the reset":            {change: map[string]any{"at": "2027-02-01T08:00:00Z"}},
		"after the reset":         {change: map[string]any{"at": "2027-02-01T08:30:00Z"}},
		"rate limit":              {change: map[string]any{"why": "rate"}},
		"another status":          {change: map[string]any{"status": 403}},
		"already over":            {change: map[string]any{"until": "2027-02-01T08:59:00Z"}},
		"no agent":                {change: map[string]any{"agent": nil}},
		"agent without plugin":    {change: map[string]any{"agent": "agy-cli"}},
		"no user":                 {change: map[string]any{"user": nil}},
		"another user":            {change: map[string]any{"user": "d@example.com"}},
		"whole account out":       {whole: wholeOf(nil)},
		"whole account, no time":  {whole: wholeOf(map[string]any{"until": nil})},
		"whole account, over":     {whole: wholeOf(map[string]any{"until": "2027-02-01T08:59:00Z"}), lifts: true},
		"whole account was rated": {whole: wholeOf(map[string]any{"why": "rate", "until": nil}), lifts: true},
		"model out of credit":     {rests: map[string]any{neonKey: map[string]any{"why": "credit", "by": "credit", "until": "2027-02-02T00:00:00Z"}}},
		"account disabled":        {rests: map[string]any{whole: map[string]any{"why": "restricted", "by": "disabled", "until": "2027-03-01T00:00:00Z"}}},
		"credit rest over":        {rests: map[string]any{neonKey: map[string]any{"why": "credit", "by": "credit", "until": "2027-01-20T00:00:00Z"}}, lifts: true},
		"another account's rest":  {rests: map[string]any{"agy-cli@d@example.com": map[string]any{"why": "credit", "until": "2027-02-02T00:00:00Z"}}, lifts: true},
	} {
		notices := map[string]any{neonKey: neonNotice(c.change)}
		if c.whole != nil {
			notices[whole] = c.whole
		}
		g := newLiftGateway(t, notices)
		if c.rests != nil {
			writeKept(t, g.h, restsFile, c.rests)
		}
		lifted, err := g.lift()
		if lifted != c.lifts || err != nil || !c.lifts && len(g.asked) != 0 {
			t.Errorf("%s: %v, %v, asked %v", name, lifted, err, g.asked)
		}
	}
}

// The gateway has to confirm the account and the model's rest.
func TestLiftAgyRestGatewayChecks(t *testing.T) {
	for name, c := range map[string]struct{ route, answer string }{
		"account off":         {"GET " + accountsPath, strings.Replace(liftAccounts, `"on":true`, `"on":false`, 1)},
		"account gone":        {"GET " + accountsPath, `{"data":[]}`},
		"account of another":  {"GET " + accountsPath, strings.Replace(liftAccounts, "c@example.com", "d@example.com", 1)},
		"nothing rests":       {"GET " + toldPath, `{"models":null}`},
		"another model rests": {"GET " + toldPath, `{"models":["gemini-3.5-flash"]}`},
		"whole account rests": {"GET " + toldPath, `{"models":["","gemini-4-neon"]}`},
		"told without models": {"GET " + toldPath, `{}`},
	} {
		g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
		g.answers[c.route] = c.answer
		if lifted, err := g.lift(); lifted || err != nil || g.unrested() {
			t.Errorf("%s: %v, %v, asked %v", name, lifted, err, g.asked)
		}
	}
}

// A refusal, or a rest for credit, that Magpie writes while the gateway is
// asked stops the unrest.
func TestLiftAgyRestReadsFilesAgain(t *testing.T) {
	for name, write := range map[string]func(g *liftGateway){
		"refused again": func(g *liftGateway) {
			writeKept(t, g.h, limitNoticesFile, map[string]any{neonKey: neonNotice(map[string]any{"at": "2027-02-01T08:59:59Z"})})
		},
		"another refusal before the reset": func(g *liftGateway) {
			writeKept(t, g.h, limitNoticesFile, map[string]any{neonKey: neonNotice(map[string]any{"at": "2027-02-01T07:00:00Z"})})
		},
		"lifted meanwhile": func(g *liftGateway) { writeKept(t, g.h, limitNoticesFile, map[string]any{}) },
		"out of credit": func(g *liftGateway) {
			writeKept(t, g.h, restsFile, map[string]any{neonKey: map[string]any{"why": "credit", "until": "2027-02-02T00:00:00Z"}})
		},
	} {
		g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
		g.hook = func(route string) {
			if route == "GET "+toldPath {
				write(g)
			}
		}
		if lifted, err := g.lift(); lifted || err != nil || g.unrested() {
			t.Errorf("%s: %v, %v, asked %v", name, lifted, err, g.asked)
		}
	}
}

// A failed call lifts nothing, follows no redirect, and its error names
// neither the account nor the gateway's words.
func TestLiftAgyRestErrors(t *testing.T) {
	const secret = `{"error":{"message":"secret words for c@example.com"}}`
	check := func(name string, g *liftGateway, status int) {
		t.Helper()
		lifted, err := g.lift()
		if lifted || err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "example.com") || host.StatusOf(err) != status {
			t.Errorf("%s: %v, %v", name, lifted, err)
		}
		if slices.ContainsFunc(g.asked, func(s string) bool { return strings.Contains(s, "elsewhere") }) {
			t.Errorf("%s: followed a redirect", name)
		}
	}
	for _, route := range []string{"GET " + accountsPath, "GET " + toldPath, "POST " + unrestPath} {
		for _, code := range []int{302, 307, 403, 404} {
			g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
			g.status[route], g.answers[route] = code, secret
			check(route, g, code)
		}
		g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
		g.answers[route] = `"secret c@example.com"`
		check(route+" malformed", g, 0)
	}
	g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
	writeKept(t, g.h, restsFile, []string{"secret"})
	check("rests of another format", g, 0)
	if len(g.asked) != 0 {
		t.Errorf("asked %v", g.asked)
	}
}

func TestLiftAgyRestTimeout(t *testing.T) {
	old := liftTimeout
	liftTimeout = 50 * time.Millisecond
	t.Cleanup(func() { liftTimeout = old })
	g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	g.hook = func(string) { <-release }
	if lifted, err := g.lift(); lifted || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v, %v", lifted, err)
	}
}

// Only a gateway on loopback is asked, and only for an agy-cli account, a
// bare model and a reset that has happened.
func TestLiftAgyRestArguments(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:3425": true, "localhost:3425": true, "[::1]:3425": true, ":3425": true, "0.0.0.0:3425": true, "http://127.0.0.1:3425": true,
		"": false, "192.168.1.2:3425": false, "example.com:3425": false, "https://127.0.0.1:3425": false, "http://127.0.0.1@example.com": false, "127.0.0.1.example.com:80": false,
	} {
		if got := (&Host{Addr: addr}).onLoopback(); got != want {
			t.Errorf("%q: %v", addr, got)
		}
	}
	g := newLiftGateway(t, map[string]any{neonKey: neonNotice(nil)})
	codex := host.Account{Pin: "codex/c", Provider: "codex", User: "c@example.com"}
	for name, c := range map[string]struct {
		account host.Account
		model   string
		before  time.Time
	}{
		"codex":               {codex, "gemini-4-neon", liftReset},
		"no user":             {host.Account{Pin: "agy-cli/c", Provider: "agy-cli"}, "gemini-4-neon", liftReset},
		"no model":            {noticeAccount, "", liftReset},
		"model with a prefix": {noticeAccount, "agy-cli/gemini-4-neon", liftReset},
		"no reset":            {noticeAccount, "gemini-4-neon", time.Time{}},
		"reset to come":       {noticeAccount, "gemini-4-neon", noticeAt.Add(time.Second)},
	} {
		if lifted, err := g.h.LiftAgyRest(context.Background(), c.account, c.model, c.before); lifted || err != nil {
			t.Errorf("%s: %v, %v", name, lifted, err)
		}
	}
	g.h.Addr = "192.0.2.1:3425"
	if lifted, err := g.lift(); lifted || err == nil {
		t.Errorf("not on loopback: %v, %v", lifted, err)
	}
	if len(g.asked) != 0 {
		t.Errorf("asked %v", g.asked)
	}
}
