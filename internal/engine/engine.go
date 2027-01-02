// Package engine runs Lamplighter's background loop: quota polling, passive
// quota updates, ignition, notifications and history.
//
// One goroutine owns the state and performs the network work in order. The
// HTTP API talks to it through channels, so a request never waits on an
// upstream request it did not ask for. Only the scheduled refresh of
// Magpie waits for Magpie's answer in a goroutine of its own, and hands
// the result to the loop the same way (keptJob).
package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/egress"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/models"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/redact"
	"github.com/PosvdM/magpie-lamplighter/internal/release"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// startupDelay gives Magpie's gateway time to start with the host. Tests
// that run the loop shorten it.
var startupDelay = 5 * time.Second

const (
	// keptInterval is how often Magpie's kept quotas are read as passive
	// data. The read sends no request to a vendor.
	keptInterval  = time.Minute
	pruneInterval = 6 * time.Hour
	maxEvents     = 200
	maxSleep      = time.Hour
	restartDelay  = 30 * time.Second
	// The latest release is read again after releaseCheckPeriod, and after
	// releaseRetryPeriod when a read fails.
	releaseCheckPeriod = 6 * time.Hour
	releaseRetryPeriod = 30 * time.Minute
	// Opening the management page reads the latest release unless a read was
	// tried within releaseRecheckPeriod. GitHub allows 60 unauthenticated API
	// requests an hour per address.
	releaseRecheckPeriod = time.Minute
)

// confirmDelays are the waits between ignition confirmation checks.
var confirmDelays = []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second, 15 * time.Second}

// Options configures an Engine.
type Options struct {
	Host    host.Host
	Version string
	// DataDir holds state.json and the history. The caller holds the
	// instance lock of the directory before it creates the engine; see
	// main.go.
	DataDir string
	// Doer sends the quota requests; nil uses package egress.
	Doer quota.Doer
	// Now and Sleep can be replaced in tests.
	Now func() time.Time
}

// Engine is the Lamplighter background service.
type Engine struct {
	host           host.Host
	version        string
	defaultDataDir string
	now            func() time.Time

	// mu guards the fields read by the management API and usage.handle.
	mu                 sync.Mutex
	cfg                config.Config
	cfgRevision        uint64
	runtimeRevision    uint64
	runtimeToken       string
	mcpRevision        uint64
	appliedRevision    uint64
	configAppliedToken string
	cfgErr             string
	dataDir            string
	running            bool
	creds              map[string]*Cred
	// credsListed is true once Magpie's account list has been read
	// (loadCreds): creds then holds every account monitored.
	credsListed bool
	groups      map[string]*GroupView
	targets     map[string]store.TargetState
	events      []Event
	lastPoll    time.Time
	nextPoll    time.Time
	pollErrs    map[string]string
	modelsErr   string
	// hidden lists when each quota group of hidden_groups, by
	// config.GroupID, was hidden and shown again, oldest first; hiddenRead
	// is the last reading of each quota group key the alerts processed.
	// See noteHiddenLocked and hiddenStretch.
	hidden     map[string][]hiddenSpan
	hiddenRead map[string]time.Time
	// notifyErr is the reason the webhook settings were not applied.
	notifyErr string
	lang      string // notification language, a copy of state.Language
	// nextModels is the model automatic selection picks next, per provider.
	nextModels map[string]string
	// latest is the latest release when it is newer than this version.
	latest release.Release
	// 各站点独立缓存管理页面的重置记录，不读写通知状态。
	resetPages   map[string]*resetPages
	observations observationCache
	// releaseMu is held while the latest release is read, and guards
	// releaseTried and releaseAt, when a read was last tried and when one last
	// succeeded.
	releaseMu    sync.Mutex
	releaseTried time.Time
	releaseAt    time.Time
	// plans is the raw plan per auth index, a copy of state.Plans.
	plans map[string]string
	// credProblems is the credential problem and ignition hold per auth index,
	// a copy of state.Credentials.
	credProblems map[string]credentialSnapshot
	// keptTrouble is, per account whose quota comes only from Magpie, why
	// its kept reading is not to be relied on: Magpie's card says its
	// last attempt to read the account failed, or Magpie had no card of
	// it. Absent while the last card was a good one. See keptHeld.
	keptTrouble map[string]string
	// keptUnread is, per account whose quota comes only from Magpie, what
	// its last card said while Magpie had no reading of it that
	// Lamplighter shows: its groups are kept without windows (unread). See
	// keepUnreadGroups.
	keptUnread map[string]keptUnread
	// keptNotRead marks the accounts read only when asked
	// (Cred.askedOnly) whose last card from Magpie says that Magpie has
	// not read them yet (host.KeptQuota NotRead).
	keptNotRead map[string]bool
	// keptRefused marks the accounts whose last card from Magpie says that
	// agy's usage command refuses them (host.KeptQuota UsageRefused).
	keptRefused map[string]bool
	// keptFiveReset is, per quota group of an account whose quota comes
	// only from Magpie, the last reset its 5-hour window had in a kept
	// reading; see withoutUnknownResets.
	keptFiveReset map[string]time.Time
	// admission is the automatic ignition request being opened; see admit.
	admission *admission

	// Owned by the loop goroutine.
	state *store.State
	// credNoticeTried is when the credential notification of each account
	// was last sent or tried; flushCredentialNotices skips the ones tried
	// during the same poll.
	credNoticeTried map[string]time.Time
	stateFile       *store.StateFile
	history         *store.History
	dirty           bool
	egress          *egress.Egress
	doer            quota.Doer
	lister          *models.Lister
	alerts          *notify.Alerts
	passiveAt       map[string]time.Time
	activeAt        map[string]time.Time
	// probed holds the times around resets each credential was queried
	// for, until probeLate after them.
	probed      map[string][]time.Time
	lastSample  map[string]sampleMark
	pendingSamp map[string]store.Record
	// askedLast is the time of the last sample this process took of each
	// window ("<group key>|<window ID>") of the accounts Magpie reads only
	// when asked; askedUnwritten are their samples still to be written
	// (recordAskedSamples, writeAsked).
	askedLast      map[string]time.Time
	askedUnwritten []store.Record
	// modelsTried and modelsOK tell whether the model list was read outside
	// an ignition and whether that worked.
	modelsTried bool
	modelsOK    bool
	// keptAt is the time of the last kept quota applied per account. A
	// Claude card whose last reading failed is not applied, and one with
	// only an error forgets it (takeKept).
	keptAt map[string]time.Time
	// keptGood holds the latest good reading per kept-only account, even
	// when an error clears keptAt. For Claude it includes the contents
	// needed to recognize the two timestamps of one reading.
	keptGood map[string]host.KeptQuota
	// keptHeld is the time of the kept quota applied per account whose
	// 5-hour window withoutUnknownResets left out: the same card is
	// applied again once the window is no longer left out
	// (applyKeptQuota).
	keptHeld map[string]time.Time
	// keptRefreshing marks the account whose refresh settleRefresh is
	// applying while Magpie answered it without an error, else it is the
	// zero value: a reading applyKeptQuota applies meanwhile that is newer
	// than the one applied before the refresh is the one the refresh
	// brought (store.KeptRefreshState Refreshed).
	keptRefreshing keptRefreshMark
	// renewedAt is when a scheduled round last had Magpie refresh the
	// quota of an account whose token had expired (renewDue).
	renewedAt map[string]time.Time
	// keptMem holds the refresh records of the accounts whose quota comes
	// only from Magpie while there is no state (keptRecord); with one
	// they are kept in state.json.
	keptMem map[string]*store.KeptRefreshState
	// roundRenewed is set once a round has had Magpie refresh one account
	// whose token had expired (renewDue); keptRoundRefreshed once a
	// scheduled round, with the probes after it, has had Magpie refresh one
	// account whose quota comes only from Magpie (startKeptRefresh).
	// keptRefreshWanted is set when a scheduled round or a probe read
	// Magpie's kept quota of such an account, which lets startKeptRefresh
	// start a refresh at the end of the pass; it stays set while a refresh
	// is in progress.
	roundRenewed       bool
	keptRoundRefreshed bool
	keptRefreshWanted  bool
	// keptLimited is when, in Unix seconds, the host last refused a
	// scheduled refresh of each account whose quota comes only from Magpie
	// because the account was refreshed within its gap
	// (host.ErrRefreshLimited); the account is not picked within
	// keptSendGap of it (within). It is kept in memory only, as the host
	// keeps that gap.
	keptLimited map[string]int64
	// keptJob is the scheduled refresh in progress, nil for none.
	keptJob *keptJob
	// storesErr is the error of the last run that could not open the
	// stores (openStores), "" after one that could; run records an event
	// only for a new one.
	storesErr string
	// alertedAt is when the alerts last processed each quota group, for
	// keptAlerts.
	alertedAt map[string]time.Time
	// refused holds when the provider refused a model for a quota group,
	// keyed by group key and model.
	refused map[string]time.Time

	usageCh chan usageEvent
	// 每次重启都更换这两个通道，上一轮还没交给主循环的命令不能在重启后执行。
	cmdCh   chan command
	runDone chan struct{}
	wakeCh  chan struct{}
	stopCh  chan struct{}
	doneCh  chan struct{}
	stopped bool
	started bool

	// inbox keeps the notifications MCP clients pull. It has its own lock.
	inbox store.Inbox
}

// New creates an engine. Start runs it.
func New(opts Options) *Engine {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	cfg := config.Default()
	e := &Engine{
		host:         opts.Host,
		version:      opts.Version,
		observations: observationCache{gate: make(chan struct{}, 1)},
		resetPages: map[string]*resetPages{
			"codex": newResetPages(notify.DidCodexReset),
			"agy":   newResetPages(notify.AgyReset),
		},
		defaultDataDir: opts.DataDir,
		now:            now,
		cfg:            cfg,
		keptAt:         map[string]time.Time{},
		keptGood:       map[string]host.KeptQuota{},
		keptHeld:       map[string]time.Time{},
		renewedAt:      map[string]time.Time{},
		keptMem:        map[string]*store.KeptRefreshState{},
		alertedAt:      map[string]time.Time{},
		keptTrouble:    map[string]string{},
		keptUnread:     map[string]keptUnread{},
		keptNotRead:    map[string]bool{},
		keptRefused:    map[string]bool{},
		keptFiveReset:  map[string]time.Time{},
		creds:          map[string]*Cred{},
		groups:         map[string]*GroupView{},
		plans:          map[string]string{},
		pollErrs:       map[string]string{},
		passiveAt:      map[string]time.Time{},
		activeAt:       map[string]time.Time{},
		probed:         map[string][]time.Time{},
		lastSample:     map[string]sampleMark{},
		pendingSamp:    map[string]store.Record{},
		lister:         &models.Lister{},
		usageCh:        make(chan usageEvent, 512),
		cmdCh:          make(chan command),
		runDone:        make(chan struct{}),
		wakeCh:         make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
	}
	e.egress = &egress.Egress{Timeout: cfg.RequestTimeout()}
	e.doer = opts.Doer
	if e.doer == nil {
		e.doer = e.egress
	}
	return e
}

// Configure 接收有效配置并返回实例内接收序号，后台循环负责运行时应用。
// 解析失败时保留上一份配置、记录状态错误并返回 0。
// 新配置在同一临界区内撤销已准入、尚未收到响应头的自动点火请求，
// 前提是新配置下它的目标不再满足点火条件；见 admit。
func (e *Engine) Configure(cfg config.Config, parseErr error) uint64 {
	e.mu.Lock()
	if parseErr != nil {
		e.cfgErr = parseErr.Error()
		e.mu.Unlock()
		return 0
	}
	e.noteHiddenLocked(e.cfg.HiddenGroups, cfg.HiddenGroups, e.cfgRevision == 0)
	e.cfgRevision++
	revision := e.cfgRevision
	e.cfg = cfg
	e.cfgErr = ""
	e.withdrawLocked()
	e.mu.Unlock()
	// 在这里而不是后台循环中开关收件箱：关闭后很快重新开启，也不会留下旧通知。
	if err := e.inbox.SetEnabled(cfg.MCPNotificationsEnabled()); err != nil {
		e.logf("warn", "保存 MCP 通知收件箱失败，稍后重试：%v", err)
	}
	e.wake()
	return revision
}

// hiddenSpan is when a quota group was hidden, zero when it was hidden in
// the first config of the process, and when it was shown again, zero while
// it is hidden.
type hiddenSpan struct {
	from, to time.Time
}

// hiddenKeep is how long a span shown again is kept: longer than a cycle
// of the longest window that has reset reminders.
const hiddenKeep = 8 * 24 * time.Hour

// noteHiddenLocked records when the groups of hidden_groups were hidden
// and shown again, so that the reminders due in between are not sent
// (notify.Group.HiddenSince). The times are taken when the config is
// received, not when a round applies it: passive readings in between use
// the new config already. The groups of the first config are hidden since
// a time unknown.
func (e *Engine) noteHiddenLocked(was, now []string, first bool) {
	if e.hidden == nil {
		e.hidden = map[string][]hiddenSpan{}
	}
	at := e.now()
	for _, id := range now {
		if slices.Contains(was, id) {
			continue
		}
		spans := slices.DeleteFunc(e.hidden[id], func(s hiddenSpan) bool { return !s.to.IsZero() && at.Sub(s.to) > hiddenKeep })
		span := hiddenSpan{from: at}
		if first {
			span.from = time.Time{}
		}
		e.hidden[id] = append(spans, span)
	}
	for _, id := range was {
		if spans := e.hidden[id]; !slices.Contains(now, id) && len(spans) > 0 {
			spans[len(spans)-1].to = at
		}
	}
}

// hiddenStretch returns, for a reading at now of the quota group key, the
// quota group sourceLabel of provider, when it was first hidden since the
// last reading of key the alerts processed, and when it was last shown
// again, zero while it is hidden; ok reports whether it was hidden in that
// time. Shown again in between, it counts as hidden all along: the
// reminders due then are not sent either. The reading is noted as the
// last one.
func (e *Engine) hiddenStretch(provider, sourceLabel, key string, now time.Time) (since, shown time.Time, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	read, seen := e.hiddenRead[key]
	for _, span := range e.hidden[config.GroupID(provider, sourceLabel)] {
		if seen && !span.to.IsZero() && !span.to.After(read) {
			continue
		}
		if !ok {
			since, ok = span.from, true
		}
		shown = span.to
	}
	if e.hiddenRead == nil {
		e.hiddenRead = map[string]time.Time{}
	}
	e.hiddenRead[key] = now
	return since, shown, ok
}

// ConfigurePageState 只更新内存配置中页面自己的状态（见 config.IsPageState），
// 供状态接口返回。它不增加接收序号、不撤销点火、不唤醒后台循环，
// 所以 config_applied_token 和各项计划都不变。上一份配置解析失败时
// 返回 false，调用方改走 Configure，以便清除错误。
func (e *Engine) ConfigurePageState(cfg config.Config) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cfgErr != "" {
		return false
	}
	e.cfg.SetPageState(cfg)
	return true
}

// MCPConfigured 确认该配置已完成监听器配置，包括停用和绑定失败。
func (e *Engine) MCPConfigured(revision uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.mcpRevision = max(e.mcpRevision, revision)
	e.confirmConfigLocked()
}

func (e *Engine) confirmRuntimeConfig(revision uint64, token string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if revision < e.runtimeRevision {
		return
	}
	e.runtimeRevision = revision
	e.runtimeToken = token
	e.confirmConfigLocked()
}

func (e *Engine) confirmConfigLocked() {
	// MCP 配置按接收序号串行执行；较新的 MCP 确认也证明较早版本已执行。
	// 后台循环可跳过未应用的中间配置，只发布它实际确认过的版本。
	if e.runtimeRevision > e.appliedRevision && e.mcpRevision >= e.runtimeRevision {
		e.appliedRevision = e.runtimeRevision
		e.configAppliedToken = e.runtimeToken
	}
}

func (e *Engine) configSnapshot() (config.Config, uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg, e.cfgRevision
}

func (e *Engine) config() config.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

func (e *Engine) wake() {
	select {
	case e.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the background loop once.
func (e *Engine) Start() {
	e.mu.Lock()
	if e.started || e.stopped {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()
	go e.supervise()
}

// Cancel tells the loop to stop without waiting for it. From then on the
// management operations return ErrStopped at once, those waiting for the
// loop included, and a queued operation the loop has not started is
// dropped; the network work of the operation in progress is canceled,
// an automatic ignition request waiting for its response headers
// included, and no further ignition request is admitted.
// A stopped engine never starts again; the process exits after it.
func (e *Engine) Cancel() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped {
		return
	}
	e.stopped = true
	close(e.stopCh)
	if a := e.admission; a != nil {
		a.cancel(context.Canceled)
	}
}

// Stop cancels the loop (see Cancel) and waits up to timeout for it to
// finish.
func (e *Engine) Stop(timeout time.Duration) {
	e.Cancel()
	e.mu.Lock()
	started := e.started
	e.mu.Unlock()
	if !started {
		return
	}
	select {
	case <-e.doneCh:
	case <-time.After(timeout):
	}
}

func (e *Engine) stopping() bool {
	select {
	case <-e.stopCh:
		return true
	default:
		return false
	}
}

// sleep waits for d or until the engine stops. It returns false when stopping.
func (e *Engine) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-e.stopCh:
		return false
	case <-timer.C:
		return true
	}
}

// supervise restarts the loop after a panic, which would otherwise end the
// process and with it the page and the tools.
func (e *Engine) supervise() {
	defer close(e.doneCh)
	for !e.stopping() {
		func() {
			defer func() {
				if r := recover(); r != nil {
					e.logf("error", "后台循环异常，将在 30 秒后重启：%v\n%s", r, debug.Stack())
				}
			}()
			defer e.notRunning()
			e.run()
		}()
		if !e.sleep(restartDelay) {
			return
		}
	}
}

// notRunning reports the loop as stopped in the status API.
func (e *Engine) notRunning() {
	e.mu.Lock()
	e.running = false
	if !e.stopped {
		close(e.runDone)
		e.cmdCh = make(chan command)
		e.runDone = make(chan struct{})
		e.lastPoll, e.nextPoll = time.Time{}, time.Time{}
		delete(e.pollErrs, "")
	}
	e.mu.Unlock()
}

func (e *Engine) logf(level, format string, args ...any) {
	if e.host == nil {
		return
	}
	defer func() { _ = recover() }()
	e.host.Log(level, redact.Text(fmt.Sprintf(format, args...)), nil)
}

func (e *Engine) resolveDataDir(config.Config) string {
	if e.defaultDataDir != "" {
		return e.defaultDataDir
	}
	return config.PluginID
}

// loadStateFile reads state.json (store.StateFile Load). Tests replace it.
var loadStateFile = (*store.StateFile).Load

// openStores reads state.json and the recent events, and opens the
// history. A state.json that exists but cannot be read
// (store.ErrStateUnreadable, or any other error of the store) is an error:
// the run ends before it saves an empty state over the file, and
// supervise runs it again after restartDelay. One that cannot be parsed
// (store.ErrStateCorrupt), which the store has renamed aside, starts an
// empty state, with an error in the log and an error event that the page
// shows.
func (e *Engine) openStores(cfg config.Config) error {
	dir := e.resolveDataDir(cfg)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建数据目录 %s 失败: %w", dir, err)
	}
	stateFile := &store.StateFile{Path: filepath.Join(dir, "state.json")}
	state, _, err := loadStateFile(stateFile)
	corrupt := err != nil && errors.Is(err, store.ErrStateCorrupt) && state != nil
	if err != nil && !corrupt || state == nil {
		if err == nil {
			err = store.ErrStateUnreadable
		}
		return fmt.Errorf("读取 state.json 失败，稍后重试：%w", err)
	}
	e.stateFile = stateFile
	e.state = state
	e.clampKeptSent()
	e.closeFailedSlots(cfg)
	e.history = &store.History{Dir: filepath.Join(dir, "history")}
	// The engine runs without the inbox; saveState tries again.
	if err := e.inbox.Open(filepath.Join(dir, inboxFileName), e.now()); err != nil {
		e.logf("warn", "打开 MCP 通知收件箱失败：%v", err)
	}
	e.mu.Lock()
	e.dataDir = dir
	e.lang = notify.NormalizeLang(state.Language)
	e.credProblems = map[string]credentialSnapshot{}
	e.targets = nil
	for authIndex, st := range state.Credentials {
		if st != nil && st.Reason != "" {
			e.credProblems[authIndex] = credentialSnapshot{st.Reason, !st.Changed}
		}
	}
	e.plans = map[string]string{}
	for authIndex, plan := range state.Plans {
		if plan != nil && plan.Plan != "" {
			e.plans[authIndex] = plan.Plan
		}
	}
	e.mu.Unlock()
	if e.alerts != nil {
		e.alerts.Lang = e.language()
	}
	e.loadRecentEvents()
	if corrupt {
		// After the recent events, which would hold this event twice.
		e.addEvent("error", "error", "", fmt.Sprintf("state.json 无法解析，已用空状态重建：%v", err))
		e.dirty = true
	}
	return nil
}

// closeFailedSlots closes to each target the slot a retry recorded in a
// state.json written before closed_slot_epoch gave up
// (ignite.Schedule.CloseFailedSlot).
func (e *Engine) closeFailedSlots(cfg config.Config) {
	schedule, now := e.schedule(cfg), e.now()
	for _, ts := range e.state.Scheduler {
		if ts != nil && schedule.CloseFailedSlot(ts, now) {
			e.dirty = true
		}
	}
}

// clampKeptSent sets each refresh that state.json records as sent later
// than now (store.KeptRefreshState Sent) to now, rounded up: markKeptSent
// writes a time up to keptSaveLimit ahead before the refresh is sent, and
// a clock set back since makes it later still. So counted, keptSendGap
// holds from now, and is never longer: a refresh that turned out not to
// be sent, whose record could not be taken back on disk, keeps the
// account from being refreshed for no more than keptSendGap after the
// restart, as Lamplighter cannot tell it from one that was sent.
func (e *Engine) clampKeptSent() {
	now := ceilUnix(e.now())
	for _, r := range e.state.KeptRefresh {
		if r != nil && r.Sent > now {
			r.Sent = now
			e.dirty = true
		}
	}
}

func (e *Engine) saveState() {
	if err := e.saveStateErr(); err != nil {
		e.logf("warn", "保存状态失败：%v", err)
	}
	if err := e.inbox.Flush(e.now()); err != nil {
		e.logf("warn", "保存 MCP 通知收件箱失败：%v", err)
	}
}

// saveStateErr saves state.json when it has changed, and returns the
// error of saving it.
func (e *Engine) saveStateErr() error {
	if !e.dirty || e.stateFile == nil {
		return nil
	}
	if err := e.stateFile.Save(e.state); err != nil {
		return err
	}
	e.dirty = false
	return nil
}

func (e *Engine) applyRuntimeConfig(cfg config.Config) {
	e.egress.SetTimeout(cfg.RequestTimeout())
	userAgent := "magpie-lamplighter/" + e.version
	client := &http.Client{Timeout: cfg.RequestTimeout()}
	channels := cfg.NotificationChannels
	fanout := &notify.Fanout{
		Batch:          &notify.BarkBatch{Valid: e.validBarkItem, Depletes: e.barkDepletion, Now: e.now, Language: e.language, Location: cfg.Location()},
		OnChannelError: func(msg notify.Message, err error) { e.notifyFailed("", msg, err) },
	}
	if cfg.MCPNotificationsEnabled() {
		fanout.Inbox = &notify.Inbox{Filter: &channels.MCP.NotificationChannel, Put: func(items []notify.Item) error {
			// Turned off since: the loop applies the new config only after
			// this pass.
			if !e.config().MCPNotificationsEnabled() {
				return nil
			}
			return e.enqueueNotifications(items)
		}}
	}
	if cfg.BarkURL != "" {
		fanout.Channels = append(fanout.Channels, notify.Channel{Name: "Bark", Filter: &channels.Bark, Sender: &notify.Bark{
			Current: func() bool {
				return sameBarkSettings(e.config(), cfg)
			},
			URL:       cfg.BarkURL,
			Group:     cfg.BarkGroup,
			Icon:      cfg.BarkIcon,
			UserAgent: userAgent,
			Client:    client,
		}})
	}
	webhook, err := notify.NewWebhook(cfg.Webhook)
	notifyErr := ""
	if err != nil {
		notifyErr = err.Error()
		fanout.Invalid = fmt.Errorf("Webhook 设置无效：%w", err)
		fanout.InvalidFilter = &channels.Webhook
		e.logf("warn", "Webhook 设置无效，未启用：%v", err)
	} else if webhook != nil {
		webhook.UserAgent = userAgent
		webhook.Client = client
		webhook.Loc = cfg.Location()
		webhook.Now = e.now
		fanout.Channels = append(fanout.Channels, notify.Channel{Name: "Webhook", Filter: &channels.Webhook, Sender: webhook})
	}
	e.mu.Lock()
	e.notifyErr = notifyErr
	e.mu.Unlock()
	previous := e.alerts
	e.alerts = &notify.Alerts{
		Cfg:     cfg,
		Lang:    e.language(),
		Sender:  fanout,
		OnSent:  func(msg notify.Message) { e.notified("", msg) },
		OnError: func(msg notify.Message, err error) { e.notifyFailed("", msg, err) },
	}
	e.alerts.TakePendingBark(previous)
}

// applyPendingConfig 在每轮开始确认接收版本，非运行时字段的变化也需要确认。
// 第二个返回值表示要立即开始一轮查询：查询间隔变化，或某个服务的监控开关变化，
// 这时 loadCreds 立即按新配置载入或移除这个服务的账号。
func (e *Engine) applyPendingConfig(applied config.Config) (config.Config, bool) {
	cfg, revision := e.configSnapshot()
	if !sameRuntimeConfig(cfg, applied) {
		e.applyRuntimeConfig(cfg)
	}
	e.confirmRuntimeConfig(revision, cfg.ConfigToken)
	return cfg, cfg.PollIntervalSeconds != applied.PollIntervalSeconds || monitorChanged(cfg, applied)
}

// monitorChanged reports whether a and b monitor different providers.
func monitorChanged(a, b config.Config) bool {
	for _, id := range providers.IDs() {
		if a.Provider(id).Monitor != b.Provider(id).Monitor {
			return true
		}
	}
	return false
}

func alignedAfter(t time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	return t.Truncate(interval).Add(interval)
}

func (e *Engine) run() {
	if !e.sleep(startupDelay) {
		return
	}
	cfg, revision := e.configSnapshot()
	if err := e.openStores(cfg); err != nil {
		// supervise runs the loop again after restartDelay: one event for
		// each error in a row, as the log has a line for each try.
		if msg := err.Error(); msg != e.storesErr {
			e.storesErr = msg
			e.addEvent("error", "error", "", msg)
		} else {
			e.logf("error", "%v", err)
		}
		return
	}
	e.storesErr = ""
	e.mu.Lock()
	e.running = true
	e.mu.Unlock()
	e.applyRuntimeConfig(cfg)
	e.confirmRuntimeConfig(revision, cfg.ConfigToken)
	e.logf("info", "Lamplighter %s 已启动，数据目录 %s", e.version, e.dataDir)
	// A refresh left by a run that panicked ends with that run's context;
	// its record was reloaded with the state.
	e.keptJob = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Ends with this run too, as supervise runs the loop again after a
	// panic.
	go func() {
		select {
		case <-e.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	now := e.now()
	nextPoll := now
	feeds := resetFeeds(now)
	nextRelease := now
	nextKept := now
	nextPrune := now
	appliedCfg := cfg
	for !e.stopping() {
		now = e.now()
		var pollChanged bool
		cfg, pollChanged = e.applyPendingConfig(appliedCfg)
		if pollChanged {
			nextPoll = now
		}
		appliedCfg = cfg
		e.drainUsage(ctx)
		resets := e.pollResetFeeds(ctx, cfg, feeds, now)
		e.maybeReadModels(ctx, !now.Before(nextPoll))
		if !now.Before(nextPoll) {
			e.poll(ctx, cfg, nextPoll, "", false)
			nextPoll = alignedAfter(e.now(), cfg.PollInterval())
		}
		// After the poll, which loads the accounts the readings belong to.
		if !now.Before(nextKept) {
			e.pollKept(ctx)
			nextKept = e.now().Add(keptInterval)
		}
		e.runProbes(ctx, cfg, e.now())
		// After every reading of the pass and those applied while the loop
		// waited: a total compares all its accounts at once.
		e.processTotals(ctx, cfg, e.now())
		if cfg.Ignition.Enabled {
			// The account list and kept readings of this pass are in place.
			e.igniteAgyResets(ctx, cfg, resets)
			e.performDue(ctx, cfg)
			// Confirmation waits may have applied another set of readings.
			if e.alerts.HasPendingBark() {
				e.processTotals(ctx, cfg, e.now())
			}
		}
		if !now.Before(nextPrune) {
			e.history.Prune(e.now(), time.Duration(cfg.HistoryRetentionDays)*24*time.Hour)
			nextPrune = e.now().Add(pruneInterval)
		}
		// Last in the round: queries and ignitions that are due run first.
		// The request still holds the loop for up to the request timeout
		// when GitHub does not answer, like the reset signals (feeds).
		if release.Comparable(e.version) && !now.Before(nextRelease) {
			nextRelease = e.checkRelease(ctx, cfg)
		}
		// After the queries of the pass, which tell whether a refresh is
		// wanted. The refresh waits for Magpie in its own goroutine.
		e.startKeptRefresh(ctx)
		e.flushSamples(e.now(), false)
		e.refreshTargets(cfg)
		e.saveState()
		e.mu.Lock()
		e.nextPoll = nextPoll
		e.mu.Unlock()

		wakeAt := now.Add(maxSleep)
		for _, candidate := range []time.Time{e.nextTimedWork(cfg, nextPoll, nextFeed(cfg, feeds), nextRelease), nextKept, nextPrune} {
			if !candidate.IsZero() && candidate.Before(wakeAt) {
				wakeAt = candidate
			}
		}
		if len(e.pendingSamp) > 0 {
			if flush := e.now().Add(time.Minute); flush.Before(wakeAt) {
				wakeAt = flush
			}
		}
		wait := wakeAt.Sub(e.now())
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-e.stopCh:
			timer.Stop()
		case <-e.wakeCh:
			timer.Stop()
		case ev := <-e.usageCh:
			timer.Stop()
			e.applyUsage(ctx, ev)
		case cmd := <-e.cmdCh:
			timer.Stop()
			e.runCommand(ctx, cmd)
		case ask := <-e.keptAsks():
			timer.Stop()
			e.answerKeptAsk(e.keptJob, ask)
		case r := <-e.keptResult():
			timer.Stop()
			e.finishKeptJob(ctx, cfg, r)
			e.flushSamples(e.now(), false)
			e.refreshTargets(cfg)
			e.saveState()
		case <-timer.C:
		}
	}
	// The refresh in progress ends before the last save, which then
	// holds what the loop made of it.
	e.stopKeptRefresh(cfg)
	e.flushSamples(e.now(), true)
	e.saveState()
}

// nextTimedWork is when the loop next has a scheduled round (nextPoll), a
// reading of the reset signals (nextFeed, zero for none), a release check
// (nextRelease), an ignition or a query around a reset (probes) due, as far
// as each is on;
// now when a query around a reset is due already, as one that came due
// while the pass ran; zero for none. The readings of Magpie's kept
// quotas and the pruning of the history are left out: they can wait.
func (e *Engine) nextTimedWork(cfg config.Config, nextPoll, nextFeed, nextRelease time.Time) time.Time {
	next := nextPoll
	earlier := func(t time.Time) {
		if !t.IsZero() && (next.IsZero() || t.Before(next)) {
			next = t
		}
	}
	earlier(nextFeed)
	if release.Comparable(e.version) {
		earlier(nextRelease)
	}
	if cfg.Ignition.Enabled {
		earlier(e.nextDue(cfg))
	}
	now := e.now()
	due, probe := e.probes(now)
	if len(due) > 0 {
		earlier(now)
	}
	earlier(probe)
	return next
}

// checkRelease reads the latest release and returns when to read it again.
// It does not wait for a read the page started, and skips the read when one
// succeeded within releaseRecheckPeriod.
func (e *Engine) checkRelease(ctx context.Context, cfg config.Config) time.Time {
	if !e.releaseMu.TryLock() {
		return e.now().Add(releaseRetryPeriod)
	}
	defer e.releaseMu.Unlock()
	if !e.releaseAt.IsZero() && e.now().Sub(e.releaseAt) < releaseRecheckPeriod {
		return e.now().Add(releaseCheckPeriod)
	}
	if e.readRelease(ctx, cfg) != nil {
		return e.now().Add(releaseRetryPeriod)
	}
	return e.now().Add(releaseCheckPeriod)
}

// CheckRelease reads the latest release when the management page opens,
// unless a read is under way or was tried within releaseRecheckPeriod, so
// that page loads do not queue up when GitHub does not answer. Like the
// periodic check, it reads nothing for a development build.
func (e *Engine) CheckRelease() error {
	e.mu.Lock()
	ready := e.running
	e.mu.Unlock()
	if !ready {
		return ErrNotRunning
	}
	if !release.Comparable(e.version) || !e.releaseMu.TryLock() {
		return nil
	}
	defer e.releaseMu.Unlock()
	if !e.releaseTried.IsZero() && e.now().Sub(e.releaseTried) < releaseRecheckPeriod {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-e.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return e.readRelease(ctx, e.config())
}

// readRelease reads the latest release and keeps it when it is newer than
// this version. The caller holds releaseMu. A failed read keeps the previous
// result and is only logged at debug level: it does not affect quota
// monitoring.
func (e *Engine) readRelease(ctx context.Context, cfg config.Config) error {
	e.releaseTried = e.now()
	latest, err := release.Latest(ctx, &http.Client{Timeout: cfg.RequestTimeout()}, "magpie-lamplighter/"+e.version)
	if err != nil {
		e.logf("debug", "检查新版本失败：%v", err)
		return err
	}
	e.releaseAt = e.now()
	if !release.Newer(e.version, latest.Version) {
		latest = release.Release{}
	}
	e.mu.Lock()
	e.latest = latest
	e.mu.Unlock()
	return nil
}

// Recheck these settings before a push as the loop can receive a new
// configuration while collecting a batch.
func sameBarkSettings(a, b config.Config) bool {
	return a.BarkURL == b.BarkURL && a.BarkGroup == b.BarkGroup && a.BarkIcon == b.BarkIcon &&
		reflect.DeepEqual(a.NotificationChannels.Bark, b.NotificationChannels.Bark) &&
		reflect.DeepEqual(a.HiddenGroups, b.HiddenGroups) && !monitorChanged(a, b) &&
		a.NoticeThreshold == b.NoticeThreshold && a.LowThreshold == b.LowThreshold && a.CriticalThreshold == b.CriticalThreshold &&
		a.RecoveryNotify == b.RecoveryNotify && a.ResetReminder == b.ResetReminder && reflect.DeepEqual(a.ResetReminderHours, b.ResetReminderHours)
}

func sameRuntimeConfig(a, b config.Config) bool {
	return sameBarkSettings(a, b) && reflect.DeepEqual(a.Webhook, b.Webhook) &&
		reflect.DeepEqual(a.NotificationChannels, b.NotificationChannels) &&
		a.RequestTimeoutSeconds == b.RequestTimeoutSeconds && a.Location().String() == b.Location().String() && a.PollIntervalSeconds == b.PollIntervalSeconds
}

// waitWithUsage sleeps for d while applying passive updates as they arrive.
// It also saves state.json for the scheduled refresh about to be sent
// (answerKeptAsk), which would otherwise wait for the loop until
// keptAskWait runs out, and takes the scheduled refresh's result
// (finishKeptJob), which unlocks its account (keptLocked): the
// confirmation of an ignition that waits here reads the account's cards
// again once the refresh has returned. The pass that waits saves
// state.json at its end.
func (e *Engine) waitWithUsage(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-e.stopCh:
			return false
		case ev := <-e.usageCh:
			e.applyUsage(ctx, ev)
		case ask := <-e.keptAsks():
			e.answerKeptAsk(e.keptJob, ask)
		case r := <-e.keptResult():
			e.finishKeptJob(ctx, e.config(), r)
		case <-timer.C:
			return true
		}
	}
}

func (e *Engine) schedule(cfg config.Config) ignite.Schedule {
	return ignite.Schedule{Cfg: cfg.Ignition, Loc: cfg.Location()}
}

// labelFor returns the display label of a group for cred.
func labelFor(sourceLabel string, cred *Cred) string {
	if cred == nil || cred.Suffix == "" {
		return sourceLabel
	}
	return sourceLabel + cred.Suffix
}
