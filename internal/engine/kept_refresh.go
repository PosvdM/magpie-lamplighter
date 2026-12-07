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

// keptJobTimeout bounds a scheduled refresh from its start to the
// reading after it: scheduledRenewTimeout for the refresh, plus the wait
// for the save before it is sent (keptAskWait), which would otherwise take
// the time of the refresh.
func keptJobTimeout() time.Duration { return scheduledRenewTimeout + keptAskWait }

// keptJob is the scheduled refresh in progress of an account whose quota
// comes only from Magpie (startKeptRefresh). Its goroutines only wait for
// Magpie: one reads Magpie's kept quotas before the account is picked,
// the next has Magpie refresh the account and reads the kept quotas again
// when needed (fetchRefresh). All else is done by the loop: applying the
// cards, picking the account, the refresh record and saving state.json.
// The loop takes what each goroutine brings from results, and the request
// to save state.json right before the refresh is sent from asks, as it
// takes commands from cmdCh. The fields other than the channels belong to
// the loop.
type keptJob struct {
	// ctx ends when the loop stops, and once the job has ended.
	ctx    context.Context
	cancel context.CancelFunc
	// results gets one keptStep from each goroutine of the job: first the
	// reading before the pick, then the refresh. Its room for one lets
	// the goroutine end without waiting for the loop.
	results chan keptStep
	// asks gets the request to save state.json right before the refresh
	// is sent (host.BeforeSend).
	asks chan keptAsk
	// cred is the account refreshed, nil until it is picked.
	cred *Cred
	// record is the account's refresh record; tried and previous are its
	// times of trying and of sending before the job, and at the time of
	// trying the job records once the refresh is sent, or turns out no
	// longer due (takeKeptStep). before is the time of the account's
	// reading applied before the refresh.
	record          *store.KeptRefreshState
	tried, previous int64
	at              int64
	before          time.Time
	// noted is set once the loop has recorded the refresh as sent and
	// saved state.json (markKeptSent).
	noted bool
}

// keptStep is what a goroutine of a keptJob brought.
type keptStep struct {
	// refreshed is false for the reading before the pick, which is kept
	// and err, and true for the refresh, which is result.
	refreshed bool
	kept      []host.KeptQuota
	err       error
	result    refreshResult
}

// keptAsk is the request of a keptJob's goroutine to save state.json
// right before the refresh is sent. ctx ends when the goroutine no longer
// waits for the answer, which goes to reply, with room for one.
type keptAsk struct {
	ctx   context.Context
	reply chan error
}

// keptOutcome is what the loop made of a keptStep (takeKeptStep).
type keptOutcome struct {
	// read tells that the kept quotas read before the pick were applied.
	read bool
	// done tells that the job has ended; pin is then the account
	// refreshed, "" for none, sent whether the refresh was sent, and err
	// the refresh's error as refreshKept gives it.
	done bool
	pin  string
	sent bool
	err  error
}

// errKeptLoopBusy is the cause of a scheduled refresh not sent because the
// loop did not save state.json within keptAskWait.
var errKeptLoopBusy = errors.New("后台循环繁忙，没有发出刷新请求")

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

// keptResults is the results channel of the refresh in progress, nil for
// none.
func (e *Engine) keptResults() chan keptStep {
	if e.keptJob == nil {
		return nil
	}
	return e.keptJob.results
}

// startKeptRefresh starts having Magpie refresh the quota of one account
// whose quota comes only from Magpie and whose kept reading has grown old,
// and reports whether it started. The loop runs it at the end of each
// pass. A Claude refresh can wait for Claude Code's /usage, so the job
// waits for Magpie in goroutines of its own (keptJob), and the loop goes
// on with its other work meanwhile. One refresh runs at a time.
//
// It runs only when a scheduled round or a probe read Magpie's kept quota
// of such an account since the last refresh started (keptRefreshWanted),
// and refreshes one account at most per scheduled round, the probes until
// the next one included (keptRoundRefreshed); none of the accounts whose
// token has expired (renewDue) counts against it. A refresh that ends
// after the next scheduled round has started takes that round's turn.
// First the job reads Magpie's kept quotas again, and the loop applies the
// cards of these accounts (takeKeptOnly), so that the account it refreshes
// is still due by Magpie's latest cards: an account Magpie has read again
// meanwhile, or whose card no longer has an error, takes no turn. The
// account is the one keptRefreshPick then ranks first: so that every
// account has its turn, and no turn is lost to an account that comes later
// in the round. See takeKeptStep for the refresh.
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
	jobCtx, cancel := context.WithCancel(ctx)
	job := &keptJob{ctx: jobCtx, cancel: cancel, results: make(chan keptStep, 1), asks: make(chan keptAsk)}
	e.keptJob = job
	e.goKept(job, false, func() keptStep {
		read, cancelRead := context.WithTimeout(jobCtx, keptRereadWait)
		defer cancelRead()
		kept, err := e.host.KeptQuotas(read)
		return keptStep{kept: kept, err: err}
	})
	return true
}

// goKept runs f, a goroutine of job, and hands its keptStep to the loop.
// A panic is logged and handed over as the step's error, so that the loop
// is not left waiting; refreshed tells which step f is.
func (e *Engine) goKept(job *keptJob, refreshed bool, f func() keptStep) {
	go func() {
		var step keptStep
		defer func() {
			if r := recover(); r != nil {
				e.logf("error", "后台额度刷新异常：%v\n%s", r, debug.Stack())
				err := fmt.Errorf("内部错误：%v", r)
				step = keptStep{refreshed: refreshed, err: err, result: refreshResult{err: err}}
			}
			job.results <- step
		}()
		step = f()
	}()
}

// sendKeptRefresh, run by the goroutine of job, has Magpie refresh the
// account pin. The context it gives the host asks for no refresh unless
// the account's card, which the host reads once more right before, is
// still keptRefreshAge old (host.WithStaleAge), and has the loop save
// state.json right before the refresh is sent (askSave).
func (e *Engine) sendKeptRefresh(job *keptJob, pin string) refreshResult {
	refresh, cancel := context.WithTimeout(job.ctx, keptJobTimeout())
	defer cancel()
	sending := host.WithBeforeSend(host.WithStaleAge(refresh, keptRefreshAge), func() error {
		return job.askSave(refresh)
	})
	return e.fetchRefresh(job.ctx, sending, pin)
}

// askSave asks the loop to record the refresh as sent and save state.json
// (answerKeptAsk), and waits for the answer within ctx and keptAskWait.
// It fails with errKeptLoopBusy when the loop does not answer in time; the
// refresh is then not sent.
func (j *keptJob) askSave(ctx context.Context) error {
	wait, cancel := context.WithTimeoutCause(ctx, keptAskWait, errKeptLoopBusy)
	defer cancel()
	ask := keptAsk{ctx: wait, reply: make(chan error, 1)}
	select {
	case j.asks <- ask:
	case <-wait.Done():
		return context.Cause(wait)
	}
	select {
	case err := <-ask.reply:
		return err
	case <-wait.Done():
		// An answer that came at the same time wins, so that the loop and
		// the host agree on whether the refresh was recorded.
		select {
		case err := <-ask.reply:
			return err
		default:
			return context.Cause(wait)
		}
	}
}

// answerKeptAsk records the refresh of job as tried and as sent, and saves
// state.json (markKeptSent), unless its goroutine no longer waits for the
// answer. The time of trying is recorded only now, so that no other save
// of the loop writes it for a refresh that is not sent. The answer is the
// last thing it does: the goroutine goes on at once.
func (e *Engine) answerKeptAsk(job *keptJob, ask keptAsk) {
	if ask.ctx.Err() != nil {
		ask.reply <- context.Cause(ask.ctx)
		return
	}
	job.record.Tried = job.at
	err := e.markKeptSent(ask.ctx, job.record, job.previous, job.untry)
	if err != nil {
		job.untry()
	}
	job.noted = err == nil
	ask.reply <- err
}

// untry takes back the time of trying the job recorded.
func (j *keptJob) untry() {
	if j.record != nil {
		j.record.Tried = j.tried
	}
}

// takeKeptStep applies step, what a goroutine of the refresh in progress
// brought, and returns what the loop made of it.
//
// After the reading before the pick, it applies the cards (takeKeptOnly),
// picks the account (keptRefreshPick) and starts the refresh. The job ends with nothing refreshed when the reading failed or
// no account is due.
//
// After the refresh: a refresh that is sent is recorded as tried
// (store.KeptRefreshState Tried), with whether it brought a new reading
// (noteKeptRefresh), and takes the round's turn. The host sends none when
// the account's card it reads right before is a reading younger than
// keptRefreshAge without an error (host.ErrRefreshNotDue), as when Magpie
// read the account meanwhile, or the card is one takeKeptOnly could not
// apply: the refresh then counts as not sent, and the account shows no
// error for it. The account is still recorded as tried, so that it makes
// way for keptRefreshGap and the accounts after it have their turn; and
// the loop is asked for another refresh (keptRefreshWanted), which the
// round's turn, still unused, may go to. One not sent because the loop did
// not save state.json in time (errKeptLoopBusy) is not recorded as tried,
// shows no error either, and asks for another refresh. One not sent for
// another reason, as when state.json cannot be saved before it
// (markKeptSent) or the host refuses it (host.ErrRefreshUnsent), counts
// for none of them. The time of trying goes into state.json with the save
// right before the refresh is sent (answerKeptAsk); for a refresh not
// sent after that save, it is taken back before state.json takes back the
// time of sending, so that state.json keeps neither. Its
// error becomes the account's error on the page in either case, unless
// the refresh was no longer due.
//
// When the loop is stopping, the times of a refresh not sent are taken
// back, and nothing else is applied.
func (e *Engine) takeKeptStep(cfg config.Config, step keptStep) keptOutcome {
	job := e.keptJob
	ctx := job.ctx
	stopping := ctx.Err() != nil
	if !step.refreshed {
		if stopping || step.err != nil {
			if !stopping {
				e.logf("debug", "读取 Magpie 额度记录失败，本轮不刷新：%v", step.err)
			}
			e.endKeptJob()
			return keptOutcome{done: true}
		}
		e.takeKeptOnly(ctx, step.kept)
		now := e.now()
		cred := e.keptRefreshPick(now)
		if cred == nil {
			e.endKeptJob()
			return keptOutcome{read: true, done: true}
		}
		record := e.keptRecord(cred.AuthIndex)
		job.cred, job.record = cred, record
		job.tried, job.previous, job.at = record.Tried, record.Sent, now.Unix()
		job.before = e.keptAt[cred.AuthIndex]
		pin := cred.AuthIndex
		e.goKept(job, true, func() keptStep {
			return keptStep{refreshed: true, result: e.sendKeptRefresh(job, pin)}
		})
		return keptOutcome{read: true}
	}
	defer e.endKeptJob()
	r := step.result
	pin := job.cred.AuthIndex
	e.settleSent(job.record, r.sent, job.noted, job.previous, job.untry)
	if !r.sent {
		job.untry()
	} else if job.record.Tried != job.at {
		job.record.Tried = job.at
		e.dirty = true
	}
	out := keptOutcome{done: true, pin: pin, sent: r.sent}
	if stopping {
		out.err = context.Cause(ctx)
		return out
	}
	e.mu.Lock()
	cred := e.creds[pin]
	e.mu.Unlock()
	if cred == nil {
		// The account is no longer loaded: its card is not applied.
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
	}
	if r.sent {
		e.keptRoundRefreshed = true
		e.noteKeptRefresh(pin, err == nil)
	}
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

// endKeptJob ends the refresh in progress.
func (e *Engine) endKeptJob() {
	if job := e.keptJob; job != nil {
		job.cancel()
		e.keptJob = nil
	}
}

// awaitKeptJob makes a manual refresh of cred, an account whose quota
// comes only from Magpie, wait for the scheduled refresh in progress when
// it refreshes cred, or has not picked its account yet. Meanwhile the
// loop answers the job's request to save state.json and applies what its
// goroutines bring, as it would when idle. answered tells that the manual
// refresh is answered with err: the error of the scheduled refresh when it was sent;
// errKeptRefreshPending, with Magpie's last reading applied, when renew
// ends first at the end of the manual refresh; the cause of renew when the
// loop stops. Otherwise, as when no such refresh is in progress or it was
// not sent, the manual refresh goes on by itself.
func (e *Engine) awaitKeptJob(ctx, renew context.Context, cfg config.Config, cred *Cred) (answered bool, err error) {
	for {
		job := e.keptJob
		if job == nil || (job.cred != nil && job.cred.AuthIndex != cred.AuthIndex) {
			return false, nil
		}
		select {
		case ask := <-job.asks:
			e.answerKeptAsk(job, ask)
		case step := <-job.results:
			if out := e.takeKeptStep(cfg, step); out.done && out.pin == cred.AuthIndex && out.sent {
				return true, out.err
			}
		case <-renew.Done():
			if !timeUp(renew) {
				return true, context.Cause(renew)
			}
			before := e.keptAt[cred.AuthIndex]
			return true, e.settleRefresh(ctx, cred, before, e.unaskedRefresh(ctx, errKeptRefreshPending))
		}
	}
}

// stopKeptRefresh cancels the refresh in progress, and waits for its
// goroutine to end, so that the loop's last save holds what it made of it
// (takeKeptStep).
func (e *Engine) stopKeptRefresh(cfg config.Config) {
	for e.keptJob != nil {
		job := e.keptJob
		job.cancel()
		select {
		case ask := <-job.asks:
			e.answerKeptAsk(job, ask)
		case step := <-job.results:
			e.takeKeptStep(cfg, step)
		}
	}
}
