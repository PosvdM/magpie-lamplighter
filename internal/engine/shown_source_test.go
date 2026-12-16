package engine

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// The tests of this file cover the source the status, the history and the
// MCP tools give for a reading (WindowView Shown, shownSource), and the
// time Magpie read it (WindowStatus ReadAt).

// lastPoint is the last history point of window id of the group key, and
// whether there is one.
func lastPoint(t *testing.T, e *Engine, key, id string) ([3]float64, bool) {
	t.Helper()
	resp, err := e.History(24*time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range resp.Series {
		if s.Group == key && s.Window == id && len(s.Points) > 0 {
			return s.Points[len(s.Points)-1], true
		}
	}
	return [3]float64{}, false
}

// mcpWindow is the window id of the group label of provider in list_quotas,
// for its first account.
func mcpWindow(t *testing.T, e *Engine, c *clock, provider, group, id string) quotaWindowDTO {
	t.Helper()
	for _, g := range listQuotas(t, e, c)["groups"].([]*quotaGroupDTO) {
		if g.Provider != provider || g.Group != group {
			continue
		}
		for _, dto := range g.Accounts[0].Windows {
			if dto.ID == id {
				return dto
			}
		}
	}
	t.Fatalf("list_quotas has no %s %s window %s", provider, group, id)
	return quotaWindowDTO{}
}

// The card a manual refresh brings is active in the status, the history
// and list_quotas, with the time Magpie read it; Magpie's next reading is
// passive again. A restart applies the refreshed card again as active.
func TestRefreshedClaudeReadingIsActive(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	cards := &cardHost{renewHost: renew}
	e.host = cards
	ctx := context.Background()
	c.add(time.Minute)
	before := c.t.Add(-10 * time.Second)
	h.kept = []host.KeptQuota{keptClaude("3", before, 70)}
	e.pollKept(ctx)
	if w := claudeWindow(e); w.Source != "passive" || !w.ReadAt.Equal(before) {
		t.Fatalf("Magpie's own reading: %+v", w)
	}

	c.add(time.Minute)
	read := c.t.Add(-10 * time.Second)
	cards.card = keptClaude("3", read, 33)
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	w := claudeWindow(e)
	if w.Source != "active" || !w.ReadAt.Equal(read) || w.Remaining != 33 {
		t.Fatalf("refreshed: %+v", w)
	}
	if got := e.state.KeptRefreshFor("3").Refreshed; !got.Equal(read) {
		t.Fatalf("refreshed card recorded at %s", got)
	}
	if p, ok := lastPoint(t, e, claudeMain, quota.WindowFiveHour); !ok || p[1] != 33 || p[2] != 0 {
		t.Fatalf("history point %v", p)
	}
	dto := mcpWindow(t, e, c, "claude", "Claude", quota.WindowFiveHour)
	if dto.Source != "active" || dto.ReadAt == nil || dto.Updated.ISO != dto.ReadAt.ISO || dto.AgeSeconds != int64(c.t.Sub(read).Seconds()) {
		t.Fatalf("list_quotas window %+v", dto)
	}

	// The same card read again by pollKept stays active.
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", read, 33)}
	e.pollKept(ctx)
	if w := claudeWindow(e); w.Source != "active" {
		t.Fatalf("the same card again: %+v", w)
	}

	// After a restart, the same card is still the refreshed one.
	e.saveState()
	c.add(time.Minute)
	dir := e.defaultDataDir
	e, _ = newTestEngineIn(t, h, c, dir)
	e.host = cards
	e.poll(ctx, e.config(), c.t, "", false)
	e.pollKept(ctx)
	if w := claudeWindow(e); w.Source != "active" || !w.ReadAt.Equal(read) || w.Remaining != 33 {
		t.Fatalf("after a restart: %+v", w)
	}

	// Magpie's next reading, from Claude Code's replies, is passive.
	c.add(time.Minute)
	later := c.t.Add(-5 * time.Second)
	h.kept = []host.KeptQuota{keptClaude("3", later, 31)}
	e.pollKept(ctx)
	if w := claudeWindow(e); w.Source != "passive" || !w.ReadAt.Equal(later) || w.Remaining != 31 {
		t.Fatalf("Magpie's next reading: %+v", w)
	}
	if p, ok := lastPoint(t, e, claudeMain, quota.WindowFiveHour); !ok || p[1] != 31 || p[2] != 1 {
		t.Fatalf("history point %v", p)
	}
}

// A refresh that brought no new reading records nothing: the card Magpie
// answers with refresh_stale, and the old card a refresh reported as done
// finds, stay passive.
func TestStaleClaudeRefreshIsPassive(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	cards := &cardHost{renewHost: renew}
	e.host = cards
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-time.Hour), 70)}
	cards.card = keptClaude("3", c.t, 60)
	renew.refresh = func(context.Context, string) error {
		return &host.Error{Code: refreshStaleCode, Message: "Magpie 返回的仍是旧读数"}
	}
	if err := manualRefresh(e, "3"); err == nil {
		t.Fatal("a stale refresh succeeded")
	}
	if w := claudeWindow(e); w.Source != "passive" || w.Remaining != 60 {
		t.Fatalf("stale card: %+v", w)
	}
	if got := e.state.KeptRefreshFor("3").Refreshed; !got.IsZero() {
		t.Fatalf("a stale refresh recorded %s", got)
	}

	// Without a card in the answer, the old card read again is no new
	// reading either.
	e.host = renew
	renew.refresh = nil
	c.add(keptSendGap)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-keptSendGap), 60)}
	if err := manualRefresh(e, "3"); err == nil {
		t.Fatal("finding the old card succeeded")
	}
	if w := claudeWindow(e); w.Source != "passive" || !e.state.KeptRefreshFor("3").Refreshed.IsZero() {
		t.Fatalf("old card: %+v, recorded %s", w, e.state.KeptRefreshFor("3").Refreshed)
	}

	// A new card read again after a refresh Magpie reported as done is
	// the refresh's.
	c.add(keptSendGap)
	renew.refresh = func(context.Context, string) error {
		h.kept = []host.KeptQuota{keptClaude("3", c.t, 30)}
		return nil
	}
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	if w := claudeWindow(e); w.Source != "active" || w.Remaining != 30 {
		t.Fatalf("new card: %+v", w)
	}
}

// The scheduled refresh of an old Claude reading marks its new reading
// active; the reading of an ignition's confirmation and of Magpie's kept
// quotas does not.
func TestScheduledClaudeRefreshIsActive(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.keptOnly = true
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-keptRefreshAge-time.Minute), c.t.Add(time.Hour), 40)}
	renew := &renewHost{expiredHost: &expiredHost{fakeHost: h}}
	e, _ := newTestEngine(t, h, c)
	e.host = renew
	ctx := context.Background()
	cfg := e.config()
	e.poll(ctx, cfg, c.t, "", false)
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Source != "passive" {
		t.Fatalf("before the refresh: %+v", w)
	}
	// An ignition's confirmation reads a new card: passive.
	c.add(time.Minute)
	h.kept = []host.KeptQuota{claudeCard("3", c.t.Add(-keptRefreshAge), c.t.Add(time.Hour), 39)}
	if err := e.queryCred(ctx, cfg, e.creds["3"], false); err != nil {
		t.Fatal(err)
	}
	if w := statusWindow(e, "3", quota.WindowFiveHour); w.Source != "passive" || w.Remaining != 39 {
		t.Fatalf("confirmation: %+v", w)
	}

	renew.refresh = func(_ context.Context, pin string) error {
		h.kept = []host.KeptQuota{claudeCard(pin, c.t, c.t.Add(time.Hour), 70)}
		return nil
	}
	c.add(time.Minute)
	e.poll(ctx, cfg, c.t, "", false)
	e.runKeptRefresh(ctx, cfg)
	w := statusWindow(e, "3", quota.WindowFiveHour)
	if len(renew.refreshed) != 1 || w.Source != "active" || w.Remaining != 70 || !w.ReadAt.Equal(c.t) {
		t.Fatalf("refreshed %v, window %+v", renew.refreshed, w)
	}
	if week := statusWindow(e, "3", quota.WindowSevenDay); week.Source != "active" {
		t.Fatalf("7-day window %+v", week)
	}
}

// Every reading of an agy-cli account that comes from Magpie is active:
// in the status, the history and list_quotas.
func TestAgyReadingIsActive(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	read := c.t.Add(-2 * time.Hour)
	setKept(h, agyCard(read, 40))
	e.pollKept(context.Background())
	if w := statusWindow(e, "4", "gemini-5h"); w.Source != "active" || !w.ReadAt.Equal(read) {
		t.Fatalf("window %+v", w)
	}
	if p, ok := lastPoint(t, e, agyGemini, "gemini-5h"); !ok || p[0] != float64(read.Unix()) || p[2] != 0 {
		t.Fatalf("history point %v", p)
	}
	if dto := mcpWindow(t, e, c, "antigravity", "Gemini", "gemini-5h"); dto.Source != "active" || dto.ReadAt == nil {
		t.Fatalf("list_quotas window %+v", dto)
	}
}

// A Codex account's card from Magpie is passive, with the time Magpie
// read it; its active query is active, without one.
func TestCodexCardFromMagpieHasItsReadingTime(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	e, _ := newTestEngine(t, h, c)
	ctx := context.Background()
	e.poll(ctx, e.config(), c.t, "", false)
	if w := codexWindow(e); w.Source != "active" || !w.ReadAt.IsZero() {
		t.Fatalf("active query: %+v", w)
	}
	c.add(time.Minute)
	read := c.t.Add(-10 * time.Second)
	h.kept = []host.KeptQuota{keptCodex("1", read, 12)}
	e.pollKept(ctx)
	if w := codexWindow(e); w.Source != "passive" || !w.ReadAt.Equal(read) || w.Remaining != 12 {
		t.Fatalf("Magpie's card: %+v", w)
	}
}

// A reading of an agy-cli account written as passive before is written
// again as active when it is applied again: the history shows it once, as
// active.
func TestAgyPassiveSampleWrittenAgainShowsActive(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 14, 10, 0, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	read := c.t.Add(-2 * time.Hour)
	card := agyCard(read, 40)
	old := store.Record{Kind: "s", Time: read.Unix(), Group: agyGemini, Window: "gemini-5h", Remaining: 40, Reset: card.Groups[0].Windows[0].Reset.Unix(), Source: "passive"}
	if err := e.history.Append(old); err != nil {
		t.Fatal(err)
	}
	setKept(h, card)
	e.pollKept(context.Background())
	if got := agyRecords(t, e); len(got) != 2 {
		t.Fatalf("written %v", got)
	}
	page, mcp := agyPoints(t, e)
	if len(page) != 1 || len(mcp) != 1 {
		t.Fatalf("page %v, get_quota_history %v", page, mcp)
	}
	if p, _ := lastPoint(t, e, agyGemini, "gemini-5h"); p[2] != 0 {
		t.Fatalf("point %v", p)
	}
}

// The status JSON of a Codex window from an active query has no read_at,
// and a window without a reset no reset: the page tells a reading from
// Magpie by read_at.
func TestStatusJSONLeavesOutUnknownTimes(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, shanghai)}
	h := standardHost(c)
	h.http = func(req httpRequest) httpResponse {
		if req.URL != providers.CodexUsageURL {
			return httpResponse{StatusCode: 404}
		}
		body := `{"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":18000,"reset_at":` +
			strconv.FormatInt(c.t.Add(3*time.Hour).Unix(), 10) + `},"secondary_window":{"used_percent":0,"limit_window_seconds":604800}}}`
		return httpResponse{StatusCode: 200, Body: []byte(body)}
	}
	e, _ := newTestEngine(t, h, c)
	e.poll(context.Background(), e.config(), c.t, "", false)
	five, week := statusWindow(e, "1", quota.WindowFiveHour), statusWindow(e, "1", quota.WindowSevenDay)
	if five.Source != "active" || five.Reset.IsZero() || week.ID == "" || !week.Reset.IsZero() {
		t.Fatalf("5-hour window %+v, 7-day window %+v", five, week)
	}
	for _, w := range []WindowStatus{five, week} {
		raw, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["read_at"]; ok {
			t.Fatalf("window %s has read_at: %s", w.ID, raw)
		}
		if _, ok := fields["reset"]; ok == w.Reset.IsZero() {
			t.Fatalf("window %s: %s", w.ID, raw)
		}
	}
}

// A refresh's card newer than the reading applied before it is active
// even when it repeats the remaining of the last passive sample: the
// history gets an active sample for it.
func TestRefreshedClaudeCardWithTheSameValueWritesAnActiveSample(t *testing.T) {
	e, h, renew, c := newRenewEngine(t)
	cards := &cardHost{renewHost: renew}
	e.host = cards
	c.add(time.Minute)
	h.kept = []host.KeptQuota{keptClaude("3", c.t.Add(-10*time.Second), 70)}
	e.pollKept(context.Background())
	first, ok := lastPoint(t, e, claudeMain, quota.WindowFiveHour)
	if !ok || first[1] != 70 || first[2] != 1 {
		t.Fatalf("passive point %v", first)
	}

	c.add(time.Minute)
	read := c.t.Add(-10 * time.Second)
	card := keptClaude("3", read, 70)
	card.Groups[0].Windows[0].Reset = h.kept[0].Groups[0].Windows[0].Reset
	cards.card = card
	if err := manualRefresh(e, "3"); err != nil {
		t.Fatal(err)
	}
	if w := claudeWindow(e); w.Source != "active" || !w.ReadAt.Equal(read) {
		t.Fatalf("refreshed: %+v", w)
	}
	if p, ok := lastPoint(t, e, claudeMain, quota.WindowFiveHour); !ok || p[0] <= first[0] || p[1] != 70 || p[2] != 0 {
		t.Fatalf("history point %v after %v", p, first)
	}
}

// When the time of the account's last kept reading is forgotten while its
// refresh is in progress, as loadCreds forgets it for an account switched
// off and on again, the card read after the refresh is applied again, but
// it is not the refresh's: it is no newer than the reading applied before
// the refresh.
func TestRefreshFindingTheOldCardAfterTheAccountReturnedRecordsNothing(t *testing.T) {
	e, h, _, c := newRenewEngine(t)
	ctx := context.Background()
	c.add(time.Minute)
	old := keptClaude("3", c.t.Add(-10*time.Second), 70)
	h.kept = []host.KeptQuota{old}
	e.pollKept(ctx)
	before := e.keptAt["3"]
	if !before.Equal(old.ReadAt) {
		t.Fatalf("kept reading at %s", before)
	}

	c.add(time.Minute)
	delete(e.keptAt, "3")
	delete(e.keptGood, "3")
	err := e.settleRefresh(ctx, e.creds["3"], before, refreshResult{sent: true, kept: []host.KeptQuota{old}})
	if err == nil {
		t.Fatal("finding the old card succeeded")
	}
	if got := e.state.KeptRefreshFor("3").Refreshed; !got.IsZero() {
		t.Fatalf("the old card recorded as refreshed at %s", got)
	}
	if w := claudeWindow(e); w.Source != "passive" {
		t.Fatalf("old card: %+v", w)
	}
}
