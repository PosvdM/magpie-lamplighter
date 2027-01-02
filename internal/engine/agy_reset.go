package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func agyResetEnabled(cfg config.Config) bool {
	if !cfg.Ignition.Enabled || !cfg.Ignition.AgyReset {
		return false
	}
	for _, group := range providers.Lookup("antigravity").Ignition.Groups {
		if groupIgnitable(cfg, "antigravity", group) {
			return true
		}
	}
	return false
}

// A post is a reason to check an old rest once, never evidence of quota.
// A delayed notification can still be useful, a delayed request less so.
const resetFreshness = time.Hour

type agyResetSignal struct {
	before                 time.Time
	scope                  string
	models, plans, windows []string
}

func resetList(scope map[string]any, key string) []string {
	values, _ := scope[key].([]any)
	var out []string
	for _, v := range values {
		s, ok := v.(string)
		if key != "modelIds" {
			s = strings.ToLower(strings.TrimSpace(s))
		}
		if !ok || s == "" {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// Only a completed global reset can authorize a check. In particular, the
// list on the page also shows fulfilled schedules and local observations.
// Neither those nor provider/model names from the feed can start a request.
func agySignal(r notify.ResetRecord, now time.Time) (agyResetSignal, bool) {
	var s agyResetSignal
	confidence, _ := r["confidence"].(float64)
	global := r["resetType"] == "global" || r["resetType"] == "global_and_banked"
	if r["kind"] != "reset_completed" || !global || confidence < .9 || confidence > 1 {
		return s, false
	}
	// Without a stated time (common on Agy Reset), only refusals from
	// before the announcement qualify. Do not publish it as a reset time.
	for _, field := range []string{"completedAt", "effectiveAt", "announcedAt"} {
		if r[field] == nil {
			continue
		}
		at := quota.ParseTime(r[field])
		if at.IsZero() || at.After(now) {
			return s, false
		}
		if s.before.IsZero() || (field != "announcedAt" && at.Before(s.before)) {
			s.before = at
		}
	}
	if s.before.IsZero() || now.Sub(s.before) > resetFreshness {
		return s, false
	}
	scope, _ := r["scope"].(map[string]any)
	s.scope, _ = scope["modelScope"].(string)
	switch s.scope {
	case "gemini", "third_party", "all_models":
	case "named":
		s.models = resetList(scope, "modelIds")
		if len(s.models) == 0 {
			return s, false
		}
	default:
		return s, false
	}
	s.plans, s.windows = resetList(scope, "plans"), resetList(scope, "windows")
	for _, w := range s.windows {
		if w != "weekly" && w != "five_hour" && w != "unknown" && w != "all" {
			return s, false
		}
	}
	return s, len(s.plans) != 0 && len(s.windows) != 0
}

// newAgyResets runs on the loop, independently of the delivery state of
// notifications. Baseline on the first successful read; a restart retains
// the cutoff. Claim the batch on disk before lifting even its first rest:
// losing one check on a crash is preferable to spending quota twice.
func (e *Engine) newAgyResets(records []notify.ResetRecord, now time.Time) []agyResetSignal {
	st := e.state.AgyIgnition
	if st == nil || st.After.IsZero() {
		st = &store.AgyIgnitionState{After: now.UTC()}
		e.state.AgyIgnition = st
		e.dirty = true
	}
	// Only append to Seen. The old slice length still describes the state
	// before this batch if saving it fails.
	previous := *st
	var out []agyResetSignal
	for _, r := range records {
		s, ok := agySignal(r, now)
		if !ok {
			continue
		}
		id, _ := r["signalId"].(string)
		if id == "" {
			id = notify.RecordKey(r)
		}
		if len(id) > 256 || slices.Contains(st.Seen, id) {
			continue
		}
		st.Seen = append(st.Seen, id)
		e.dirty = true
		if s.before.After(st.After) {
			out = append(out, s)
		}
	}
	// A newer announcement can precede a delayed one about another pool.
	// Only advance the cutoff when dropping IDs, to prevent replay.
	if len(st.Seen) > 100 {
		if now.After(st.After) {
			st.After = now.UTC()
		}
		st.Seen = slices.Clone(st.Seen[len(st.Seen)-100:])
	}
	if len(out) > 0 {
		if e.stateFile == nil {
			*st = previous
			e.logf("warn", "没有状态文件，跳过全局重置点火")
			return nil
		}
		if err := e.saveStateErr(); err != nil {
			*st = previous
			e.logf("warn", "无法保存 Agy Reset 点火记录，跳过本次点火：%v", err)
			return nil
		}
	}
	return out
}

// applies checks a local account and a model Magpie actually refused.
// Unknown plans/windows are common on global posts; an explicit restriction
// still applies. A fresh reading showing exhaustion beats the announcement.
func (s agyResetSignal) applies(g *GroupView, cred *Cred, model string, now time.Time) bool {
	if now.Before(s.before) || now.Sub(s.before) > resetFreshness {
		return false
	}
	switch s.scope {
	case "gemini":
		if g.SourceLabel != "Gemini" {
			return false
		}
	case "third_party":
		if g.SourceLabel != "Claude / GPT" {
			return false
		}
	case "named":
		if !slices.Contains(s.models, model) {
			return false
		}
	case "all_models":
	default:
		return false
	}
	plan := strings.ToLower(providers.PlanOf(g.Provider, cred.MagpiePlan).Name)
	if !unrestrictedReset(s.plans) && (plan == "" || plan == "unknown" || !slices.Contains(s.plans, plan)) {
		return false
	}
	for _, w := range g.Windows {
		if w.Remaining > notify.ExhaustedRemaining || !w.Reset.IsZero() && !w.Reset.After(now) {
			continue
		}
		if !magpieReadAt(w).Before(s.before) {
			return false
		}
		if unrestrictedReset(s.windows) {
			continue
		}
		if quota.IsFiveHour(w.Window) && slices.Contains(s.windows, "five_hour") || quota.IsSevenDay(w.Window) && slices.Contains(s.windows, "weekly") {
			continue
		}
		return false
	}
	return true
}

func unrestrictedReset(values []string) bool {
	return slices.Contains(values, "all") || len(values) == 1 && values[0] == "unknown"
}

type agyResetAttempt struct {
	signal agyResetSignal
	model  string // bare id from a local Magpie notice, never the post
}

// mayResetLocked is used for both the change to routing and the request.
// Configure can withdraw either, including while the gateway is answering.
func (e *Engine) mayResetLocked(t target) bool {
	cfg, g, c := e.cfg, e.groups[t.group.Key], e.creds[t.group.AuthIndex]
	if !cfg.Ignition.Enabled || !cfg.Ignition.AgyReset || g == nil || g.Provider != "antigravity" || !ignitionTarget(cfg, g) {
		return false
	}
	if c == nil || c != t.cred || c.Disabled || !identityChecked(c) {
		return false
	}
	if e.credProblems[c.AuthIndex].reason != "" || e.keptTrouble[c.AuthIndex] != "" && !e.keptRefused[c.AuthIndex] {
		return false
	}
	m := t.globalReset.model
	if override := configuredModel(cfg, g.Provider, g.SourceLabel); override != "" && overrideName(override, c) != m {
		return false
	}
	return t.globalReset.signal.applies(g, c, m, e.now())
}

func (e *Engine) igniteAgyResets(ctx context.Context, cfg config.Config, signals []agyResetSignal) {
	if len(signals) == 0 || !agyResetEnabled(cfg) || ctx.Err() != nil || e.stopping() {
		return
	}
	var matched, lifted int
	defer func() {
		e.logf("info", "Agy Reset：%d 条全局重置公告，匹配 %d 条模型限额记录，确认解除 %d 条暂停", len(signals), matched, lifted)
	}()
	h, ok := e.host.(interface {
		host.LimitNoticeReader
		host.AgyRestLifter
	})
	if !ok {
		return
	}
	var targets []target
	var accounts []host.Account
	seen := map[string]bool{}
	for _, t := range e.collectTargets(cfg) {
		if t.group.Provider == "antigravity" && identityChecked(t.cred) && e.credentialProblem(t.group.AuthIndex) == "" {
			targets = append(targets, t)
			if !seen[t.group.AuthIndex] {
				seen[t.group.AuthIndex] = true
				accounts = append(accounts, hostAccount(t.cred))
			}
		}
	}
	if len(accounts) == 0 {
		return
	}
	notices, err := h.AgyLimitNotices(accounts, e.now())
	if err != nil {
		e.logf("warn", "重置后无法读取 Magpie 限额记录：%v", err)
		return
	}
	if len(notices) == 0 {
		return
	}
	// Limit the time to start more work, not an ignition already admitted:
	// after lifting a rest give the stream its usual timeout.
	startBefore := e.now().Add(time.Minute)
	available, err := e.lister.List(ctx, e.host.Models)
	if err != nil {
		e.logf("warn", "重置后无法列出 Magpie 模型，跳过点火")
		return
	}
	spec := providers.Lookup("antigravity")
	for _, t := range targets {
		models := credModels(available, t.cred)
		// Match each listed model, not just those preferred by the scheduler.
		override := overrideName(configuredModel(cfg, t.group.Provider, t.group.SourceLabel), t.cred)
		for _, model := range models.bare {
			if ctx.Err() != nil || e.stopping() {
				return
			}
			if override != "" && override != model || !spec.Ignition.InGroup(t.group.SourceLabel, model) {
				continue
			}
			if strings.Contains(strings.ToLower(model), "image") || models.id(model) != agyCLI+"/"+model {
				continue
			}
			now := e.now()
			if !slices.ContainsFunc(notices[t.group.AuthIndex], func(n host.LimitNotice) bool {
				return n.Model == model && n.Until.After(now)
			}) {
				continue
			}
			var newest agyResetSignal
			for _, s := range signals {
				if s.before.After(newest.before) && s.applies(&t.group, t.cred, model, now) {
					newest = s
				}
			}
			if newest.before.IsZero() {
				continue
			}
			matched++
			if !now.Before(startBefore) {
				e.logf("warn", "本轮全局重置点火已用时一分钟，跳过余下模型")
				return
			}
			t.globalReset = &agyResetAttempt{signal: newest, model: model}
			if e.tryAgyReset(ctx, cfg, t, h) {
				lifted++
			}
		}
	}
}

// tryAgyReset reports whether the gateway confirmed lifting the rest.
func (e *Engine) tryAgyReset(ctx context.Context, cfg config.Config, t target, h host.AgyRestLifter) bool {
	if !e.mayIgnite(t) {
		e.logf("info", "全局重置点火：当前设置、账号或额度状态不符合解除暂停的条件，跳过 %s", t.globalReset.model)
		return false
	}
	model := agyCLI + "/" + t.globalReset.model
	protocol, body, err := providers.Request(providers.Lookup(t.group.Provider), model)
	if err != nil {
		return false
	}
	// An unconfirmed identity holds the account, not just this model.
	confirm := func(candidate int) (string, bool) {
		fingerprint, err := e.confirmIdentity(ctx, t.cred, candidate)
		if ctx.Err() != nil || e.stopping() {
			return "", false
		}
		if err != nil {
			e.finishIgnition(ctx, cfg, t, false, model, "", time.Time{}, err)
			e.saveState()
			return "", false
		}
		return fingerprint, true
	}
	if _, ok := confirm(0); !ok {
		return false
	}
	liftCtx, opened, ok := e.admit(ctx, t)
	if !ok {
		return false
	}
	defer opened()
	lifted, err := h.LiftAgyRest(liftCtx, hostAccount(t.cred), t.globalReset.model, t.globalReset.signal.before)
	if !opened() || ctx.Err() != nil || e.stopping() {
		return lifted && err == nil
	}
	if err != nil {
		e.resetFailure(t, fmt.Errorf("无法确认 Magpie 是否已解除暂停，未点火：%w", err), "")
		return false
	}
	if !lifted {
		return false
	}
	fingerprint, ok := confirm(1)
	if !ok {
		return true
	}
	t.automatic = true
	resp, err := e.executeStream(ctx, t, host.ModelRequest{Account: t.cred.AuthIndex, Protocol: protocol, Model: model, Body: body}, ignitionOutputWindow)
	// Even a withdrawal before headers may already have reached the
	// provider. Don't send a scheduled request in the same slot.
	if !resp.sentAt.IsZero() {
		ts := e.state.Target(t.group.Key)
		ts.LastAttemptEpoch = float64(resp.sentAt.UnixNano()) / 1e9
		if slot := e.schedule(cfg).CurrentSlot(resp.sentAt); !slot.IsZero() {
			ts.ClosedSlotEpoch = float64(slot.Unix())
		}
		e.dirty = true
	}
	e.finishIgnition(ctx, cfg, t, false, model, fingerprint, resp.sentAt, err)
	e.saveState()
	return true
}

func (e *Engine) resetFailure(t target, err error, summary string) {
	model := agyCLI + "/" + t.globalReset.model
	e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label, err.Error(),
		fmt.Sprintf("%s 全局重置后点火失败（%s）：%v", t.group.Label, model, err),
		map[string]string{"model": model, "agy_reset": "1", "error": err.Error(), "summary": summary})
}
