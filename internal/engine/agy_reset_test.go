package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/magpie"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

const resetNeon = "gemini-4-neon"

// Agy Reset often gives only an announcement time and the model family.
func geminiPost(at time.Time) notify.ResetRecord {
	return notify.ResetRecord{"kind": "reset_completed", "id": "p1", "signalId": "s1", "resetType": "global", "confidence": .99, "announcedAt": at.UTC().Format(time.RFC3339Nano), "completedAt": nil, "effectiveAt": nil, "scope": map[string]any{"plans": []any{"unknown"}, "windows": []any{"unknown"}, "modelScope": "gemini"}}
}

type resetTestHost struct {
	*noticeHost
	lifts  []string
	onLift func(context.Context) (bool, error)
}

func (h *resetTestHost) LiftAgyRest(ctx context.Context, a host.Account, m string, before time.Time) (bool, error) {
	h.lifts = append(h.lifts, a.Pin+"/"+m)
	if h.onLift != nil {
		return h.onLift(ctx)
	}
	return true, nil
}

func setupReset(t *testing.T) (*Engine, *resetTestHost, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2027, 1, 2, 6, 50, 0, 0, shanghai)}
	n, e := noticeEngine(t, c)
	h := &resetTestHost{noticeHost: n}
	e.host = h
	h.listModels = func() ([]string, error) {
		return []string{"agy-cli/" + resetNeon, "agy-cli/claude-sonnet-4-6", "agy-cli/gemini-4-image", "other/gemini-3.5-flash"}, nil
	}
	cfg := e.config()
	cfg.Ignition.AgyReset = true
	e.Configure(cfg, nil)
	e.newAgyResets(nil, c.t.Add(-time.Hour))
	return e, h, c
}

func resetPass(e *Engine, r ...notify.ResetRecord) {
	e.igniteAgyResets(context.Background(), e.config(), e.newAgyResets(r, e.now()))
}

func TestAgyResetOnlyOldModelOnce(t *testing.T) {
	e, h, c := setupReset(t)
	r := geminiPost(c.t.Add(-2 * time.Minute))
	h.onLift = func(context.Context) (bool, error) {
		// A crash after unrest but before the reply must not replay it.
		st, _, err := e.stateFile.Load()
		if err != nil || st.AgyIgnition == nil || !slices.Contains(st.AgyIgnition.Seen, "s1") {
			t.Fatalf("claim not durable: %v %+v", err, st)
		}
		return true, nil
	}
	resetPass(e, r, r)
	resetPass(e, r)
	r["announcedAt"], r["id"] = c.t.Format(time.RFC3339), "p2"
	resetPass(e, r)
	if !slices.Equal(h.lifts, []string{"4/" + resetNeon}) || len(h.executed) != 1 || h.executed[0].Account != "4" || h.executed[0].Model != "agy-cli/"+resetNeon || len(h.refreshed) > 0 {
		t.Fatalf("lifts %v, requests %+v, refreshed %v", h.lifts, h.executed, h.refreshed)
	}
	if got := eventsOf(e, "ignite"); len(got) != 1 || got[0].Params["agy_reset"] != "1" || agyView(t, e).LastSuccess.IsZero() {
		t.Fatalf("events %+v, view %+v", e.events, agyView(t, e))
	}
	if len(eventsOf(e, "reset")) != 0 || len(e.groups[agyGemini].Windows) != 0 {
		t.Fatal("a reply invented a reading")
	}
	other, _ := newTestEngineIn(t, h.fakeHost, c, e.dataDir)
	if len(other.newAgyResets([]notify.ResetRecord{r}, c.t)) != 0 {
		t.Fatal("replayed after restart")
	}
}

func TestAgyResetSignalGuards(t *testing.T) {
	for name, change := range map[string]func(notify.ResetRecord){
		"schedule":      func(r notify.ResetRecord) { r["kind"] = "reset_scheduled"; r["scheduleState"] = "fulfilled" },
		"unknown kind":  func(r notify.ResetRecord) { delete(r, "kind") },
		"banked":        func(r notify.ResetRecord) { r["resetType"] = "banked" },
		"unknown scope": func(r notify.ResetRecord) { r["scope"].(map[string]any)["modelScope"] = "unknown" },
		"third party":   func(r notify.ResetRecord) { r["scope"].(map[string]any)["modelScope"] = "third_party" },
		"other plan":    func(r notify.ResetRecord) { r["scope"].(map[string]any)["plans"] = []any{"ultra"} },
		"other model": func(r notify.ResetRecord) {
			s := r["scope"].(map[string]any)
			s["modelScope"] = "named"
			s["modelIds"] = []any{"gemini-4", "gemini-4-image", "other/gemini-4-neon"}
		},
		"malformed scope": func(r notify.ResetRecord) { r["scope"] = []any{} },
		"confidence":      func(r notify.ResetRecord) { r["confidence"] = .45 },
		"future":          func(r notify.ResetRecord) { r["completedAt"] = "2027-01-02T07:00:00+08:00" },
		"invalid time":    func(r notify.ResetRecord) { r["completedAt"] = "?" },
		"empty time":      func(r notify.ResetRecord) { r["effectiveAt"] = "" },
		"old completion":  func(r notify.ResetRecord) { r["completedAt"] = "2027-01-01T00:00:00Z" },
	} {
		t.Run(name, func(t *testing.T) {
			e, h, c := setupReset(t)
			r := geminiPost(c.t)
			change(r)
			resetPass(e, r)
			if len(h.lifts) != 0 || len(h.executed) != 0 {
				t.Fatalf("lifts %v, sent %v", h.lifts, h.executed)
			}
		})
	}
}

func TestAgyResetAccountGuards(t *testing.T) {
	for _, test := range []string{"disabled", "provider disabled", "group disabled", "other model", "suspended", "identity", "recently empty", "different window", "state write", "read error", "not lifted", "lost response", "withdrawn", "identity changed", "unlisted"} {
		t.Run(test, func(t *testing.T) {
			e, h, c := setupReset(t)
			r := geminiPost(c.t.Add(-time.Minute))
			cfg := e.config()
			p := cfg.Provider("antigravity")
			want := 0
			switch test {
			case "disabled":
				cfg.Ignition.Enabled = false
			case "provider disabled":
				p.Ignite = false
			case "group disabled":
				p.Groups = []string{}
			case "other model":
				p.Model = "gemini-3.5-flash"
			case "suspended":
				e.state.Credential("4").Reason = "suspended"
			case "identity":
				delete(h.files, "4")
			case "recently empty":
				setKept(h.fakeHost, agyCard(c.t, 0))
				e.pollKept(context.Background())
			case "different window":
				setKept(h.fakeHost, agyCard(c.t.Add(-time.Hour), 0))
				e.pollKept(context.Background())
				r["scope"].(map[string]any)["windows"] = []any{"weekly"}
			case "state write":
				e.stateFile = &store.StateFile{Path: t.TempDir()}
			case "read error":
				h.err = errors.New("notice file invalid")
			case "unlisted":
				h.listModels = func() ([]string, error) { return nil, errors.New("unavailable") }
			default:
				want = 1
				h.onLift = func(ctx context.Context) (bool, error) {
					switch test {
					case "lost response":
						return false, context.DeadlineExceeded
					case "withdrawn":
						cfg.Ignition.AgyReset = false
						e.Configure(cfg, nil)
						if ctx.Err() == nil {
							t.Fatal("lift not withdrawn")
						}
					case "identity changed":
						delete(h.files, "4")
					default:
						return false, nil
					}
					return true, nil
				}
			}
			cfg.Providers["antigravity"] = p
			e.Configure(cfg, nil)
			resetPass(e, r)
			resetPass(e, r)
			if len(h.lifts) != want || len(h.executed) != 0 {
				t.Fatalf("lifts %v, sent %v", h.lifts, h.executed)
			}
		})
	}
}

func TestAgyResetFailureDoesNotRetryAtSameSlot(t *testing.T) {
	e, h, c := setupReset(t)
	c.add(10 * time.Minute)
	h.execute = func(host.ModelRequest) (host.ModelResponse, error) {
		return host.ModelResponse{StatusCode: 429}, &host.Error{Status: 429, Message: "quota exhausted"}
	}
	r := geminiPost(c.t)
	resetPass(e, r)
	c.add(5 * time.Minute)
	e.performDue(context.Background(), e.config())
	if got := eventsOf(e, "ignite_failed"); len(got) != 1 || got[0].Params["agy_reset"] != "1" || got[0].Params["retry_seconds"] != "" || len(h.executed) != 1 {
		t.Fatalf("events %+v requests %d", e.events, len(h.executed))
	}
	c.add(5 * time.Hour)
	if !e.performDue(context.Background(), e.config()) || len(h.executed) != 2 {
		t.Fatal("next scheduled ignition was lost")
	}
}

// The delivery switch has no authority to lift a rest. With forwarding off
// the extra request also leaves the notification baseline alone.
func TestAgyResetFeedIndependent(t *testing.T) {
	e, h, c := setupReset(t)
	e.state.AgyIgnition = nil
	cfg := e.config()
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		post := geminiPost(time.Date(2027, 1, 2, 6, 48+5*int(n-1), 0, 0, shanghai))
		post["signalId"] = fmt.Sprintf("s%d", n)
		b, _ := json.Marshal(post)
		fmt.Fprintf(w, `{"ok":true,"data":{"items":[%s]}}`, b)
	}))
	defer server.Close()
	feeds := resetFeeds(c.t)
	feeds[1].source.RecordsURL = server.URL
	poll := func() {
		e.Configure(cfg, nil)
		e.igniteAgyResets(t.Context(), cfg, e.pollResetFeeds(t.Context(), cfg, feeds, c.t))
		c.add(5 * time.Minute)
	}
	if got := nextFeed(cfg, feeds); !got.Equal(c.t) {
		t.Fatal(got)
	}
	poll()
	if len(h.lifts) > 0 {
		t.Fatal("first read fired")
	}
	poll()
	if len(h.lifts) != 1 || e.state.AgyReset != nil {
		t.Fatalf("lifts %v, forwarding %+v", h.lifts, e.state.AgyReset)
	}
	cfg.Ignition.AgyReset = false
	poll()
	if count.Load() != 2 || !nextFeed(cfg, feeds).IsZero() {
		t.Fatal("disabled feed read")
	}
	cfg.AgyResetUpdates.Enabled = true
	poll()
	if e.state.AgyReset == nil || len(h.lifts) != 1 {
		t.Fatal("forwarding alone ignited")
	}
	cfg.Ignition.AgyReset = true
	poll()
	if len(h.lifts) != 1 || count.Load() != 4 {
		t.Fatal("replayed or fetched twice on re-enable")
	}
}

// Real host and engine, isolated files, model, and gateway. The announcement
// is later than both refusals, but one refusal is newer than the actual reset.
func TestAgyResetGateway(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	before := now.Add(-5 * time.Minute)
	dir := agyEgressFiles(t)
	entries := map[string]any{}
	for model, at := range map[string]time.Time{resetNeon: before.Add(-time.Hour), "gemini-3.5-flash": before.Add(time.Minute)} {
		key := "agy-cli@" + agyEgressUser + "/" + model
		entries[key] = map[string]any{"agent": "plugin:agy-cli", "user": agyEgressUser, "key": key, "model": model, "why": "quota", "status": 429, "at": at, "until": now.Add(96 * time.Hour)}
	}
	b, _ := json.Marshal(entries)
	if err := os.WriteFile(filepath.Join(dir, "limit-notices.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	var lifts, fires atomic.Int32
	pin := agyEgressPin()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/magpie/accounts":
			fmt.Fprintf(w, `{"data":[{"provider":"agy-cli","id":%q,"pin":%q,"kind":"account","user":%q,"on":true}]}`, strings.TrimPrefix(pin, "agy-cli/"), pin, agyEgressUser)
		case "GET /v1/magpie/quotas":
			if r.URL.Query().Get("kept") != "1" {
				t.Error("not kept")
			}
			fmt.Fprintf(w, `{"data":[{"provider":"agy-cli","kind":"subscription","user":%q,"error":"agy's usage command reports that this account is not eligible for Antigravity, while agy acp names a tier for it"}]}`, agyEgressUser)
		case "GET /v1/models":
			io.WriteString(w, `{"data":[{"id":"agy-cli/gemini-3.5-flash"},{"id":"agy-cli/gemini-4-neon"}]}`)
		case "GET /v1/magpie/told":
			io.WriteString(w, `{"models":["gemini-4-neon","gemini-3.5-flash"]}`)
		case "POST /v1/magpie/unrest":
			body, _ := io.ReadAll(r.Body)
			if string(body) != `{"key":"agy-cli@c@example.com/gemini-4-neon"}` {
				t.Errorf("unrest %s", body)
			}
			lifts.Add(1)
			io.WriteString(w, `{"lifted":true}`)
		case "POST /v1/chat/completions":
			var msg struct{ Model string }
			if json.NewDecoder(r.Body).Decode(&msg) != nil || msg.Model != "agy-cli/"+resetNeon || r.Header.Get("X-Magpie-Account") != pin || lifts.Load() != 1 {
				t.Errorf("wrong ignition %v", msg)
			}
			fires.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: [DONE]\n\n")
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	guard := useGatewayGuard(t, server.Listener.Addr().String())
	e := New(Options{Host: &magpie.Host{Addr: server.URL, ConfigDir: dir}, DataDir: t.TempDir(), Now: func() time.Time { return now }})
	cfg := config.Default()
	cfg.Ignition.Enabled = true
	cfg.Ignition.AgyReset = true
	e.Configure(cfg, nil)
	monitorAgy(e)
	cfg = e.config()
	if err := e.openStores(cfg); err != nil {
		t.Fatal(err)
	}
	e.applyRuntimeConfig(cfg)
	e.poll(ctx, cfg, now, "", false)
	e.pollKept(ctx)
	e.newAgyResets(nil, now.Add(-time.Hour))
	post := geminiPost(now)
	post["completedAt"] = before.Format(time.RFC3339)
	resetPass(e, post)
	resetPass(e, post)
	if lifts.Load() != 1 || fires.Load() != 1 || len(guard.addrs()) != 0 || len(eventsOf(e, "ignite")) != 1 {
		t.Fatalf("lifts %d, fires %d, events %+v, refused %v", lifts.Load(), fires.Load(), e.events, guard.addrs())
	}
}

// A later post about an earlier reset of a different pool is still useful.
// The scheduled model picker need not pick the model that is resting.
func TestAgyResetOutOfOrder(t *testing.T) {
	e, h, c := setupReset(t)
	const thinking = "claude-opus-4-6-thinking"
	cfg := e.config()
	p := cfg.Provider("antigravity")
	p.Groups = []string{"Gemini", "Claude / GPT"}
	cfg.Providers["antigravity"] = p
	e.Configure(cfg, nil)
	h.listModels = func() ([]string, error) {
		return []string{"agy-cli/" + resetNeon, "agy-cli/" + thinking, "agy-cli/" + thinking}, nil
	}
	h.notices["4"] = append(h.notices["4"], host.LimitNotice{Model: thinking, Until: c.t.Add(time.Hour)})
	gemini := geminiPost(c.t.Add(-time.Minute))
	third := geminiPost(c.t.Add(-5 * time.Minute))
	third["signalId"] = "s2"
	third["scope"].(map[string]any)["modelScope"] = "third_party"
	resetPass(e, gemini)
	c.add(5 * time.Minute)
	resetPass(e, third, gemini)
	resetPass(e, third)
	if !slices.Equal(h.lifts, []string{"4/" + resetNeon, "4/" + thinking}) || len(h.executed) != 2 {
		t.Fatalf("lifts %v, requests %v", h.lifts, h.executed)
	}
}

type resetDeadlineHost struct {
	*resetTestHost
	deadline time.Time
}

func (h *resetDeadlineHost) OpenModelStream(ctx context.Context, req host.ModelRequest) (host.ModelStream, error) {
	h.deadline, _ = ctx.Deadline()
	return h.resetTestHost.OpenModelStream(ctx, req)
}

// Crossing the start budget while lifting a rest should not shorten the
// ignition stream's own timeout, or start lifting another rest.
func TestAgyResetBatchDeadline(t *testing.T) {
	e, h, c := setupReset(t)
	d := &resetDeadlineHost{resetTestHost: h}
	e.host = d
	h.listModels = func() ([]string, error) {
		return []string{"agy-cli/" + resetNeon, "agy-cli/gemini-3.5-flash"}, nil
	}
	h.onLift = func(context.Context) (bool, error) {
		c.add(70 * time.Second)
		return true, nil
	}
	start := time.Now()
	resetPass(e, geminiPost(c.t))
	if d.deadline.Before(start.Add(ignitionStreamTimeout)) || len(h.lifts) != 1 || len(eventsOf(e, "ignite")) != 1 {
		t.Fatalf("stream deadline %v after start, lifts %v, events %v", d.deadline.Sub(start), h.lifts, e.events)
	}
}

func TestAgyResetEvictionDoesNotReplay(t *testing.T) {
	e, _, c := setupReset(t)
	var batch []notify.ResetRecord
	for i := range 101 {
		r := geminiPost(c.t.Add(-time.Minute))
		r["signalId"] = fmt.Sprintf("s%d", i)
		batch = append(batch, r)
	}
	if got := e.newAgyResets(batch, c.t); len(got) != len(batch) || len(e.state.AgyIgnition.Seen) != 100 {
		t.Fatalf("accepted %d, saved %d", len(got), len(e.state.AgyIgnition.Seen))
	}
	if got := e.newAgyResets(batch[:1], c.t); len(got) != 0 {
		t.Fatal("replayed evicted ID")
	}
}

// No request went out when the claim could not be committed. A later
// unrelated save must not consume the announcement on its behalf.
func TestAgyResetClaimWriteRecovery(t *testing.T) {
	e, h, c := setupReset(t)
	post := geminiPost(c.t)
	post["scope"].(map[string]any)["plans"] = []any{" Pro "}
	file := e.stateFile
	e.stateFile = &store.StateFile{Path: t.TempDir()}
	resetPass(e, post)
	if len(h.lifts) != 0 || len(e.state.AgyIgnition.Seen) != 0 {
		t.Fatalf("claimed on failed save: %v, %v", h.lifts, e.state.AgyIgnition.Seen)
	}
	e.stateFile = file
	e.saveState()
	resetPass(e, post)
	resetPass(e, post)
	if len(h.lifts) != 1 || len(h.executed) != 1 {
		t.Fatalf("after recovery: %v, %d requests", h.lifts, len(h.executed))
	}
}

func TestAgyResetIdentityProblemBlocksOtherModels(t *testing.T) {
	for _, change := range []bool{false, true} {
		e, h, c := setupReset(t)
		h.listModels = func() ([]string, error) { return []string{"agy-cli/" + resetNeon, "agy-cli/gemini-3.5-flash"}, nil }
		want := 0
		if change {
			want = 1
			h.onLift = func(context.Context) (bool, error) { delete(h.files, "4"); return true, nil }
		} else {
			delete(h.files, "4")
		}
		resetPass(e, geminiPost(c.t))
		paused := eventsOf(e, "ignite_paused")
		if len(h.lifts) != want || len(h.executed) != 0 || !e.credentialBlocked("4") || len(paused) != 1 || paused[0].Params["agy_reset"] != "1" || paused[0].Params["model"] != "agy-cli/"+resetNeon {
			t.Fatalf("identity changed after lift=%v: lifts %v, events %+v", change, h.lifts, e.events)
		}
	}
}

// Redirection must not turn a response from another URL into permission
// to lift a rest, even when the same poll would forward notifications.
func TestAgyResetRedirect(t *testing.T) {
	e, _, c := setupReset(t)
	var redirected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			redirected.Store(true)
			io.WriteString(w, `{"ok":true,"data":{"items":[]}}`)
			return
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer srv.Close()
	cfg := e.config()
	cfg.AgyResetUpdates.Enabled = true
	feeds := resetFeeds(c.t)
	feeds[1].source.RecordsURL = srv.URL
	e.pollResetFeeds(t.Context(), cfg, feeds, c.t)
	if redirected.Load() || e.state.AgyReset != nil {
		t.Fatal("followed redirect when sharing a poll")
	}
	cfg.Ignition.AgyReset = false
	c.add(5 * time.Minute)
	e.pollResetFeeds(t.Context(), cfg, feeds, c.t)
	if !redirected.Load() || e.state.AgyReset == nil {
		t.Fatal("forwarding alone did not follow redirect")
	}
}
