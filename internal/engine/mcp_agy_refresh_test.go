package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/magpie"
)

// runOneRefreshTool runs refresh_quotas against b while serving a single
// command on e.cmdCh when expectsCommand is true.
func runOneRefreshTool(t *testing.T, e *Engine, b *MCPBackend, args map[string]string, expectsCommand bool) (map[string]any, error) {
	t.Helper()
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	done := make(chan struct{})
	if expectsCommand {
		go func() {
			defer close(done)
			cmd := <-e.cmdCh
			if cmd.kind != "refresh_tool" {
				panic("refresh_quotas sent " + cmd.kind)
			}
			e.runCommand(context.Background(), cmd)
		}()
	} else {
		close(done)
	}
	val, err := b.CallTool(context.Background(), "refresh_quotas", args)
	<-done
	if err != nil {
		return nil, err
	}
	out, _ := val.(map[string]any)
	return out, nil
}

// refresh_quotas 指定唯一单个 Antigravity (agy-cli) 账号时走 refresh_tool
// 路由到 Magpie 刷新并更新读数；无参数刷新全部时跳过该账号且不发刷新请求。
func TestMCPRefreshSingleAgyAndAllSkip(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.auths[4].Plan = "Google AI Pro"
	e, _ := newTestEngine(t, h, c)
	monitorAgy(e)
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true})
	h.onRefresh = func(pin string) {
		if pin == "4" {
			setKept(h, agyCard(c.t, 64))
		}
	}
	e.poll(context.Background(), e.config(), c.t, "", false)

	b := NewMCPBackend(e)
	// 无参数刷新全部：跳过 agy-cli，不请 Magpie 刷新它，并在 skipped 列出原因。
	all, err := runOneRefreshTool(t, e, b, map[string]string{}, true)
	if err != nil || all["ok"] != true {
		t.Fatalf("refresh all = %#v, %v", all, err)
	}
	if slices.Contains(h.refreshed, "4") {
		t.Fatalf("refresh all refreshed agy-cli: %v", h.refreshed)
	}
	skipped, _ := all["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["reason"] != askedSkipNote {
		t.Fatalf("refresh all skipped = %#v", all)
	}

	// 全局 60 秒冷却生效后放行，指定唯一单个 agy-cli 账号可以刷新。
	c.add(time.Minute)
	var agyLabel string
	s := e.Status()
	for i, label := range accountLabels(s.Accounts) {
		if s.Accounts[i].AuthIndex == "4" {
			agyLabel = label
		}
	}
	if agyLabel == "" {
		t.Fatal("missing agy-cli label")
	}
	one, err := runOneRefreshTool(t, e, b, map[string]string{"account": agyLabel}, true)
	if err != nil || one["ok"] != true || one["as_of"] == nil || one["skipped"] != nil {
		t.Fatalf("refresh single agy-cli = %#v, %v", one, err)
	}
	if !slices.Contains(h.refreshed, "4") {
		t.Fatalf("agy-cli was not refreshed: %v", h.refreshed)
	}
	w := statusWindow(e, "4", "gemini-5h")
	if w.Remaining != 64 || !w.ReadAt.Equal(c.t) {
		t.Fatalf("updated window = %+v", w)
	}
}

// refresh_quotas 与页面共用每账号 10 分钟持久限频，保留全局每 60 秒一次，
// 两种冷却都返回明确原因、cooldown、retry_after_seconds 和 retry_at，跨重启仍有效。
func TestMCPRefreshAgyCooldownsAndPersistence(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	// 增加第二个 agy-cli 账号和 Codex 账号，验证跨账号隔离。
	h.auths = append(h.auths,
		authEntry{ID: "ag2.json", AuthIndex: "5", Name: "ag2.json", Provider: "agy-cli", Email: "second.agy@example.com", Plan: "Google AI Pro"},
		authEntry{ID: "codex.json", AuthIndex: "1", Name: "codex.json", Provider: "codex", Email: "alice.work@example.com"},
	)
	e.poll(context.Background(), e.config(), c.t, "", false)
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true}, host.KeptQuota{Pin: "5", NotRead: true})
	h.onRefresh = func(pin string) {
		cards := []host.KeptQuota{}
		h.mu.Lock()
		for _, k := range h.kept {
			if k.Pin != pin {
				cards = append(cards, k)
			}
		}
		h.mu.Unlock()
		card := agyCard(c.t, 55)
		card.Pin = pin
		cards = append(cards, card)
		setKept(h, cards...)
	}

	labelOf := func(eng *Engine, pin string) string {
		s := eng.Status()
		for i, l := range accountLabels(s.Accounts) {
			if s.Accounts[i].AuthIndex == pin {
				return l
			}
		}
		t.Fatalf("missing label for %s", pin)
		return ""
	}
	agy4 := labelOf(e, "4")
	agy5 := labelOf(e, "5")

	// 1) 页面先刷新账号 4。
	if err := manualRefresh(e, "4"); err != nil {
		t.Fatalf("page refresh: %v", err)
	}
	if len(h.refreshed) != 1 {
		t.Fatalf("refreshed = %v", h.refreshed)
	}

	// 2) 2 分钟后（全局 60 秒未触发），MCP 刷新账号 4 命中每账号 10 分钟持久限频。
	c.add(2 * time.Minute)
	b := NewMCPBackend(e)
	res, err := runOneRefreshTool(t, e, b, map[string]string{"account": agy4}, true)
	if err != nil {
		t.Fatalf("account cooldown returned tool error: %v", err)
	}
	if res["ok"] != false || res["cooldown"] != "account" || res["error"] != accountCooldownReason {
		t.Fatalf("account cooldown result = %#v", res)
	}
	if res["retry_after_seconds"] != 480 {
		t.Fatalf("retry_after_seconds = %#v, want 480", res["retry_after_seconds"])
	}
	retryAt, _ := res["retry_at"].(*modelTime)
	if retryAt == nil || retryAt.ISO != c.t.Add(8*time.Minute).UTC().Format(time.RFC3339) || retryAt.Relative != "in 8m0s" {
		t.Fatalf("retry_at = %#v", res["retry_at"])
	}
	if len(h.refreshed) != 1 {
		t.Fatalf("account cooldown still asked Magpie: %v", h.refreshed)
	}

	// 3) 紧接着 10 秒后，全局 60 秒冷却拦下任何 MCP 刷新（包括账号 5 和无参数），给出明确原因与可重试时间。
	c.add(10 * time.Second)
	for _, args := range []map[string]string{{"account": agy5}, {}} {
		throttled, err := runOneRefreshTool(t, e, b, args, false)
		if err != nil {
			t.Fatalf("global cooldown returned tool error: %v", err)
		}
		if throttled["ok"] != false || throttled["cooldown"] != "global" || throttled["error"] != globalCooldownReason {
			t.Fatalf("global cooldown result = %#v", throttled)
		}
		if throttled["retry_after_seconds"] != 50 {
			t.Fatalf("global retry_after_seconds = %#v, want 50", throttled["retry_after_seconds"])
		}
		at, _ := throttled["retry_at"].(*modelTime)
		if at == nil || at.ISO != c.t.Add(50*time.Second).UTC().Format(time.RFC3339) || at.Relative != "in 50s" {
			t.Fatalf("global retry_at = %#v", throttled["retry_at"])
		}
	}

	// 4) 全局 60 秒冷却过后，账号 5 不受账号 4 的 10 分钟冷却影响，MCP 可以正常刷新账号 5。
	c.add(50 * time.Second)
	res5, err := runOneRefreshTool(t, e, b, map[string]string{"account": agy5}, true)
	if err != nil || res5["ok"] != true {
		t.Fatalf("refresh agy5 = %#v, %v", res5, err)
	}
	if len(h.refreshed) != 2 || h.refreshed[1] != "5" {
		t.Fatalf("refreshed = %v", h.refreshed)
	}
	// 页面紧接着刷新账号 5 同样受 MCP 写入的 10 分钟持久限频拦截。
	c.add(2 * time.Minute)
	if err := manualRefresh(e, "5"); err == nil || !strings.Contains(err.Error(), errRefreshLimitedReason) || len(h.refreshed) != 2 {
		t.Fatalf("page refresh of MCP-refreshed agy5: err=%v refreshed=%v", err, h.refreshed)
	}

	// 5) 引擎重启后，账号 4 和账号 5 的 10 分钟持久限频仍生效。
	e2, _ := newTestEngineIn(t, h, c, e.defaultDataDir)
	monitorAgy(e2)
	e2.poll(context.Background(), e2.config(), c.t, "", false)
	b2 := NewMCPBackend(e2)
	// 此时距账号 4 刷新已过 5 分钟（剩 300s）。
	resAfterRestart, err := runOneRefreshTool(t, e2, b2, map[string]string{"account": labelOf(e2, "4")}, true)
	if err != nil {
		t.Fatalf("after restart tool error: %v", err)
	}
	if resAfterRestart["ok"] != false || resAfterRestart["cooldown"] != "account" || resAfterRestart["retry_after_seconds"] != 300 {
		t.Fatalf("after restart cooldown = %#v", resAfterRestart)
	}
	if len(h.refreshed) != 2 {
		t.Fatalf("after restart asked Magpie: %v", h.refreshed)
	}

	// 6) 再过 5 分钟（账号 4 满 10 分钟冷却）后，MCP 可以再次刷新账号 4。
	c.add(5 * time.Minute)
	resDone, err := runOneRefreshTool(t, e2, b2, map[string]string{"account": labelOf(e2, "4")}, true)
	if err != nil || resDone["ok"] != true {
		t.Fatalf("after 10m cooldown = %#v, %v", resDone, err)
	}
	if len(h.refreshed) != 3 || h.refreshed[2] != "4" {
		t.Fatalf("refreshed = %v", h.refreshed)
	}
}

// 拒绝场景：多账号重名、未知账号、retired account、未加载的 agy-tui 和 withheld
// 账号均被拒绝且不消耗全局限频；UsageWithheld 账号直接返回 skipped 也不消耗限频。
func TestMCPRefreshRejectsAmbiguousUnknownAndUnsupportedAgy(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	// 加入重名备注的第二个 agy-cli，以及不被加载的 agy-tui 和 withheld antigravity。
	h.auths[0].Note = "TeamAgy"
	h.auths = append(h.auths,
		authEntry{ID: "ag2.json", AuthIndex: "5", Name: "ag2.json", Provider: "agy-cli", Note: "TeamAgy", Email: "team2@example.com"},
		authEntry{ID: "tui.json", AuthIndex: "6", Name: "tui.json", Provider: "agy-tui", Note: "AgyTui", Email: "tui@example.com"},
		authEntry{ID: "old.json", AuthIndex: "7", Name: "old.json", Provider: "antigravity", Note: "OldAgy", Email: "old@example.com"},
	)
	e.poll(context.Background(), e.config(), c.t, "", false)

	// agy-tui 和旧版 antigravity (withheld) 不会被加载。
	for _, a := range e.Status().Accounts {
		if a.AuthIndex == "6" || a.AuthIndex == "7" {
			t.Fatalf("unsupported provider loaded: %+v", a)
		}
	}

	b := NewMCPBackend(e)
	for _, filter := range []string{"TeamAgy", "AgyTui", "OldAgy", "tui@example.com", "old@example.com", "retired account", "missing"} {
		if _, err := runOneRefreshTool(t, e, b, map[string]string{"account": filter}, false); err == nil {
			t.Fatalf("filter %q should be rejected", filter)
		}
		if !b.nextRefresh.IsZero() {
			t.Fatalf("rejected filter %q consumed global limit: %v", filter, b.nextRefresh)
		}
	}
	if len(h.refreshed) != 0 {
		t.Fatalf("rejected filters asked Magpie: %v", h.refreshed)
	}

	// 若账号表里存在 UsageWithheld 账号，单独指定时仍立即 skipped，不占限频、不发命令。
	e.mu.Lock()
	e.creds["withheld"] = &Cred{ID: "w", AuthIndex: "withheld", Name: "w", Provider: "antigravity", HostProvider: "antigravity", Note: "WithheldOne"}
	e.mu.Unlock()
	skipped, err := runOneRefreshTool(t, e, b, map[string]string{"account": "WithheldOne"}, false)
	if err != nil || skipped["ok"] != true || !b.nextRefresh.IsZero() {
		t.Fatalf("withheld refresh = %#v, %v, next=%v", skipped, err, b.nextRefresh)
	}
	list, _ := skipped["skipped"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["reason"] != withheldNote {
		t.Fatalf("withheld skipped = %#v", skipped)
	}
}

// agyCardRefresher 用于测试宿主实现 host.KeptRefresher 时的各种失败和旧数据场景。
type agyCardRefresher struct {
	*fakeHost
	refreshFn func(ctx context.Context, pin string) (host.KeptQuota, bool, error)
}

func (h *agyCardRefresher) RefreshKept(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
	return h.refreshFn(ctx, pin)
}

// 失败与旧数据绝不报新读数：包括 refresh_stale、未读卡、旧时间戳、读取错误、
// 网关不可用和未发出的拒绝（如 account_off）。
func TestMCPRefreshAgyFailureAndStaleDoNotReportNewReading(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	oldRead := c.t.Add(-2 * time.Hour)
	setKept(h, agyCard(oldRead, 42))
	e.pollKept(context.Background())
	if n := agySamples(t, e); n != 1 {
		t.Fatalf("initial samples = %d", n)
	}

	label := accountLabels(e.Status().Accounts)[0]
	refresher := &agyCardRefresher{fakeHost: h}
	e.host = refresher
	b := NewMCPBackend(e)

	cases := []struct {
		name      string
		fn        func(ctx context.Context, pin string) (host.KeptQuota, bool, error)
		wantErr   string
		wantLimit bool
	}{
		{
			name: "refresh_stale with old reading",
			fn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				return agyCard(oldRead, 42), true, &host.Error{Method: "POST /v1/magpie/quotas/refresh", Code: refreshStaleCode, Message: "Magpie 返回的仍是旧读数"}
			},
			wantErr: "Magpie 这次没有读到新额度：Magpie 返回的仍是旧读数",
		},
		{
			name: "KeptRefresher answers old timestamp without error",
			fn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				return agyCard(oldRead, 42), true, nil
			},
			wantErr: "Magpie 这次没有读到新额度",
		},
		{
			name: "KeptRefresher answers unreadable card with old windows",
			fn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				card := agyCard(oldRead, 42)
				card.Unreadable = true
				card.Reason = "agy session expired"
				return card, true, nil
			},
			wantErr: "额度刷新失败",
		},
		{
			name: "gateway unavailable",
			fn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				return host.KeptQuota{}, false, &host.Error{Method: "POST /v1/magpie/quotas/refresh", Code: "gateway_unavailable", Message: "secret user@example.com"}
			},
			wantErr: "Magpie 刷新额度失败：Magpie 网关不可用",
		},
		{
			name: "host ErrRefreshLimited fallback",
			fn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
				return host.KeptQuota{}, false, host.ErrRefreshLimited
			},
			wantErr:   hostCooldownReason,
			wantLimit: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c.add(keptSendGap)
			refresher.refreshFn = tc.fn
			res, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
			if err != nil {
				t.Fatalf("unexpected tool error: %v", err)
			}
			errText, _ := res["error"].(string)
			if res["ok"] != false || !strings.Contains(errText, tc.wantErr) || strings.Contains(errText, "secret") || strings.Contains(errText, "example.com") {
				t.Fatalf("result = %#v, want error containing %q", res, tc.wantErr)
			}
			if tc.wantLimit && res["cooldown"] != "account" {
				t.Fatalf("want account cooldown, got %#v", res)
			}
			// 读数和历史样本保持原样，不报成新读数。
			w := statusWindow(e, "4", "gemini-5h")
			if w.Remaining != 42 || !w.ReadAt.Equal(oldRead) {
				t.Fatalf("window changed on failure/stale: %+v", w)
			}
			if n := agySamples(t, e); n != 1 {
				t.Fatalf("samples changed on failure/stale: %d", n)
			}
		})
	}

	// account_off（未发出）不占用 10 分钟持久限频，1 分钟后（过全局限频）仍可正常刷新。
	c.add(keptSendGap)
	refresher.refreshFn = func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		return host.KeptQuota{}, false, &host.Error{Method: "POST /v1/magpie/quotas/refresh", Code: "account_off", Message: "off"}
	}
	offRes, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil || offRes["ok"] != false || offRes["error"] != "Magpie 刷新额度失败：账号在 Magpie 中已关闭" {
		t.Fatalf("account_off = %#v, %v", offRes, err)
	}
	c.add(time.Minute)
	newRead := c.t
	refresher.refreshFn = func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
		if err := host.BeforeSend(ctx); err != nil {
			return host.KeptQuota{}, false, err
		}
		card := agyCard(newRead, 33)
		setKept(h, card)
		return card, true, nil
	}
	okRes, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil || okRes["ok"] != true {
		t.Fatalf("refresh after unsent account_off = %#v, %v", okRes, err)
	}
	if w := statusWindow(e, "4", "gemini-5h"); w.Remaining != 33 || !w.ReadAt.Equal(newRead) {
		t.Fatalf("window after valid refresh = %+v", w)
	}
}

// 经真实 magpie.Host 路由：refresh_quotas 指定单个 agy-cli 账号只请求本地 Magpie 网关
// POST /v1/magpie/quotas/refresh?provider=agy-cli&user=...，不直连 Google；
// Magpie 返回旧读数时返回 ok=false，返回新读数时更新并进入 10 分钟冷却。
func TestMCPRefreshAgyRoutesThroughMagpieGateway(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	var (
		mu       sync.Mutex
		requests []string
		cardAt   = c.t.Add(-time.Hour)
		used     = 40.0
		advance  = false
	)
	cardJSON := func() map[string]any {
		return map[string]any{
			"provider": "agy-cli",
			"kind":     "subscription",
			"user":     "dave@example.com",
			"plan":     "Google AI Pro",
			"readAt":   cardAt.UTC().Format(time.RFC3339),
			"windows": []map[string]any{
				{"name": "Gemini · 5 hours", "pool": "Gemini", "used": used, "resetsAt": cardAt.Add(3 * time.Hour).UTC().Format(time.RFC3339)},
			},
		}
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/magpie/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"provider": "agy-cli", "id": "4", "pin": "agy-cli/4", "kind": "account", "user": "dave@example.com", "plan": "Google AI Pro", "on": true},
					{"provider": "agy-tui", "id": "9", "pin": "agy-tui/9", "kind": "account", "user": "tui@example.com", "on": true},
					{"provider": "antigravity", "id": "8", "pin": "antigravity/8", "kind": "account", "user": "old@example.com", "on": true},
				},
			})
		case "GET /v1/magpie/quotas":
			mu.Lock()
			cJSON := cardJSON()
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{cJSON}})
		case "POST /v1/magpie/quotas/refresh":
			if r.URL.Query().Get("provider") != "agy-cli" || r.URL.Query().Get("user") != "dave@example.com" {
				t.Errorf("unexpected refresh query: %s", r.URL.RawQuery)
			}
			mu.Lock()
			if advance {
				cardAt = c.t
				used = 65
			}
			cJSON := cardJSON()
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{cJSON}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gateway.Close)

	mh := &magpie.Host{Addr: strings.TrimPrefix(gateway.URL, "http://"), ConfigDir: t.TempDir()}
	e, _ := newTestEngine(t, standardHost(c), c)
	e.host = mh
	monitorAgy(e)
	e.poll(context.Background(), e.config(), c.t, "", false)

	if len(e.Status().Accounts) != 1 || e.Status().Accounts[0].AuthIndex != "agy-cli/4" {
		t.Fatalf("loaded accounts = %+v", e.Status().Accounts)
	}
	label := accountLabels(e.Status().Accounts)[0]
	b := NewMCPBackend(e)

	// 1) Magpie 返回旧读数：refresh_quotas 返回 ok=false，不报新读数。
	staleRes, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil {
		t.Fatalf("stale refresh error: %v", err)
	}
	if staleRes["ok"] != false || !strings.HasPrefix(staleRes["error"].(string), "Magpie 这次没有读到新额度") {
		t.Fatalf("stale refresh result = %#v", staleRes)
	}
	if w := statusWindow(e, "agy-cli/4", "gemini-5h"); w.Remaining != 60 || !w.ReadAt.Equal(c.t.Add(-time.Hour)) {
		t.Fatalf("stale refresh changed window: %+v", w)
	}

	// 2) 满 10 分钟后 Magpie 返回新读数：成功更新。
	c.add(keptSendGap)
	// 用新的 magpie.Host 跳过 magpie 内部真实的 time.Now 10 分钟内存守卫，专注验证引擎持久限频与网关路由。
	e.host = &magpie.Host{Addr: strings.TrimPrefix(gateway.URL, "http://"), ConfigDir: t.TempDir()}
	mu.Lock()
	advance = true
	mu.Unlock()
	okRes, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil || okRes["ok"] != true {
		t.Fatalf("fresh refresh result = %#v, %v", okRes, err)
	}
	if w := statusWindow(e, "agy-cli/4", "gemini-5h"); w.Remaining != 35 || !w.ReadAt.Equal(c.t) {
		t.Fatalf("fresh refresh window = %+v", w)
	}

	mu.Lock()
	gotReqs := slices.Clone(requests)
	mu.Unlock()
	var refreshPosts int
	for _, req := range gotReqs {
		if strings.HasPrefix(req, "POST /v1/magpie/quotas/refresh?provider=agy-cli&user=dave%40example.com") {
			refreshPosts++
		}
	}
	if refreshPosts != 2 {
		t.Fatalf("want 2 gateway refresh POSTs, got %d in %v", refreshPosts, gotReqs)
	}
}

// 未读状态的 agy-cli 账号刷新后仍是未读（NotRead）时，refresh_quotas 报失败，
// 且 list_quotas 仍保持 usage_not_read=true，不报新读数。
func TestMCPRefreshNotReadAgyStillNotReadFails(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	setKept(h, host.KeptQuota{Pin: "4", NotRead: true})
	e.pollKept(context.Background())

	label := accountLabels(e.Status().Accounts)[0]
	b := NewMCPBackend(e)
	res, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil {
		t.Fatalf("tool error: %v", err)
	}
	if res["ok"] != false || !strings.HasPrefix(res["error"].(string), "Magpie 这次没有读到新额度") {
		t.Fatalf("not-read refresh = %#v", res)
	}
	if a := agyStatus(t, e); !a.UsageNotRead {
		t.Fatalf("account should remain UsageNotRead: %+v", a)
	}
	listed := listQuotas(t, e, c)
	without, _ := listed["accounts_without_windows"].([]any)
	if len(without) != 1 || without[0].(map[string]any)["usage_not_read"] != true {
		t.Fatalf("list_quotas = %#v", listed)
	}
}

// Claude 账号在 10 分钟冷却期内调用 refresh_quotas 也返回明确账号冷却原因与可重试时间。
func TestMCPRefreshClaudeCooldownIncludesRetryInfo(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	c.add(time.Minute)
	renew.refresh = func(context.Context, string) error {
		h.kept = []host.KeptQuota{keptClaude("3", c.t, 40)}
		return nil
	}
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatalf("page refresh claude: %v", err)
	}
	c.add(3 * time.Minute)
	var label string
	s := e.Status()
	for i, l := range accountLabels(s.Accounts) {
		if s.Accounts[i].AuthIndex == "3" {
			label = l
		}
	}
	b := NewMCPBackend(e)
	res, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil {
		t.Fatalf("tool error: %v", err)
	}
	if res["ok"] != false || res["cooldown"] != "account" || res["error"] != accountCooldownReason || res["retry_after_seconds"] != 420 {
		t.Fatalf("claude cooldown = %#v", res)
	}
	at, _ := res["retry_at"].(*modelTime)
	if at == nil || at.Relative != "in 7m0s" {
		t.Fatalf("claude retry_at = %#v", res["retry_at"])
	}
	if len(renew.refreshed) != 1 {
		t.Fatalf("claude cooldown asked Magpie: %v", renew.refreshed)
	}
}

// 确保 MCP 刷新单个 agy-cli 账号失败但已有普通错误时不会泄露敏感信息。
func TestMCPRefreshAgySanitizesGenericError(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	refresher := &agyCardRefresher{
		fakeHost: h,
		refreshFn: func(ctx context.Context, pin string) (host.KeptQuota, bool, error) {
			return host.KeptQuota{}, false, errors.New("upstream failed for secret@example.com")
		},
	}
	e.host = refresher
	label := accountLabels(e.Status().Accounts)[0]
	b := NewMCPBackend(e)
	res, err := runOneRefreshTool(t, e, b, map[string]string{"account": label}, true)
	if err != nil {
		t.Fatalf("tool error: %v", err)
	}
	text, _ := res["error"].(string)
	if res["ok"] != false || text == "" || strings.Contains(text, "secret") || strings.Contains(text, "example.com") {
		t.Fatalf("sanitized error = %#v", res)
	}
}
