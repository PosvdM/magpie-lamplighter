package engine

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// keptAskWait is how long the goroutine of a scheduled refresh waits for
// the loop to save state.json right before the refresh is sent
// (keptJob.askSave): the save itself may take up to keptSaveLimit, and
// the loop may be busy with a manual refresh or other work meanwhile. The
// refresh is not sent when the loop does not answer in time.
var keptAskWait = keptSaveLimit

// keptJobTimeout bounds the goroutine of a scheduled refresh, which ends
// with the refresh: scheduledRenewTimeout for the refresh, plus the wait
// for the save before it is sent (keptAskWait), which would otherwise take
// the time of the refresh.
func keptJobTimeout() time.Duration { return scheduledRenewTimeout + keptAskWait }

// keptJob is the scheduled refresh in progress of an account whose quota
// comes only from Magpie (startKeptRefresh). Its goroutine only waits for
// Magpie's answer to the refresh (sendKeptRefresh), and applies nothing:
// the loop reads Magpie's kept quotas itself before it picks the account,
// and applies one card of the account once the refresh has returned
// (finishKeptJob). All else is done by the loop too: picking the account,
// the refresh record and saving state.json. The loop takes the request to
// save state.json right before the refresh is sent from asks, and the
// refresh's result from result, as it takes commands from cmdCh. The
// fields other than the channels belong to the loop.
//
// The job is the loop's from the moment its goroutine starts until the
// loop takes the result, which is the last thing the goroutine does: so
// the loop can always wait for a job it has to end. Meanwhile the account
// is locked (keptLocked): no other read of the kept quotas applies a card
// of it.
type keptJob struct {
	// stop is the loop's context, which ends when the loop stops; ctx
	// ends with it, and once the job has ended.
	stop   context.Context
	ctx    context.Context
	cancel context.CancelFunc
	// result gets the refresh's result. Its room for one lets the
	// goroutine end without waiting for the loop.
	result chan refreshResult
	// asks gets the request to save state.json right before the refresh
	// is sent (host.BeforeSend).
	asks chan keptAsk
	// cred is the account refreshed. record is its refresh record; tried
	// and previous are its times of trying and of sending before the job,
	// and at the time of trying the job records once the refresh is sent,
	// or turns out no longer due (finishKeptJob). before is the time of
	// the account's reading applied before the refresh.
	cred            *Cred
	record          *store.KeptRefreshState
	tried, previous int64
	at              int64
	before          time.Time
	// noted is set once the loop has recorded the refresh as sent and
	// saved state.json (answerKeptAsk); stopped once the loop is stopping
	// (stopKeptRefresh).
	noted, stopped bool
}

// keptAsk is the request of a keptJob's goroutine to save state.json
// right before the refresh is sent. ctx ends when the goroutine no longer
// waits for the answer, which goes to reply, with room for one.
type keptAsk struct {
	ctx   context.Context
	reply chan keptAnswer
}

// keptAnswer is the loop's answer to a keptAsk: err when the refresh is
// not to be sent; otherwise sendBy, the time on the clock of time.Now
// after which the refresh is no longer sent, as it would then be sent
// after the time of sending state.json has (answerKeptAsk).
type keptAnswer struct {
	err    error
	sendBy time.Time
}

// keptOutcome is what the loop made of the result of a scheduled refresh
// (finishKeptJob): pin is the account refreshed, sent whether the refresh
// was sent, and err the refresh's error as refreshKept gives it.
type keptOutcome struct {
	pin  string
	sent bool
	err  error
}

// errKeptLoopBusy is the cause of a scheduled refresh not sent because the
// loop did not save state.json within keptAskWait.
var errKeptLoopBusy = errors.New("后台循环繁忙，没有发出刷新请求")

// errKeptSendLate is the error of a scheduled refresh not sent because its
// goroutine went on only after the time of sending the loop saved.
var errKeptSendLate = errors.New("保存 state.json 后等待过久，没有发出刷新请求")

// errKeptRefreshPending is the error of a manual refresh whose time ran
// out while it waited for the scheduled refresh of the same account.
var errKeptRefreshPending = &refreshFailure{reason: "后台正在刷新这个账号，到手动刷新的时限仍未完成，请稍后再试"}

// keptAsks is the asks channel of the refresh in progress, nil for none.
func (e *Engine) keptAsks() chan keptAsk {
	if e.keptJob == nil {
		return nil
	}
	return e.keptJob.asks
}

// keptLocked reports whether the account pin has a scheduled refresh in
// progress (keptJob). Until the loop has taken the refresh's result, no
// read of Magpie's kept quotas applies a card of the account, nor notes
// that it has none (takeKept, noteNoKeptCard, applyKeptCard). Nothing on
// Magpie's cards tells whether a card was read before or after the card
// the refresh answers, so a card read meanwhile could undo what the
// refresh brings, or the refresh's card what a later read brought. The
// account then ends with the one card finishKeptJob applies, and the next
// read after it applies as usual. The windows the account has are renewed
// and alerted on meanwhile as they stand (renewElapsed, keptAlerts).
func (e *Engine) keptLocked(pin string) bool {
	return e.keptJob != nil && e.keptJob.cred.AuthIndex == pin
}

// keptResult is the result channel of the refresh in progress, nil for
// none.
func (e *Engine) keptResult() chan refreshResult {
	if e.keptJob == nil {
		return nil
	}
	return e.keptJob.result
}

// startKeptRefresh starts having Magpie refresh the quota of one account
// whose quota comes only from Magpie and whose kept reading has grown old,
// and reports whether it read and applied Magpie's kept quotas for it. The
// loop runs it once each pass, after the queries. A Claude refresh can
// wait for Claude Code's /usage, so the refresh waits for Magpie in a
// goroutine of its own (keptJob), and the loop goes on with its other work
// meanwhile. One refresh runs at a time.
//
// It runs only when a scheduled round or a probe read Magpie's kept quota
// of such an account since the last refresh started (keptRefreshWanted),
// and refreshes one account at most per scheduled round, the probes until
// the next one included (keptRoundRefreshed); none of the accounts whose
// token has expired (renewDue) counts against it. A refresh that ends
// after the next scheduled round has started takes that round's turn.
// First the loop reads Magpie's kept quotas again within keptRereadWait,
// and applies the cards of these accounts (takeKeptOnly), so that the
// account it refreshes is still due by Magpie's latest cards: an account
// Magpie has read again meanwhile, or whose card no longer has an error,
// takes no turn. The account is the one keptRefreshPick then ranks first:
// so that every account has its turn, and no turn is lost to an account
// that comes later in the round. The account is locked from then on until
// the loop takes the result (keptLocked); see finishKeptJob for the
// result.
func (e *Engine) startKeptRefresh(ctx context.Context) bool {
	if e.keptJob != nil {
		return false
	}
	if !e.keptRefreshWanted || e.keptRoundRefreshed || ctx.Err() != nil {
		e.keptRefreshWanted = false
		return false
	}
	e.keptRefreshWanted = false
	if e.keptRefreshPick(e.now()) == nil {
		return false
	}
	read, cancelRead := context.WithTimeout(ctx, keptRereadWait)
	kept, err := e.host.KeptQuotas(read)
	cancelRead()
	if err != nil {
		e.logf("debug", "读取 Magpie 额度记录失败，本轮不刷新：%v", err)
		return false
	}
	e.takeKeptOnly(ctx, kept)
	now := e.now()
	cred := e.keptRefreshPick(now)
	if cred == nil {
		return true
	}
	record := e.keptRecord(cred.AuthIndex)
	jobCtx, cancel := context.WithCancel(ctx)
	job := &keptJob{stop: ctx, ctx: jobCtx, cancel: cancel,
		result: make(chan refreshResult, 1), asks: make(chan keptAsk),
		cred: cred, record: record, tried: record.Tried, previous: record.Sent, at: now.Unix(),
		before: e.keptAt[cred.AuthIndex]}
	e.keptJob = job
	go e.sendKeptRefresh(job, cred.AuthIndex)
	return true
}

// sendKeptRefresh, the goroutine of job, has Magpie refresh the account
// pin within keptJobTimeout, and hands the result to the loop. The
// context it gives the host asks for no refresh unless the account's card,
// which the host reads once more right before, is still keptRefreshAge old
// (host.WithStaleAge), and has the loop save state.json right before the
// refresh is sent (askSave). It reads nothing else: when the refresh
// answered no card, the loop reads Magpie's kept quotas after it itself
// (finishKeptJob).
//
// A panic is logged and handed over as the refresh's error, so that the
// loop is not left waiting. Whether the refresh was sent is then unknown,
// so it counts as sent: its time of sending stays.
func (e *Engine) sendKeptRefresh(job *keptJob, pin string) {
	var r refreshResult
	defer func() {
		if p := recover(); p != nil {
			e.logf("error", "后台额度刷新异常：%v\n%s", p, debug.Stack())
			r = refreshResult{err: fmt.Errorf("内部错误：%v", p), sent: true}
		}
		job.result <- r
	}()
	refresh, cancel := context.WithTimeout(job.ctx, keptJobTimeout())
	defer cancel()
	sending := host.WithBeforeSend(host.WithStaleAge(refresh, keptRefreshAge), func() error {
		return job.askSave(refresh)
	})
	r = e.requestRefresh(sending, pin)
}

// askSave asks the loop to record the refresh as sent and save state.json
// (answerKeptAsk), and waits for the answer within ctx and keptAskWait.
// It fails with errKeptLoopBusy when the loop does not answer in time, and
// with errKeptSendLate when the answer's sendBy has passed; the refresh is
// then not sent.
func (j *keptJob) askSave(ctx context.Context) error {
	wait, cancel := context.WithTimeoutCause(ctx, keptAskWait, errKeptLoopBusy)
	defer cancel()
	ask := keptAsk{ctx: wait, reply: make(chan keptAnswer, 1)}
	select {
	case j.asks <- ask:
	case <-wait.Done():
		return context.Cause(wait)
	}
	var a keptAnswer
	select {
	case a = <-ask.reply:
	case <-wait.Done():
		// An answer that came at the same time wins, so that the loop and
		// the host agree on whether the refresh was recorded.
		select {
		case a = <-ask.reply:
		default:
			return context.Cause(wait)
		}
	}
	if a.err == nil && time.Now().After(a.sendBy) {
		return errKeptSendLate
	}
	return a.err
}

// answerKeptAsk records the refresh of job as tried and as sent, and saves
// state.json (prewriteKeptSent), unless its goroutine no longer waits for
// the answer, or the account is no longer monitored as one whose quota
// comes only from Magpie (keptOnlyMonitored), as when the Claude
// monitoring was switched off meanwhile. Configure may switch it off
// while state.json is saved, so the account is checked again once the
// save is done: the refresh is then taken back, as one found not sent
// after the save (prewriteKeptSent), and not sent. The time of trying is
// recorded only now, so that no other save of the loop writes it for a
// refresh that is not sent. The time of sending stays the one written
// ahead to state.json until the refresh has returned (finishKeptJob), so
// that no save of the loop writes a time before the refresh is sent; the
// answer's sendBy keeps the goroutine from sending after that time. The
// answer is the last thing it does: the goroutine goes on at once.
func (e *Engine) answerKeptAsk(job *keptJob, ask keptAsk) {
	if ask.ctx.Err() != nil {
		ask.reply <- keptAnswer{err: context.Cause(ask.ctx)}
		return
	}
	if e.keptOnlyMonitored(job.cred.AuthIndex) == nil {
		ask.reply <- keptAnswer{err: errRefreshAccountGone}
		return
	}
	job.record.Tried = job.at
	limit, _, err := e.prewriteKeptSent(ask.ctx, job.record, job.previous, job.untry)
	if err != nil {
		job.untry()
		ask.reply <- keptAnswer{err: err}
		return
	}
	if e.keptOnlyMonitored(job.cred.AuthIndex) == nil {
		job.untry()
		job.record.Sent = job.previous
		e.dirty = true
		e.saveState()
		ask.reply <- keptAnswer{err: errRefreshAccountGone}
		return
	}
	job.noted = true
	ask.reply <- keptAnswer{sendBy: time.Now().Add(time.Unix(limit, 0).Sub(e.now()))}
}

// keptOnlyMonitored is the account pin when it is loaded, its quota comes
// only from Magpie, and the config the engine has its provider monitored;
// nil otherwise. The config counts as soon as the engine has it
// (Configure): the accounts loaded keep an account whose monitoring was
// switched off until the next round loads them (loadCreds).
func (e *Engine) keptOnlyMonitored(pin string) *Cred {
	e.mu.Lock()
	defer e.mu.Unlock()
	cred := e.creds[pin]
	if cred == nil || !cred.keptOnly() || !e.cfg.Provider(cred.Provider).Monitor {
		return nil
	}
	return cred
}

// untry takes back the time of trying the job recorded.
func (j *keptJob) untry() { j.record.Tried = j.tried }

// finishKeptJob ends the refresh in progress with r, its result, and
// returns what the loop made of it. ctx is for what it reads and applies:
// the loop's own, or that of the manual refresh waiting for the job
// (awaitKeptJob), which then ends no later than the manual refresh.
//
// The job ends first, which unlocks the account (keptLocked), and the
// loop applies one card of it (settleRefresh): the card the refresh
// answered, when it answered one; otherwise, as for a host that is not a
// host.KeptRefresher or a refresh that failed, the account's card of
// Magpie's kept quotas read again within keptRereadWait. No read applied
// a card of the account while the refresh ran, so the account ends with
// this card, and the next read of the kept quotas applies as usual. A
// host.KeptRefresher's refresh brought a new reading when it answered
// without an error, which it does only with a card newer than Magpie's
// reading before the refresh; otherwise the refresh brought one when the
// card read again has a reading newer than the one applied before it.
//
// A refresh that is sent is recorded as tried (store.KeptRefreshState
// Tried), with whether it brought a new reading (noteKeptRefresh), and
// takes the round's turn, also when the account is no longer monitored
// (keptOnlyMonitored), which the loop checks right before it applies the
// card: no card of an account no longer monitored is applied, so it sends
// no notification either, and its refresh counts as a new reading when
// the host answered without an error. Its
// time of sending, written ahead to state.json before it was sent
// (answerKeptAsk), becomes the time the refresh returned when that is
// sooner: never before it was sent. The host sends none when the
// account's card it reads right before is a reading younger than
// keptRefreshAge without an error (host.ErrRefreshNotDue), as when Magpie
// read the account meanwhile, or the card is one takeKeptOnly could not
// apply: the refresh then counts as not sent, and the account shows no
// error for it. The account is still recorded as tried, so that it makes
// way for keptRefreshGap and the accounts after it have their turn; and
// the loop is asked for another refresh (keptRefreshWanted), which the
// round's turn, still unused, may go to. One not sent because the loop did
// not save state.json in time (errKeptLoopBusy) is not recorded as tried,
// shows no error either, and asks for another refresh. One the host
// refused because the account was refreshed within its gap
// (host.ErrRefreshLimited), as by a refresh Lamplighter did not record,
// is no failure either: it is not recorded as tried, shows no error and
// asks for another refresh, and the account is not picked again until
// keptSendGap has passed (keptLimited), the gap the host keeps for a
// Claude account. One not sent for
// another reason, as when state.json cannot be saved before it
// (prewriteKeptSent) or the host refuses it (host.ErrRefreshUnsent), such
// as for an account Magpie cannot refresh, does not take the round's turn
// either, but is recorded as tried and as a failure (noteKeptRefresh), and
// asks for another refresh: the account waits for keptRefreshGap, and the
// turn goes to the next account due, which an account the host keeps
// refusing would otherwise never leave. For a refresh not sent after the
// save before it, the time of trying is taken back before state.json
// takes back the time of sending, so that state.json keeps neither until
// the loop records the try again in memory, which its next save writes.
// Its error becomes the account's error on the page in either case,
// unless the refresh was no longer due.
//
// When the loop is stopping, also when it stops while it reads the kept
// quotas again, the times of a refresh not sent are taken back, and
// nothing else is applied: no card, and no record of whether the refresh
// brought a new reading.
func (e *Engine) finishKeptJob(ctx context.Context, cfg config.Config, r refreshResult) keptOutcome {
	job := e.keptJob
	stopping := job.stopped || job.stop.Err() != nil
	// The job ends first, so that it ends even when what follows fails.
	e.keptJob = nil
	job.cancel()
	pin := job.cred.AuthIndex
	if r.sent && job.noted {
		if at := ceilUnix(e.now()); at < job.record.Sent {
			job.record.Sent = at
			e.dirty = true
		}
	}
	e.settleSent(job.record, r.sent, job.noted, job.previous, job.untry)
	if !r.sent {
		job.untry()
	} else if job.record.Tried != job.at {
		job.record.Tried = job.at
		e.dirty = true
	}
	out := keptOutcome{pin: pin, sent: r.sent}
	if stopping {
		out.err = context.Cause(job.ctx)
		return out
	}
	if r.sent {
		e.keptRoundRefreshed = true
	}
	if !r.answered && e.keptOnlyMonitored(pin) != nil {
		reread, cancel := context.WithTimeout(ctx, keptRereadWait)
		r.kept, r.keptErr = e.host.KeptQuotas(reread)
		cancel()
		if job.stop.Err() != nil {
			// The loop stopped while it read: the read failed for the
			// stop, which tells nothing of the refresh.
			out.err = context.Cause(job.stop)
			return out
		}
	}
	cred := e.keptOnlyMonitored(pin)
	if cred == nil {
		// The account is no longer monitored: no card of it is applied.
		if r.sent {
			e.noteKeptRefresh(pin, r.err == nil)
		}
		out.err = errRefreshAccountGone
		return out
	}
	label := labelFor(providers.Title(cred.Provider), cred)
	err := e.settleRefresh(ctx, cred, job.before, r)
	out.err = err
	switch {
	case errors.Is(err, host.ErrRefreshNotDue):
		job.record.Tried = job.at
		e.dirty = true
		e.keptRefreshWanted = true
		e.logf("debug", "Magpie 刚读过 %s 的额度，没有刷新", label)
		return out
	case !r.sent && errors.Is(err, errKeptLoopBusy):
		e.keptRefreshWanted = true
		e.logf("debug", "后台循环繁忙，这次没有刷新 %s 的额度", label)
		return out
	case !r.sent && errors.Is(r.err, host.ErrRefreshLimited):
		if e.keptLimited == nil {
			e.keptLimited = map[string]time.Time{}
		}
		e.keptLimited[pin] = time.Unix(job.at, 0).Add(keptSendGap)
		e.keptRefreshWanted = true
		e.logf("debug", "%s 刚刷新过，这次没有刷新：%v", label, r.err)
		return out
	case !r.sent:
		job.record.Tried = job.at
		e.keptRefreshWanted = true
	}
	e.noteKeptRefresh(pin, err == nil)
	e.renewElapsed(ctx, cfg, cred)
	if err == nil {
		e.noteCredentialOK(ctx, cred, sourceQuery)
	} else {
		e.logf("warn", "额度刷新失败：%s：%v", label, err)
	}
	e.mu.Lock()
	if err != nil {
		e.pollErrs[pin] = err.Error()
	} else {
		delete(e.pollErrs, pin)
	}
	e.mu.Unlock()
	return out
}

// awaitKeptJob makes a manual refresh of cred, an account whose quota
// comes only from Magpie, wait for the scheduled refresh of cred in
// progress, if any. Meanwhile the loop answers the job's request to save
// state.json, as it would when idle. answered tells that the manual
// refresh is answered with err: the error of the scheduled refresh when it
// was sent, which the loop settles within ctx, as the manual refresh would
// its own; errKeptRefreshPending when renew ends first at the end of the
// manual refresh, which then reads nothing, as the account is locked
// (keptLocked) and keeps the last reading applied; the cause of renew
// when the loop stops. Otherwise, as when no such refresh is in progress
// or it was not sent, the manual refresh goes on by itself.
func (e *Engine) awaitKeptJob(ctx, renew context.Context, cfg config.Config, cred *Cred) (answered bool, err error) {
	job := e.keptJob
	if job == nil || job.cred.AuthIndex != cred.AuthIndex {
		return false, nil
	}
	for {
		select {
		case ask := <-job.asks:
			e.answerKeptAsk(job, ask)
		case r := <-job.result:
			out := e.finishKeptJob(ctx, cfg, r)
			return out.sent, out.err
		case <-renew.Done():
			if !timeUp(renew) {
				return true, context.Cause(renew)
			}
			return true, fmt.Errorf("Magpie 刷新额度失败，已显示 Magpie 记下的读数：%w", errKeptRefreshPending)
		}
	}
}

// stopKeptRefresh cancels the refresh in progress, and waits for its
// goroutine to end, so that the loop's last save holds what it made of it
// (finishKeptJob).
func (e *Engine) stopKeptRefresh(cfg config.Config) {
	job := e.keptJob
	if job == nil {
		return
	}
	job.stopped = true
	job.cancel()
	for e.keptJob == job {
		select {
		case ask := <-job.asks:
			e.answerKeptAsk(job, ask)
		case r := <-job.result:
			e.finishKeptJob(job.stop, cfg, r)
		}
	}
}
