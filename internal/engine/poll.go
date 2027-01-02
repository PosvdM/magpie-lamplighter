package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/failure"
	"github.com/PosvdM/magpie-lamplighter/internal/host"
	"github.com/PosvdM/magpie-lamplighter/internal/ignite"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
	"github.com/PosvdM/magpie-lamplighter/internal/providers"
	"github.com/PosvdM/magpie-lamplighter/internal/quota"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// Cred is one monitored credential.
type Cred struct {
	ID        string `json:"id"`
	AuthIndex string `json:"auth_index"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	// HostProvider is Magpie's provider id, which can be an alias of
	// Provider.
	HostProvider string `json:"host_provider,omitempty"`
	Email        string `json:"email,omitempty"`
	// User is Magpie's name of the account (host.Account.User).
	User     string `json:"user,omitempty"`
	Disabled bool   `json:"disabled"`
	// Note names the account: account_names, else Magpie's label when it
	// is not the email.
	Note string `json:"note,omitempty"`
	// Suffix tells accounts apart: "#" and the account name, such as
	// "#主力号", or the masked email of an unnamed account, such as "#rk".
	Suffix string `json:"suffix,omitempty"`
	// MagpiePlan is the plan Magpie's account list gives the account
	// (host.Account.Plan). It is the raw plan of an account whose usage
	// Magpie withholds (usageWithheld) or that Magpie reads only when
	// asked (askedOnly).
	MagpiePlan string `json:"-"`
}

// usageWithheld reports whether Magpie reads no usage of cred
// (providers.UsageWithheld): Lamplighter then has no quota of it, neither
// reads Magpie's kept quota of it nor asks Magpie to refresh it; it is
// ignited at every slot all the same.
func (c *Cred) usageWithheld() bool { return providers.UsageWithheld(c.HostProvider) }

// keptOnly reports whether the quota of cred comes only from Magpie
// (providers.Provider Kept), as a Claude account's does: Lamplighter reads
// no credential of it and asks its vendor nothing. See queryKept.
func (c *Cred) keptOnly() bool {
	p := providers.Lookup(c.Provider)
	return p != nil && p.Kept && !c.usageWithheld()
}

// askedOnly reports whether Magpie reads the quota of cred, whose quota
// comes only from Magpie, only when asked (providers.Provider
// ReadWhenAsked), as an agy-cli account's: each reading has agy send
// Google a request. Lamplighter asks Magpie to read such an account only
// for a manual refresh of that one account from the page or through
// refresh_quotas (refreshAsked), never on a schedule or for a refresh of
// all accounts. Its groups are declared by loadCreds (GroupView asked),
// and automatic ignition never waits for Magpie (keptHeldLocked).
func (c *Cred) askedOnly() bool {
	p := providers.Lookup(c.Provider)
	return p != nil && p.ReadWhenAsked && c.keptOnly()
}

// WindowView is a quota window with its origin.
type WindowView struct {
	quota.Window
	// Source is how applyGroups processed the reading; Shown, see
	// shownSource, is the source the status, the history and the MCP
	// tools give for it, empty for Source.
	Source quota.Source
	Shown  quota.Source
	// ObservedAt is when the reading was applied.
	ObservedAt time.Time
	// ReadAt is when the provider produced the reading; see applyGroups.
	ReadAt time.Time
	// MagpieReadAt is when Magpie read the window, for a reading of
	// Magpie's kept quota: ReadAt, but for a window renewElapsed renewed,
	// that of the reading it renewed, as the renewal is no reading of
	// Magpie's. Such a window has the reset that passed in Elapsed, as
	// has one Magpie gives renewed (quota.Window Elapsed).
	MagpieReadAt time.Time
}

// shown is the source the status, the history and the MCP tools give for
// w (WindowView Shown).
func (w WindowView) shown() quota.Source {
	if w.Shown != "" {
		return w.Shown
	}
	return w.Source
}

// GroupView is the current state of one quota group.
type GroupView struct {
	Key         string
	Provider    string
	AuthIndex   string
	SourceLabel string
	Label       string
	Windows     []WindowView
	// rolling and startKnown copy the ignition observation for model-safe reads.
	rolling    bool
	startKnown bool
	// withheld marks a group of an account whose usage Magpie withholds
	// (Cred.usageWithheld): it never has windows, and loadCreds keeps it
	// so that the account has ignition targets.
	withheld bool
	// unread marks a group of an account whose quota comes only from
	// Magpie, kept without windows while Magpie has no reading of the
	// account that Lamplighter shows (keepUnreadGroups). unreadFive is set
	// with it for a group that had a 5-hour window, or that is the
	// account's main group (providers.Provider KeptGroups): it stays an
	// ignition target, held while Magpie cannot read the account
	// (keptHeldLocked).
	unread     bool
	unreadFive bool
	// asked marks a group of an account Magpie reads only when asked
	// (Cred.askedOnly): loadCreds declares it, and it stays without
	// windows when no reading gives it any, so that the account has
	// ignition targets.
	asked bool
	// placeholder marks a group of an account Magpie reads only when
	// asked whose 5-hour window has the made-up reset of a placeholder
	// (askedVirtual): it shows without that reset, and no alert counts
	// on it. unstarted marks one whose placeholder Magpie read after the
	// last success (askedRolling): the window has not started. A
	// placeholder read before the last success says nothing of the
	// window that success started, so it is placeholder only. The loop
	// sets both (notePlaceholderLocked), so that Status and the MCP tools
	// need not read e.state.
	placeholder bool
	unstarted   bool
}

func (g *GroupView) windows() []quota.Window {
	out := make([]quota.Window, 0, len(g.Windows))
	for _, w := range g.Windows {
		out = append(out, w.Window)
	}
	return out
}

func (g *GroupView) fiveHour() (WindowView, bool) {
	for _, w := range g.Windows {
		if quota.IsFiveHour(w.Window) {
			return w, true
		}
	}
	return WindowView{}, false
}

// usageEvent is a passive reading of the account authIndex taken at at.
type usageEvent struct {
	authIndex string
	groups    []quota.RawGroup
	at        time.Time
	// kept marks a reading from Magpie's kept quota. Magpie can take it
	// with an active query of its own, so unlike response headers it does
	// not show that a request started the 5-hour window.
	kept bool
}

type sampleMark struct {
	at        time.Time
	remaining float64
	reset     int64
}

// ObservePassive queues a passive reading of one account: groups read
// from Magpie's kept quota, or from the rate-limit headers of a response, at
// the time at. It returns at once; the loop applies the reading.
func (e *Engine) ObservePassive(pin string, groups []quota.RawGroup, at time.Time) {
	pin = strings.TrimSpace(pin)
	if pin == "" || len(groups) == 0 {
		return
	}
	if at.IsZero() {
		at = e.now()
	}
	select {
	case e.usageCh <- usageEvent{authIndex: pin, groups: groups, at: at}:
	default:
		// The loop is busy; dropping one passive sample is harmless.
	}
}

// pollKept reads Magpie's kept quotas and applies each account's card
// (takeKept): its reading when it is newer than the last one applied.
// Magpie updates them from the rate-limit data of the requests it serves,
// so they are this plugin's passive data, and the only quota of an account
// whose quota comes only from Magpie (Cred.keptOnly). Such an account
// without a card is noted (noteNoKeptCard); its windows whose reset has
// passed are renewed (renewElapsed), and its alerts run on its windows as
// they stand (keptAlerts), also when Magpie cannot be read. An account
// whose usage Magpie withholds has no reading, and one with a scheduled
// refresh in progress takes no card (keptLocked). An account of a provider
// the config no longer monitors is left alone until the next round
// unloads it (loadCreds): its cards are not taken, and its windows are
// neither renewed nor alerted on.
func (e *Engine) pollKept(ctx context.Context) {
	kept, err := e.host.KeptQuotas(ctx)
	if err != nil {
		e.logf("debug", "读取 Magpie 额度记录失败：%v", err)
	}
	cfg := e.config()
	e.mu.Lock()
	known := make(map[string]bool, len(e.creds))
	var keptOnly []*Cred
	for pin, cred := range e.creds {
		if !cfg.Provider(cred.Provider).Monitor {
			continue
		}
		known[pin] = !cred.usageWithheld()
		if cred.keptOnly() {
			keptOnly = append(keptOnly, cred)
		}
	}
	e.mu.Unlock()
	carded := map[string]bool{}
	for _, k := range kept {
		if !known[k.Pin] {
			continue
		}
		if taken, stale := e.takeKept(ctx, k, true); taken {
			carded[k.Pin] = true
			if stale == nil {
				e.noteKeptCardOK(ctx, k)
			}
		}
	}
	sort.Slice(keptOnly, func(i, j int) bool { return keptOnly[i].AuthIndex < keptOnly[j].AuthIndex })
	for _, cred := range keptOnly {
		if err == nil && !carded[cred.AuthIndex] {
			e.noteNoKeptCard(cred)
		}
		e.renewElapsed(ctx, cfg, cred)
		e.keptAlerts(ctx, cfg, cred)
	}
}

// noteKeptCardOK ends the credential problems a query found of the
// account of k, Magpie's card that takeKept took, when the account's quota
// comes only from Magpie and the card does not say that Magpie's last
// attempt to read it failed (pollKept does not call it for a card older
// than the latest good one, which takeKept leaves out): as the query of
// the account does
// (queryKept), so that a sign-in Magpie reads again ends the problem at
// the next reading of Magpie's kept quotas, with its credential_restored
// event and notification, and a later problem is a new one.
func (e *Engine) noteKeptCardOK(ctx context.Context, k host.KeptQuota) {
	e.mu.Lock()
	cred := e.creds[k.Pin]
	e.mu.Unlock()
	if cred != nil && cred.keptOnly() && !k.Unreadable {
		e.noteCredentialOK(ctx, cred, sourceQuery)
	}
}

// repeatedClaudeCard recognizes the earlier timestamp of the same Claude
// headers. Magpie's NoteClaudeLimits samples the clock twice: claudeReadAt
// uses the first time, withHeardClaude the second (yetone/magpie#12090).
func repeatedClaudeCard(k, last host.KeptQuota, now time.Time) bool {
	if gap := last.ReadAt.Sub(k.ReadAt); gap <= 0 || gap > time.Millisecond {
		return false
	}
	k.ReadAt = last.ReadAt
	if reflect.DeepEqual(k, last) {
		return true
	}
	// Magpie may show the same reading after a reset. Compare it with
	// what renewElapsed shows now, including the exact reset time Magpie
	// must supply as notReadSince. Never advance the saved snapshot.
	last = cloneClaudeCard(last)
	for _, g := range last.Groups {
		for i, w := range g.Windows {
			if w.Reset.After(last.ReadAt) && !w.Reset.After(now) {
				g.Windows[i] = elapsedWindow(w)
			}
		}
	}
	return reflect.DeepEqual(k, last)
}

// cloneClaudeCard owns its slices even if the host reuses them.
func cloneClaudeCard(k host.KeptQuota) host.KeptQuota {
	k.Groups = slices.Clone(k.Groups)
	for i := range k.Groups {
		k.Groups[i].Windows = slices.Clone(k.Groups[i].Windows)
	}
	return k
}

// takeKept applies k, Magpie's kept card of an account, and reports
// whether it is the account's card: an account Magpie reads no usage of,
// or that is not loaded, has none, and a card without groups is none of a
// Codex account. An account with a scheduled refresh in progress
// (keptLocked), or of a provider the config no longer monitors
// (monitored), has none either: nothing of the card is applied, and the
// time of the account's last reading stays, so that the card applies once
// the provider is monitored again. For an account whose quota comes only from Magpie, the
// plan the card names is recorded first, whether the reading is new or
// the same (not for an older card, see below), so that a changed plan resets the notification baselines before the
// new windows are compared with them, and a plan notification that failed
// is sent again (recordPlan); the plan of an account read only when asked
// comes from Magpie's account list instead (noteMagpiePlans), which
// states it with every round, read or not. Then what the card says of
// Magpie's last
// attempt to read the account is noted (noteKeptCard). A card that says
// Magpie has not read the account yet (NotRead) removes its windows
// (pruneKeptWindows) and forgets the time of its last reading. What a card
// that says Magpie's last attempt to read an account it reads on its own
// (Claude) failed does is unreadOf's: the account keeps its groups
// (keepUnreadGroups), and a card that says the account has to be signed in
// again is a credential problem (noteSignInRequired, for a tracked read
// only: track is false for the confirmation of a manual ignition, which
// changes no credential state). An account read only when asked keeps the
// groups loadCreds declares for it instead, and its sign-in is checked by
// its fingerprint. A card whose windows are removed (unreadOf) forgets the
// time of its last reading, so that the same reading applies again once
// Magpie gives it without the error; the account's error on the page becomes the
// card's at once, whatever error it showed before, as nothing else tells
// why its windows are gone. Any other card is applied when it is newer
// than the last one applied (applyKeptQuota).
//
// A good card read before the latest good card taken (keptGood) changes
// nothing, its plan included: the failed reading, the sign-in Magpie
// asked for, the held ignition and the windows stay as they are, as
// Magpie has said more since. A non-nil stale result prevents both
// credential recovery and refresh success. A repeat of the latest Claude
// reading clears only the warning about older cards.
//
// For the confirmation of a manual ignition (track false), which only
// tells whether that ignition worked, a card of an account whose quota
// comes only from Magpie that gives no reading (Unreadable, NotRead
// without groups) changes nothing: no keptTrouble, unread groups, removed
// windows, account error or credential problem, so that automatic
// ignition goes on as before. A good card is applied as for a tracked
// read, with its new reading (applyKeptQuota): it ends what a reading
// ends.
func (e *Engine) takeKept(ctx context.Context, k host.KeptQuota, track bool) (taken bool, stale error) {
	e.mu.Lock()
	cred := e.creds[k.Pin]
	e.mu.Unlock()
	switch {
	case cred == nil || cred.usageWithheld() || e.keptLocked(k.Pin) || !e.monitored(cred):
		return false, nil
	case !cred.keptOnly():
		if len(k.Groups) == 0 {
			return false, nil
		}
		e.applyKeptQuota(ctx, cred, k, track)
		return true, nil
	case !track && (k.Unreadable || k.NotRead && len(k.Groups) == 0):
		return true, nil
	}
	if !k.Unreadable && !(k.NotRead && len(k.Groups) == 0) {
		last := e.keptGood[k.Pin]
		if k.ReadAt.Before(last.ReadAt) {
			if cred.Provider != "claude" || !repeatedClaudeCard(k, last, e.now()) {
				return true, errOlderKeptCard
			}
			stale = errRepeatedClaudeCard
		} else if cred.Provider == "claude" {
			e.keptGood[k.Pin] = cloneClaudeCard(k)
		} else {
			e.keptGood[k.Pin] = host.KeptQuota{ReadAt: k.ReadAt}
		}
		e.mu.Lock()
		if e.pollErrs[k.Pin] == errOlderKeptCard.Error() {
			if trouble := e.keptTrouble[k.Pin]; stale != nil && trouble != "" {
				e.pollErrs[k.Pin] = trouble
			} else {
				delete(e.pollErrs, k.Pin)
			}
		}
		e.mu.Unlock()
		if stale != nil {
			return true, stale
		}
	}
	if k.Plan != "" && e.state != nil && !cred.askedOnly() {
		e.recordPlan(ctx, cred, e.state.PlanFor(k.Pin), k.Plan, e.now())
	}
	e.noteKeptCard(cred, k)
	if k.NotRead && len(k.Groups) == 0 {
		// Magpie has not read the account yet: it has no windows, and
		// the page tells how to have it read (AccountStatus UsageNotRead).
		e.pruneKeptWindows(cred, nil, false)
		delete(e.keptAt, k.Pin)
		delete(e.keptGood, k.Pin)
		return true, nil
	}
	v := unreadOf(cred, k)
	if v.unread {
		e.keepUnreadGroups(cred, k, v)
		if v.signIn && track {
			e.noteSignInRequired(ctx, cred, k)
		}
	}
	if keptDrops(cred, k) {
		if cred.askedOnly() {
			e.pruneKeptWindows(cred, nil, false)
		}
		delete(e.keptAt, k.Pin)
		return true, nil
	}
	e.applyKeptQuota(ctx, cred, k, track)
	return true, nil
}

// unreadVerdict is what a card of an account whose quota comes only from
// Magpie says of the account (unreadOf).
type unreadVerdict struct {
	// unread: the card says Magpie's last attempt to read the account
	// failed, and gives no reading Lamplighter applies; the account keeps
	// its groups (keepUnreadGroups).
	unread bool
	// signIn: Magpie says the account has to be signed in again
	// (host.KeptQuota SignInRequired), a credential problem.
	signIn bool
	// drop: the windows the account shows are removed, and its groups kept
	// without windows, marked unread: the card has only the error, or says
	// the account has to be signed in again, whose windows, if any, are
	// an earlier reading that no longer holds. Otherwise the windows shown
	// stay as they were, an earlier reading whose passed resets are not
	// taken as renewals, and the card's are not applied.
	drop bool
}

// unreadOf decides what k, a card of cred, says of the account, the same
// way however the account stands: while the engine runs with the
// account's windows shown, or after a restart with none. An account read
// only when asked (Cred.askedOnly) is never unread: loadCreds declares its
// groups, and its sign-in is read from agy (noteSignIn). The groups an
// unread account without groups gets are keepUnreadGroups'.
func unreadOf(cred *Cred, k host.KeptQuota) unreadVerdict {
	if !k.Unreadable || cred.askedOnly() {
		return unreadVerdict{}
	}
	return unreadVerdict{unread: true, signIn: k.SignInRequired, drop: len(k.Groups) == 0 || k.SignInRequired}
}

// keptDrops reports whether k, a card of cred, an account whose quota
// comes only from Magpie, removes the windows the account shows
// (takeKept): the card says Magpie's last attempt to read the account
// failed, and has no windows or says the account has to be signed in
// again (unreadOf).
func keptDrops(cred *Cred, k host.KeptQuota) bool {
	return unreadOf(cred, k).drop || k.Unreadable && len(k.Groups) == 0
}

// keptUnread is what the last card of an account whose groups are kept
// without windows (keepUnreadGroups) said: Magpie's reason, and whether
// it is Magpie's word that the account has to be signed in again.
type keptUnread struct {
	reason string
	signIn bool
}

// keepUnreadGroups keeps the quota groups of cred, an account whose quota
// comes only from Magpie and is still in Magpie's account list, when k,
// its card, says Magpie's last attempt to read it failed (v, unreadOf).
// The account stays in its groups, with their keys, labels and ignition
// targets, so that the page, the history and the MCP tools still place it
// there.
//
// v.drop removes the windows and keeps the groups without windows
// (unread). Otherwise the windows Lamplighter shows stay as they are
// (applyKeptQuota does not apply the card's).
//
// An account without groups, as after a restart, gets the provider's
// (providers.Provider KeptGroups), without windows, whatever the card
// holds: the main group always, the others when state.json has a group of
// the account with their key, as one Lamplighter saw before.
func (e *Engine) keepUnreadGroups(cred *Cred, k host.KeptQuota, v unreadVerdict) {
	if v.drop {
		e.pruneKeptWindows(cred, nil, true)
	}
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	e.mu.Lock()
	defer e.mu.Unlock()
	has := false
	for _, g := range e.groups {
		if g.AuthIndex == cred.AuthIndex && g.Provider == cred.Provider {
			has = true
			break
		}
	}
	if !has {
		var defs []quota.RawGroup
		five := map[string]bool{}
		if p := providers.Lookup(cred.Provider); p != nil {
			for i, g := range p.KeptGroups {
				if i == 0 {
					five[g.Key] = true
				} else if e.state == nil || e.state.Groups[prefix+g.Key] == nil {
					continue
				}
				defs = append(defs, g)
			}
		}
		for _, g := range defs {
			key := prefix + g.Key
			e.groups[key] = &GroupView{Key: key, Provider: cred.Provider, AuthIndex: cred.AuthIndex, SourceLabel: g.SourceLabel,
				Label: labelFor(g.SourceLabel, cred), unread: true, unreadFive: five[g.Key]}
		}
	}
	unread := false
	for _, g := range e.groups {
		if g.AuthIndex == cred.AuthIndex && g.unread {
			unread = true
		}
	}
	if unread {
		e.keptUnread[cred.AuthIndex] = keptUnread{reason: k.Reason, signIn: v.signIn}
	} else {
		delete(e.keptUnread, cred.AuthIndex)
	}
}

// noteSignInRequired records the credential of cred, an account whose
// quota comes only from Magpie, as invalid when k, its card, says the
// account has to be signed in again in Magpie (host.KeptQuota
// SignInRequired): a credential_invalid event, a notification and
// credential_invalid in list_quotas, as for a credential a quota query
// found rejected. A new reading of the account lets ignition try again
// (noteKeptReading), and a working query ends the problem
// (noteCredentialOK, from queryKept).
func (e *Engine) noteSignInRequired(ctx context.Context, cred *Cred, k host.KeptQuota) {
	if e.state == nil {
		return
	}
	d := failure.Diagnosis{Reason: failure.ReasonAuth, Summary: k.Reason}
	e.noteCredentialProblem(ctx, cred, e.accountGroup(cred.AuthIndex), d, sourceQuery, "")
}

func (e *Engine) drainUsage(ctx context.Context) {
	for {
		select {
		case ev := <-e.usageCh:
			e.applyUsage(ctx, ev)
		default:
			return
		}
	}
}

func (e *Engine) applyUsage(ctx context.Context, ev usageEvent) {
	now := e.now()
	groups := ev.groups
	if len(groups) == 0 {
		return
	}
	e.mu.Lock()
	cred := e.creds[ev.authIndex]
	e.mu.Unlock()
	if cred == nil || cred.usageWithheld() {
		return
	}
	cfg := e.config()
	if !cfg.Provider(cred.Provider).Monitor {
		return
	}
	readAt := ev.at
	if readAt.IsZero() {
		readAt = now
	}
	e.passiveAt[ev.authIndex] = now
	origin := fromHeaders
	if ev.kept {
		origin = fromMagpie
	}
	e.applyGroupsFrom(ctx, cfg, cred, groups, quota.SourcePassive, origin, now, readAt, true, nil)
}

func maskedSuffix(email string, ordinal int) string {
	local, _, _ := strings.Cut(email, "@")
	runes := []rune(local)
	switch {
	case len(runes) >= 2:
		return "#" + string(runes[len(runes)-2:])
	case len(runes) == 1:
		return "#" + local
	}
	return "#" + strconv.Itoa(ordinal)
}

// maxNameRunes is the longest account name; a longer one is cut and ends
// with "…".
const maxNameRunes = 20

// accountName returns the account name in a note: its first line, cut to
// maxNameRunes characters.
func accountName(note string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(note), "\n")
	runes := []rune(strings.TrimSpace(line))
	if len(runes) > maxNameRunes {
		return string(runes[:maxNameRunes]) + "…"
	}
	return string(runes)
}

// loadCreds reads the account list and assigns account suffixes. A named
// account gets "#" and its name. An unnamed account gets the masked email,
// unless it is the only monitored account of its provider. A named account
// whose suffix equals that of another account of its provider, such as two
// accounts with the same name, also gets the masked email. Accounts of a
// provider whose suffixes are still the same, such as two unnamed accounts
// whose email user names end in the same two characters, are told apart by
// number in the order of their pins (pinLess): the first keeps its suffix,
// and the others get "#2", "#3" and so on after it (uniqueSuffixes).
//
// An account whose usage Magpie withholds, or that Magpie reads only when
// asked, gets its provider's quota groups (providers.Provider Groups)
// without windows until a reading gives it any; they are its ignition
// targets. Their ignition state forgets any observation of the 5-hour
// window that readings left in state.json: a rolling placeholder would
// make every round ignite them, and such a group's 5-hour window is never
// observed (applyGroupsFrom).
func (e *Engine) loadCreds(ctx context.Context, cfg config.Config) ([]*Cred, error) {
	accounts, err := e.host.Accounts(ctx)
	if err != nil {
		return nil, err
	}
	var creds []*Cred
	counts := map[string]int{}
	for _, account := range accounts {
		hostProvider := strings.ToLower(strings.TrimSpace(account.Provider))
		if !hostProviders[hostProvider] {
			if hostProvider != "" && account.On {
				e.logf("debug", "忽略 Magpie 服务 %s 的账号：不支持读取它的凭证", hostProvider)
			}
			continue
		}
		p := providers.Lookup(hostProvider)
		if p == nil || !account.On || strings.TrimSpace(account.Pin) == "" {
			continue
		}
		provider := p.ID
		if !cfg.Provider(provider).Monitor {
			continue
		}
		creds = append(creds, &Cred{
			ID:           account.Pin,
			AuthIndex:    account.Pin,
			Name:         account.Pin,
			Provider:     provider,
			HostProvider: hostProvider,
			Email:        account.Email,
			User:         account.User,
			Note:         accountNote(cfg, account),
			MagpiePlan:   strings.TrimSpace(account.Plan),
		})
		counts[provider]++
	}
	ordinals := map[string]int{}
	masked := make([]string, len(creds))
	taken := map[[2]string]int{}
	for i, cred := range creds {
		ordinals[cred.Provider]++
		if counts[cred.Provider] > 1 {
			masked[i] = maskedSuffix(cred.Email, ordinals[cred.Provider])
		}
		cred.Suffix = masked[i]
		if name := accountName(cred.Note); name != "" {
			cred.Suffix = "#" + name
		}
		taken[[2]string{cred.Provider, cred.Suffix}]++
	}
	for i, cred := range creds {
		if accountName(cred.Note) != "" && taken[[2]string{cred.Provider, cred.Suffix}] > 1 {
			cred.Suffix += masked[i]
		}
	}
	uniqueSuffixes(creds)
	byIndex := make(map[string]*Cred, len(creds))
	for _, cred := range creds {
		byIndex[cred.AuthIndex] = cred
	}
	e.mu.Lock()
	e.retireAbsent(accounts)
	e.creds = byIndex
	e.credsListed = true
	delete(e.pollErrs, "")
	// An account no longer loaded, switched off in Magpie or of a provider
	// not monitored, loses its groups below; it also forgets the time of
	// its last kept reading, so that its first card after it returns is
	// applied even when Magpie has read it no more since.
	for pin := range e.keptAt {
		if byIndex[pin] == nil {
			delete(e.keptAt, pin)
		}
	}
	for pin := range e.keptGood {
		if byIndex[pin] == nil {
			delete(e.keptGood, pin)
		}
	}
	for pin := range e.keptTrouble {
		if byIndex[pin] == nil {
			delete(e.keptTrouble, pin)
		}
	}
	for pin := range e.keptUnread {
		if byIndex[pin] == nil {
			delete(e.keptUnread, pin)
		}
	}
	for pin := range e.keptNotRead {
		if byIndex[pin] == nil {
			delete(e.keptNotRead, pin)
		}
	}
	for pin := range e.keptRefused {
		if byIndex[pin] == nil {
			delete(e.keptRefused, pin)
		}
	}
	for pin := range e.keptLimited {
		if byIndex[pin] == nil {
			delete(e.keptLimited, pin)
		}
	}
	for key, group := range e.groups {
		cred, ok := byIndex[group.AuthIndex]
		if !ok || cred.Provider != group.Provider {
			delete(e.groups, key)
			continue
		}
		group.Label = labelFor(group.SourceLabel, cred)
	}
	for _, cred := range creds {
		withheld, asked := cred.usageWithheld(), cred.askedOnly()
		if !withheld && !asked {
			continue
		}
		for _, g := range providers.Lookup(cred.Provider).Groups {
			key := cred.Provider + ":" + cred.AuthIndex + ":" + g.Key
			if e.groups[key] == nil {
				e.groups[key] = &GroupView{Key: key, Provider: cred.Provider, AuthIndex: cred.AuthIndex, SourceLabel: g.SourceLabel, withheld: withheld, asked: asked}
				if e.state != nil {
					if target := e.state.Scheduler[key]; target != nil && (target.RollingReset || target.ResetObservation != nil) {
						target.RollingReset, target.ResetObservation = false, nil
						e.dirty = true
					}
				}
			}
			e.groups[key].Label = labelFor(g.SourceLabel, cred)
			e.groups[key].withheld, e.groups[key].asked = withheld, asked
		}
	}
	e.mu.Unlock()
	return creds, nil
}

// uniqueSuffixes numbers the accounts of creds whose provider and suffix
// are the same: in the order of their pins (pinLess), the first keeps its
// suffix, and each other gets "#2", "#3" and so on after it, skipping a
// suffix another account has.
func uniqueSuffixes(creds []*Cred) {
	sorted := slices.Clone(creds)
	sort.SliceStable(sorted, func(i, j int) bool { return pinLess(sorted[i].AuthIndex, sorted[j].AuthIndex) })
	taken := map[[2]string]bool{}
	for _, cred := range sorted {
		taken[[2]string{cred.Provider, cred.Suffix}] = true
	}
	seen := map[[2]string]bool{}
	next := map[[2]string]int{}
	for _, cred := range sorted {
		key := [2]string{cred.Provider, cred.Suffix}
		if !seen[key] {
			seen[key] = true
			continue
		}
		if next[key] == 0 {
			next[key] = 1
		}
		for {
			next[key]++
			suffix := cred.Suffix + "#" + strconv.Itoa(next[key])
			if !taken[[2]string{cred.Provider, suffix}] {
				taken[[2]string{cred.Provider, suffix}] = true
				cred.Suffix = suffix
				break
			}
		}
	}
}

// pinLess orders two account pins ("<provider>/<id>"): by the number
// they end with when the rest is the same, as "codex/2" before
// "codex/12", otherwise as strings.
func pinLess(a, b string) bool {
	prefixA, numA := splitTrailingDigits(a)
	prefixB, numB := splitTrailingDigits(b)
	if prefixA == prefixB && numA != "" && numB != "" {
		numA, numB = strings.TrimLeft(numA, "0"), strings.TrimLeft(numB, "0")
		if len(numA) != len(numB) {
			return len(numA) < len(numB)
		}
		if numA != numB {
			return numA < numB
		}
	}
	return a < b
}

// splitTrailingDigits splits s before the digits it ends with.
func splitTrailingDigits(s string) (prefix, digits string) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	return s[:i], s[i:]
}

// hostProviders are the Magpie providers whose accounts are monitored:
// Codex, whose credentials package magpie reads, Claude, and the agy-cli
// plugin's Antigravity accounts, whose quota comes only from Magpie and
// whose sign-in is confirmed from local files (host.IdentityChecker).
// Magpie's own "antigravity" accounts map to the Antigravity provider too,
// but are left out: the agy-cli plugin replaces them, and Magpie reads no
// usage of them (providers.UsageWithheld). The agy-tui plugin's accounts
// are left out as well.
var hostProviders = map[string]bool{"codex": true, "claude": true, "agy-cli": true}

// accountNote returns the name of account: account_names, else Magpie's
// label when the user named the account in Magpie. A label Magpie fills in
// itself, the email or the user ("a@b.com · Team"), is no name: it would
// show the full email in place of the masked label.
func accountNote(cfg config.Config, account host.Account) string {
	if name := cfg.AccountNames[account.Pin]; name != "" {
		return name
	}
	label := strings.TrimSpace(account.Label)
	if label == "" || strings.EqualFold(label, strings.TrimSpace(account.Email)) || strings.EqualFold(label, strings.TrimSpace(account.User)) {
		return ""
	}
	return label
}

// hostAccount is the host's view of cred.
func hostAccount(cred *Cred) host.Account {
	return host.Account{Pin: cred.AuthIndex, Provider: cred.HostProvider, Email: cred.Email, User: cred.User, On: true}
}

// shouldSkipActive reports whether the active query of cred can be skipped at
// slot because a passive update arrived shortly before it. Skipping stops
// after PassiveSkipMaxMinutes so that windows without passive data still
// refresh. Providers without quota in their response headers, and those
// Lamplighter sends no quota query (no Fetch), are never skipped.
func (e *Engine) shouldSkipActive(cfg config.Config, cred *Cred, slot, now time.Time) bool {
	if p := providers.Lookup(cred.Provider); p == nil || p.Headers == nil || p.Fetch == nil || cfg.PassiveSkipSeconds <= 0 {
		return false
	}
	passive, ok := e.passiveAt[cred.AuthIndex]
	if !ok || slot.Sub(passive) > time.Duration(cfg.PassiveSkipSeconds)*time.Second {
		return false
	}
	active, ok := e.activeAt[cred.AuthIndex]
	if !ok || now.Sub(active) >= time.Duration(cfg.PassiveSkipMaxMinutes)*time.Minute {
		return false
	}
	return true
}

// The time of a manual refresh. A tool call through Magpie waits at most
// 50 seconds for the whole refresh, the limit of Lamplighter's own tool
// route (toolTimeout). One RefreshQuota of package magpie takes
// at most 8 seconds for its readings before the refresh and 32 for the
// refresh, in which Magpie's gateway waits at most 30 seconds for one
// quota. Tests shorten them.
var (
	// manualRefreshBudget bounds one manual refresh from its start, the
	// account list included: the refreshes that Magpie runs share it, and
	// end keptRereadWait before it, so that the kept quota can still be
	// read after a refresh that ran out.
	manualRefreshBudget = 48 * time.Second
	// keptRereadWait bounds reading Magpie's kept quota after a refresh
	// whose answer brought no card of the account to apply.
	keptRereadWait = 5 * time.Second
	// replyMargin is left between the end of a manual refresh and the
	// deadline of the request that asked for it, for the reply.
	replyMargin = time.Second
)

// A scheduled round has Magpie refresh the quota of an account whose token
// has expired and is renewed by the refresh (host.Credential
// RenewedByRefresh, a Codex sign-in), at most once per scheduledRenewGap
// for each account; such a round, a probe too, refreshes one of these
// accounts at most (renewDue). Apart from them, a scheduled round and the
// probes until the next one have Magpie refresh one account at most whose
// quota comes only from Magpie and whose kept reading has grown old, in a
// goroutine of their own (startKeptRefresh). Magpie reads no quota of its
// own for an idle account, so without the refresh its kept reading stops
// changing. The gap bounds the refreshes while they keep failing, and one
// refresh of an expired token per round bounds how long a round holds the
// background loop. scheduledRenewTimeout covers what one refresh of
// package magpie takes (refreshLookTimeout and refreshTimeout).
var (
	scheduledRenewGap     = 30 * time.Minute
	scheduledRenewTimeout = 45 * time.Second
)

// keptRefreshAge is how old the kept reading of an account whose quota
// comes only from Magpie (Cred.keptOnly) grows before a scheduled round
// has Magpie refresh it. A Claude refresh can run Claude Code's /usage for
// the account, so an idle Claude account runs Claude Code about once in
// keptRefreshAge. It is also the longest gap between two such refreshes
// of an account that keep failing (keptRefreshGap).
var keptRefreshAge = 6 * time.Hour

// keptSendGap is the least time between two refreshes of one account whose
// quota comes only from Magpie, by hand or scheduled, counted from the
// last one sent (store.KeptRefreshState Sent), also across restarts.
// Package magpie keeps the same gap for a Claude account in memory
// (claudeRefreshGap).
const keptSendGap = 10 * time.Minute

// keptSaveLimit is the longest that saving state.json before a refresh is
// sent may take (markKeptSent): state.json records the refresh as sent
// this much later than the save starts, so that its time is never before
// the moment the refresh is sent, even when Lamplighter stops before it
// saves the exact time.
const keptSaveLimit = 30 * time.Second

// ceilUnix is t in Unix seconds, rounded up: a time of sending recorded
// so is never before the moment it stands for, and a gap counted from it
// never shorter than the gap.
func ceilUnix(t time.Time) int64 {
	if t.Nanosecond() > 0 {
		return t.Unix() + 1
	}
	return t.Unix()
}

// renewDue reports whether a scheduled round may have Magpie refresh the
// quota of cred now, and if so records the refresh as tried.
func (e *Engine) renewDue(cred *Cred) bool {
	now := e.now()
	if e.roundRenewed {
		return false
	}
	if last, ok := e.renewedAt[cred.AuthIndex]; ok && now.Sub(last) < scheduledRenewGap {
		return false
	}
	e.renewedAt[cred.AuthIndex] = now
	e.roundRenewed = true
	return true
}

// keptRecord is the refresh record of the account pin, whose quota comes
// only from Magpie: in state.json, so that its limits hold across
// restarts.
func (e *Engine) keptRecord(pin string) *store.KeptRefreshState {
	if e.state != nil {
		return e.state.KeptRefreshFor(pin)
	}
	r := e.keptMem[pin]
	if r == nil {
		r = &store.KeptRefreshState{}
		e.keptMem[pin] = r
	}
	return r
}

// within reports whether at, Unix seconds (0 for never), lies less than
// gap from now on either side: a time recorded before the clock was set
// back still counts until it is gap away.
func within(now time.Time, at int64, gap time.Duration) bool {
	if at <= 0 {
		return false
	}
	d := now.Sub(time.Unix(at, 0))
	return d > -gap && d < gap
}

// keptSendWait is how long until the account pin, whose quota comes only
// from Magpie, may be refreshed again (keptSendGap); 0 when it may now.
func (e *Engine) keptSendWait(pin string, now time.Time) time.Duration {
	r := e.keptRecord(pin)
	if !within(now, r.Sent, keptSendGap) {
		return 0
	}
	return min(keptSendGap, time.Unix(r.Sent, 0).Add(keptSendGap).Sub(now))
}

// takeKeptOnly applies the cards in kept, Magpie's kept quotas, of the
// loaded accounts whose quota comes only from Magpie (applyKeptCard), of
// the providers the config the engine has monitors: an account of another
// is left alone, without the error of an account Magpie has no card of.
func (e *Engine) takeKeptOnly(ctx context.Context, kept []host.KeptQuota) {
	e.mu.Lock()
	var creds []*Cred
	for _, cred := range e.creds {
		if cred.keptOnly() && e.cfg.Provider(cred.Provider).Monitor {
			creds = append(creds, cred)
		}
	}
	e.mu.Unlock()
	sort.Slice(creds, func(i, j int) bool { return creds[i].AuthIndex < creds[j].AuthIndex })
	for _, cred := range creds {
		e.applyKeptCard(ctx, cred, kept, nil, true)
	}
}

// keptRefreshPick is the account a scheduled refresh (startKeptRefresh)
// refreshes at now, nil for none: of the loaded accounts whose quota
// comes only from Magpie, other than those read only when asked
// (Cred.askedOnly), whose provider the config has monitored
// (keptOnlyMonitored), that are due (keptRefreshOwed), the one whose last
// scheduled refresh was tried earliest, or as early with the lowest pin.
func (e *Engine) keptRefreshPick(now time.Time) *Cred {
	e.mu.Lock()
	var creds []*Cred
	for _, cred := range e.creds {
		if cred.keptOnly() && !cred.askedOnly() && e.cfg.Provider(cred.Provider).Monitor {
			creds = append(creds, cred)
		}
	}
	e.mu.Unlock()
	sort.Slice(creds, func(i, j int) bool { return creds[i].AuthIndex < creds[j].AuthIndex })
	var first *Cred
	var firstTried int64
	for _, cred := range creds {
		if !e.keptRefreshOwed(cred.AuthIndex, now) {
			continue
		}
		if tried := e.keptRecord(cred.AuthIndex).Tried; first == nil || tried < firstTried {
			first, firstTried = cred, tried
		}
	}
	return first
}

// keptRefreshOwed reports whether the account pin, whose quota comes only
// from Magpie, is due for a scheduled refresh (startKeptRefresh), the
// round's one aside: Magpie has no reading of the account, or its reading
// is keptRefreshAge old, no refresh of the account was sent within
// keptSendGap, no scheduled one was tried within keptRefreshGap, and the
// host refused none within keptSendGap because the account was refreshed
// too recently (keptLimited).
func (e *Engine) keptRefreshOwed(pin string, now time.Time) bool {
	if at := e.keptAt[pin]; !at.IsZero() && now.Sub(at) < keptRefreshAge {
		return false
	}
	if within(now, e.keptLimited[pin], keptSendGap) {
		return false
	}
	r := e.keptRecord(pin)
	return e.keptSendWait(pin, now) == 0 && !within(now, r.Tried, e.keptRefreshGap(r))
}

// keptRefreshGap is the least time between two scheduled refreshes of an
// account with the refresh record r (startKeptRefresh): scheduledRenewGap
// after one that failed, doubled with each further failure in a row up to
// keptRefreshAge; and keptRefreshAge while Magpie's card says that its last
// attempt to read the account failed (host.KeptQuota Unreadable): another
// refresh would most likely fail the same way.
func (e *Engine) keptRefreshGap(r *store.KeptRefreshState) time.Duration {
	if r.Unreadable {
		return keptRefreshAge
	}
	gap := scheduledRenewGap
	for i := 1; i < r.Failures && gap < keptRefreshAge; i++ {
		gap *= 2
	}
	return min(gap, keptRefreshAge)
}

// noteKeptRefresh records whether the scheduled refresh of the account pin
// brought a new reading, for keptRefreshGap.
func (e *Engine) noteKeptRefresh(pin string, ok bool) {
	r := e.keptRecord(pin)
	if ok {
		r.Failures = 0
	} else {
		r.Failures++
	}
	e.dirty = true
}

// noteKeptCard records what k, Magpie's kept card of cred, says of its last
// attempt to read the account: for keptRefreshGap, and for the page
// (setKeptTrouble). The error of a card that removes the windows
// (keptDrops) replaces any other the account shows.
func (e *Engine) noteKeptCard(cred *Cred, k host.KeptQuota) {
	if r := e.keptRecord(cred.AuthIndex); r.Unreadable != k.Unreadable {
		r.Unreadable = k.Unreadable
		e.dirty = true
	}
	said := keptSaid{replace: keptDrops(cred, k), notRead: k.NotRead && len(k.Groups) == 0, refused: k.UsageRefused}
	if k.Unreadable {
		said.trouble = keptUnreadable(k).Error()
	}
	e.setKeptTrouble(cred.AuthIndex, said)
}

// noteNoKeptCard records that Magpie's kept quotas, read without an error,
// had no card of cred, an account whose quota comes only from Magpie;
// nothing while the account has a scheduled refresh in progress
// (keptLocked).
func (e *Engine) noteNoKeptCard(cred *Cred) {
	if e.keptLocked(cred.AuthIndex) {
		return
	}
	e.setKeptTrouble(cred.AuthIndex, keptSaid{trouble: errNoKeptCard.Error()})
}

// keptSaid is what Magpie's last card of an account, or the lack of one,
// says of reading it.
type keptSaid struct {
	// trouble is the account's keptTrouble, "" for none.
	trouble string
	// replace shows trouble in place of any other error of the account.
	replace bool
	// notRead and refused are the account's keptNotRead and keptRefused.
	notRead, refused bool
}

// setKeptTrouble sets the keptTrouble, keptNotRead and keptRefused of the
// account pin to said. The account's error on the page follows at once: a
// new trouble shows when the account has no other error, as the account's
// next query would return it, or with replace, and an ended one clears the
// account's error that was it. All of it is set under one lock, so that
// Status never shows the error of one card with the marks of another, such
// as limit notices (AddLimitNotices) beside a sign-in that is gone.
func (e *Engine) setKeptTrouble(pin string, said keptSaid) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if said.notRead {
		e.keptNotRead[pin] = true
	} else {
		delete(e.keptNotRead, pin)
	}
	if said.refused {
		e.keptRefused[pin] = true
	} else {
		delete(e.keptRefused, pin)
	}
	old, trouble := e.keptTrouble[pin], said.trouble
	if trouble == "" {
		delete(e.keptTrouble, pin)
		if old != "" && e.pollErrs[pin] == old {
			delete(e.pollErrs, pin)
		}
		return
	}
	e.keptTrouble[pin] = trouble
	if cur := e.pollErrs[pin]; said.replace || cur == "" || cur == old {
		e.pollErrs[pin] = trouble
	}
}

// keptTroubleOf is the keptTrouble of the account pin, "" for none.
func (e *Engine) keptTroubleOf(pin string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.keptTrouble[pin]
}

// keptUnreadable is the error of a kept card that says Magpie's last
// attempt to read its account failed.
func keptUnreadable(k host.KeptQuota) error {
	if k.Reason == "" {
		return errors.New("Magpie 上次读取这个账号的额度失败")
	}
	return fmt.Errorf("Magpie 上次读取这个账号的额度失败：%s", k.Reason)
}

// manualRefreshEnd is when a manual refresh started at start ends: after
// manualRefreshBudget, or replyMargin before deadline, the deadline of the
// request that asked for it (zero for none), when that is sooner.
func manualRefreshEnd(start, deadline time.Time) time.Time {
	end := start.Add(manualRefreshBudget)
	if !deadline.IsZero() && deadline.Add(-replyMargin).Before(end) {
		end = deadline.Add(-replyMargin)
	}
	return end
}

// queryKind is why an account is queried.
type queryKind int

const (
	// queryOther: a query for an ignition's confirmation or a single
	// active query, which has no account refreshed by Magpie.
	queryOther queryKind = iota
	// queryScheduled: the scheduled round.
	queryScheduled
	// queryProbe: the query around a reset (probes).
	queryProbe
	// queryManual: a manual refresh, with renew set.
	queryManual
	// queryView: a manual refresh only to update what the page shows,
	// such as an account's new name (POST /api/refresh with view): forced;
	// an account whose quota comes only from Magpie is queried without
	// renew, so that Magpie refreshes none of them, and the others as for
	// queryManual.
	queryView
	// queryTool: a manual refresh asked through MCP (refresh_quotas): as
	// queryManual, including a single-account refresh of an account Magpie
	// reads only when asked (Cred.askedOnly); a refresh of all accounts
	// queries such accounts without renew (refreshAsked).
	queryTool
)

// refreshFrom is where a manual refresh (manualPoll) was asked for.
type refreshFrom int

const (
	// fromPage: the refresh button of the page or POST /api/refresh.
	fromPage refreshFrom = iota
	// fromPageView: POST /api/refresh with view (queryView).
	fromPageView
	// fromTool: the refresh_quotas tool (queryTool).
	fromTool
)

// refreshAsked reports whether a query of kind for the round limited to
// onlyAuth ("" for all accounts) may have Magpie read cred, an account
// Magpie reads only when asked (Cred.askedOnly): only a manual refresh of
// that one account from the page (queryManual) or through refresh_quotas
// (queryTool) may.
func refreshAsked(cred *Cred, kind queryKind, onlyAuth string) bool {
	return (kind == queryManual || kind == queryTool) && onlyAuth != "" && onlyAuth == cred.AuthIndex
}

// poll runs one round of active queries. slot is the aligned time this round
// belongs to. onlyAuth limits the round to one credential, for the reset
// probes; force disables the passive skip rule.
func (e *Engine) poll(ctx context.Context, cfg config.Config, slot time.Time, onlyAuth string, force bool) {
	kind := queryScheduled
	if onlyAuth != "" {
		kind = queryProbe
	}
	e.pollWith(ctx, cfg, slot, onlyAuth, force, nil, kind)
}

// manualPoll is the round of a manual refresh (the refresh button, POST
// /api/refresh and the refresh_quotas tool): forced, and an account whose
// quota comes only from Magpie, or whose credential has expired, has
// Magpie refresh its quota (refreshKept). A Claude refresh runs Claude
// Code's /usage.
//
// The whole round, the account list, the active queries and the
// readings of Magpie's kept quota included, ends at the end of the manual
// refresh (manualRefreshEnd): deadline is that of the request that asked
// for the refresh, zero for none. The accounts not queried by then fail
// with errManualTimeUp. The refreshes share renew, which ends
// keptRereadWait before the end, so that the kept quota can still be read
// after a refresh that ran out.
//
// It returns the error of the refresh: for one account, that account's
// error, or errRefreshAccountGone when the account is not loaded; for all,
// only a failed account list. A refreshFailure in it gives the reason
// Magpie could not refresh, or brought no new reading. An account whose
// usage Magpie withholds is not refreshed, and has no error for it.
//
// from tells where the refresh was asked for. From the page view
// (queryView), the round only updates what the page shows: an account
// whose quota comes only from Magpie reads Magpie's kept reading, and
// Magpie refreshes none of them. The other accounts are refreshed as by
// any manual refresh. An account Magpie reads only when asked
// (Cred.askedOnly) is refreshed only by a manual refresh of that one
// account from the page or through refresh_quotas (refreshAsked);
// otherwise it reads Magpie's kept reading.
func (e *Engine) manualPoll(ctx context.Context, cfg config.Config, onlyAuth string, deadline time.Time, from refreshFrom) error {
	end := manualRefreshEnd(time.Now(), deadline)
	round, cancelRound := context.WithDeadlineCause(ctx, end, errManualTimeUp)
	defer cancelRound()
	renew, cancel := context.WithDeadlineCause(round, end.Add(-keptRereadWait), errManualTimeUp)
	defer cancel()
	kind := queryManual
	switch from {
	case fromPageView:
		kind = queryView
	case fromTool:
		kind = queryTool
	}
	errs, listErr := e.pollWith(round, cfg, e.now(), onlyAuth, true, renew, kind)
	switch {
	case listErr != nil:
		return listErr
	case onlyAuth == "":
		return nil
	case errs[onlyAuth] != nil:
		return errs[onlyAuth]
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.creds[onlyAuth] == nil && ctx.Err() == nil {
		// Magpie no longer lists the account as on, or its provider is
		// not monitored.
		return errRefreshAccountGone
	}
	return nil
}

// refreshFailure is a manual refresh that Magpie could not run, with a
// reason that the results of POST /api/refresh and refresh_quotas show as
// it is: a short sentence without account names, emails or Magpie's text.
// A stale refresh ran but brought no new reading; its reason is a whole
// sentence ("Magpie 这次没有读到新额度：…") and may end with the short
// cause that package magpie gives with refresh_stale.
type refreshFailure struct {
	reason  string
	err     error
	stale   bool
	limited bool
	retryAt time.Time
	gap     time.Duration
}

func (f *refreshFailure) Error() string { return f.reason }
func (f *refreshFailure) Unwrap() error { return f.err }

var errRefreshAccountGone = &refreshFailure{reason: "没有找到这个账号：它在 Magpie 中已关闭或已删除，或所属服务未开启监控"}

// errManualTimeUp is the cause of the contexts of a manual refresh that
// reach its end (manualRefreshEnd), and the error of an account the
// refresh had no time left to query.
var errManualTimeUp = &refreshFailure{reason: "超过手动刷新的时限，未完成"}

// timeUp reports whether ctx ended at the end of a manual refresh, not by
// a stop.
func timeUp(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), errManualTimeUp)
}

// refreshReasons are the reasons of the host.Error codes RefreshQuota
// returns when Magpie cannot refresh the account.
var refreshReasons = map[string]string{
	"account_off":         "账号在 Magpie 中已关闭",
	"account_not_found":   "Magpie 中找不到这个账号",
	"gateway_unavailable": "Magpie 网关不可用",
}

// unsentCodes are the host.Error codes of a refresh the host refused
// before sending it.
var unsentCodes = map[string]bool{"account_off": true, "account_not_found": true, "usage_withheld": true}

// errRefreshLimitedReason is the reason of a refresh the host refused
// because the account was refreshed too recently (host.ErrRefreshLimited):
// a Claude account at most once in 10 minutes, as each runs Claude Code.
const errRefreshLimitedReason = "这个账号刚刷新过，请稍后再试"

// refreshStaleCode is the host.Error code of a refresh that Magpie ran
// without a new reading: the account's quota card has an error, is
// deferred, or was not read again. Its Message is a short cause without
// emails or keys.
const refreshStaleCode = "refresh_stale"

// staleRefresh returns the refreshFailure of a refresh that brought no new
// reading, with cause when there is one.
func staleRefresh(cause string, err error) *refreshFailure {
	reason := "Magpie 这次没有读到新额度"
	if cause = truncateText(cause, 120); cause != "" {
		reason += "：" + cause
	}
	return &refreshFailure{reason: reason, err: err, stale: true}
}

// pollWith is poll for a query of kind; a non-nil renew (queryManual,
// queryTool) lets an account whose quota comes only from Magpie, or whose
// credential has expired, have Magpie refresh its quota, within renew's
// deadline. With queryView, renew is for the accounts whose quota does not
// come only from Magpie, which are queried as for queryManual. An account
// Magpie reads only when asked has renew only when refreshAsked allows it.
// It returns the error of each account queried, or the error of the
// account list.
//
// The accounts are queried in the order of Magpie's account list. Only
// the refreshes of a manual refresh (queryManual) of the accounts whose
// quota comes only from Magpie wait until the other accounts are queried:
// a Claude refresh can wait for Claude Code's /usage, and must not take
// the time of the others. When the round queried other accounts first,
// the pending credential notifications are sent before these refreshes
// too; otherwise, as for a refresh of one account, after them.
// A scheduled round and a probe only read Magpie's kept quota of these
// accounts, which is quick; the loop starts a refresh of one of them at
// the end of its pass (startKeptRefresh).
func (e *Engine) pollWith(ctx context.Context, cfg config.Config, slot time.Time, onlyAuth string, force bool, renew context.Context, kind queryKind) (map[string]error, error) {
	start := e.now()
	creds, err := e.loadCreds(ctx, cfg)
	if err != nil {
		err = fmt.Errorf("读取凭证列表失败：%w", err)
		e.mu.Lock()
		if onlyAuth == "" {
			e.pollErrs = map[string]string{"": err.Error()}
		} else {
			// A round of one account keeps the errors of the others.
			e.pollErrs[""] = err.Error()
		}
		e.mu.Unlock()
		e.logf("warn", "%v", err)
		return nil, err
	}
	e.noteMagpiePlans(ctx, creds)
	errs := map[string]string{}
	failed := map[string]error{}
	e.roundRenewed = false
	if kind == queryScheduled {
		e.keptRoundRefreshed = false
	}
	// query queries cred, and reports false when the round has stopped.
	query := func(cred *Cred) bool {
		if timeUp(ctx) {
			// A manual refresh has no time left for this account. An
			// account whose usage Magpie withholds has no quota to
			// refresh, and one Magpie reads only when asked is not
			// refreshed by this round unless refreshAsked allows it, so
			// neither has an error for it.
			if !cred.usageWithheld() && (!cred.askedOnly() || refreshAsked(cred, kind, onlyAuth)) {
				errs[cred.AuthIndex] = errManualTimeUp.Error()
				failed[cred.AuthIndex] = errManualTimeUp
			}
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		now := e.now()
		if !force && e.shouldSkipActive(cfg, cred, slot, now) {
			return true
		}
		credRenew, credKind := renew, kind
		switch {
		case kind == queryView && cred.keptOnly():
			credRenew = nil
		case kind == queryView || kind == queryTool:
			credKind = queryManual
		}
		if cred.askedOnly() && !refreshAsked(cred, kind, onlyAuth) {
			credRenew = nil
		}
		if err := e.queryCredWith(ctx, cfg, cred, true, credRenew, credKind); err != nil {
			errs[cred.AuthIndex] = err.Error()
			failed[cred.AuthIndex] = err
			e.logf("warn", "额度刷新失败：%s：%v", labelFor(providers.Title(cred.Provider), cred), err)
		}
		return true
	}
	var later []*Cred
	others := false
	for _, cred := range creds {
		if onlyAuth != "" && cred.AuthIndex != onlyAuth {
			continue
		}
		if (kind == queryManual || kind == queryTool) && cred.keptOnly() {
			later = append(later, cred)
			continue
		}
		others = true
		if !query(cred) {
			return failed, nil
		}
	}
	// A manual refresh out of time leaves the notices to the next round.
	flushed := false
	if len(later) > 0 && others && ctx.Err() == nil {
		e.flushCredentialNotices(ctx, start)
		flushed = true
	}
	for _, cred := range later {
		if !query(cred) {
			return failed, nil
		}
	}
	e.mu.Lock()
	if onlyAuth == "" {
		e.pollErrs = errs
		e.lastPoll = e.now()
	} else {
		delete(e.pollErrs, onlyAuth)
		for key, value := range errs {
			e.pollErrs[key] = value
		}
	}
	e.mu.Unlock()
	e.dirty = true
	if !flushed && ctx.Err() == nil {
		e.flushCredentialNotices(ctx, start)
	}
	return failed, nil
}

// keptFallback applies Magpie's kept quota of cred, for an account whose
// token has expired. It is an error when Magpie has none.
func (e *Engine) keptFallback(ctx context.Context, cfg config.Config, cred *Cred, track bool) error {
	_, err := e.applyKept(ctx, cred, track)
	if err != nil {
		return fmt.Errorf("凭证已过期，%w", err)
	}
	return nil
}

// applyKept applies Magpie's kept quota of cred when it is newer than the
// last one applied, and returns when Magpie took it. It is an error when
// Magpie has none.
func (e *Engine) applyKept(ctx context.Context, cred *Cred, track bool) (time.Time, error) {
	kept, err := e.host.KeptQuotas(ctx)
	return e.applyKeptFrom(ctx, cred, kept, err, track)
}

// applyKeptFrom is applyKept with kept and err, Magpie's kept quotas as
// KeptQuotas returned them.
func (e *Engine) applyKeptFrom(ctx context.Context, cred *Cred, kept []host.KeptQuota, err error, track bool) (time.Time, error) {
	k, err := e.applyKeptCard(ctx, cred, kept, err, track)
	return k.ReadAt, err
}

// errOlderKeptCard is the error of a query of an account whose quota comes
// only from Magpie that read a good card older than the latest one taken
// (takeKept), when the account has no keptTrouble.
var errOlderKeptCard = errors.New("Magpie 给出的额度记录早于已显示的读数，没有应用")

// errRepeatedClaudeCard is internal: a repeated reading is silent in a
// query, but cannot count as a new reading in a refresh.
var errRepeatedClaudeCard = errors.New("repeated Claude reading")

// errNoKeptCard is the error of an account Magpie has no kept reading of.
var errNoKeptCard = errors.New("Magpie 没有这个账号的额度记录")

// applyKeptCard is applyKeptFrom, returning the account's card (takeKept).
// For an account whose quota comes only from Magpie, a card that says
// Magpie's last attempt to read the account failed is applied, but returns
// that failure (keptUnreadable), and an account without a card is noted
// (noteNoKeptCard), except for the confirmation of a manual ignition
// (track false; see takeKept). A card without groups is none of a Codex
// account.
//
// While the account has a scheduled refresh in progress (keptLocked),
// none of its cards is applied: it returns no card, and the error of the
// last card applied, the account's keptTrouble, nil for none.
func (e *Engine) applyKeptCard(ctx context.Context, cred *Cred, kept []host.KeptQuota, err error, track bool) (host.KeptQuota, error) {
	if err != nil {
		return host.KeptQuota{}, fmt.Errorf("读取 Magpie 额度记录失败：%w", err)
	}
	if e.keptLocked(cred.AuthIndex) {
		if trouble := e.keptTroubleOf(cred.AuthIndex); trouble != "" {
			return host.KeptQuota{}, errors.New(trouble)
		}
		return host.KeptQuota{}, nil
	}
	for _, k := range kept {
		if k.Pin != cred.AuthIndex {
			continue
		}
		taken, stale := e.takeKept(ctx, k, track)
		if !taken {
			continue
		}
		if cred.keptOnly() && k.Unreadable {
			return k, keptUnreadable(k)
		}
		if stale != nil {
			if trouble := e.keptTroubleOf(cred.AuthIndex); trouble != "" {
				return k, errors.New(trouble)
			}
			return k, stale
		}
		return k, nil
	}
	if cred.keptOnly() && track {
		e.noteNoKeptCard(cred)
	}
	return host.KeptQuota{}, errNoKeptCard
}

// applyKeptQuota applies the kept reading k of cred as passive data when it
// is newer than the last one applied to the account. A reading no newer is
// skipped whole.
//
// For an account whose quota comes only from Magpie, a card that says
// Magpie's last attempt to read the account failed is no reading at all:
// its windows may be an earlier reading, or windows Magpie renewed itself
// after their reset without reading the account (elapsed in Magpie's
// internal/provider/subscription_usage.go). They go to no history, total,
// notification or ignition, and the windows of the last good reading stay
// as they were (see keptTrouble). An account Magpie reads only when asked
// (Cred.askedOnly) is the exception: its windows are the reading the user
// last asked for, kept by Magpie as of when it was read while its later
// readings fail, such as each 10-minute reading of the account agy is on
// while agy's sign-in waits to be renewed. They are applied as any good
// card, and the account shows the failure (keptTrouble). A good card lists every window the
// account has: the windows it does not have are removed first
// (pruneKeptWindows), all of them when it has none Lamplighter reads. Its
// new reading lets ignition try again after a credential problem
// (noteKeptReading), and the resets of its 5-hour windows are kept for
// withoutUnknownResets. A full 5-hour window without a reset whose reset is not
// known is left out of the reading (withoutUnknownResets). The card is
// then applied again, whole, when it comes again once the window is no
// longer left out (keptHeld): Magpie may give the same card for hours, and
// a window removed before would otherwise stay removed until its next
// reading.
func (e *Engine) applyKeptQuota(ctx context.Context, cred *Cred, k host.KeptQuota, track bool) {
	keptOnly := cred.keptOnly()
	if keptOnly && k.Unreadable && !cred.askedOnly() {
		return
	}
	again := keptOnly && !k.ReadAt.IsZero() && k.ReadAt.Equal(e.keptAt[k.Pin]) && k.ReadAt.Equal(e.keptHeld[k.Pin])
	if k.ReadAt.IsZero() || !k.ReadAt.After(e.keptAt[k.Pin]) && !again {
		return
	}
	groups := k.Groups
	if keptOnly {
		groups = e.withoutUnknownResets(cred, k.Groups)
		held := windowCount(groups) < windowCount(k.Groups)
		if again && held {
			return
		}
		if held {
			e.keptHeld[k.Pin] = k.ReadAt
		} else {
			delete(e.keptHeld, k.Pin)
		}
	}
	newer := k.ReadAt.After(e.keptAt[k.Pin])
	e.keptAt[k.Pin] = k.ReadAt
	if mark := e.keptRefreshing; keptOnly && newer && !cred.askedOnly() && mark.pin == k.Pin && k.ReadAt.After(mark.before) && e.state != nil {
		// The new reading a refresh Lamplighter asked for brought, before
		// it is applied (shownSource). It must also be newer than the
		// reading applied before the refresh (mark.before), by which
		// settleRefresh tells a new reading: loadCreds forgets keptAt of
		// an account switched off and on again during the refresh, and
		// the old card read again would count otherwise.
		e.state.KeptRefreshFor(k.Pin).Refreshed = k.ReadAt
		e.dirty = true
	}
	if keptOnly {
		// Also for the confirmation of a manual ignition: the reading is
		// not applied again (keptAt), so this is the only time it counts.
		e.noteKeptReading(cred, k.ReadAt)
		e.noteFiveResets(cred, k.Groups)
		e.pruneKeptWindows(cred, k.Groups, false)
		e.mu.Lock()
		delete(e.keptUnread, k.Pin)
		e.mu.Unlock()
	}
	if len(groups) > 0 {
		e.applyUsage(ctx, usageEvent{authIndex: k.Pin, groups: groups, at: k.ReadAt, kept: true})
	}
}

// withoutUnknownResets returns groups, a kept reading of cred, without
// each full 5-hour window without a reset whose reset is not known: the
// reset of the window's last kept reading with one (keptFiveReset) is
// still to come. Magpie then failed to read the reset in Claude Code's
// /usage, and the full window is no reading of the running one: applied,
// it would count as a reset in the history and the recovery notification.
// The window being shown, if any, stays as it is until its
// reset renews it (renewElapsed) or a later reading replaces it; a window
// removed before, as by a card with only an error, stays removed until
// that reset, when the same card is applied again (applyKeptQuota). A
// group left without a window is left out.
func (e *Engine) withoutUnknownResets(cred *Cred, groups []quota.RawGroup) []quota.RawGroup {
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	now := e.now()
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]quota.RawGroup, 0, len(groups))
	for _, g := range groups {
		if !e.keptFiveReset[prefix+g.Key].After(now) {
			out = append(out, g)
			continue
		}
		windows := slices.DeleteFunc(slices.Clone(g.Windows), func(w quota.Window) bool {
			return quota.IsFiveHour(w) && w.Reset.IsZero() && w.Remaining >= 100
		})
		if len(windows) == len(g.Windows) {
			out = append(out, g)
			continue
		}
		if len(windows) > 0 {
			g.Windows = windows
			out = append(out, g)
		}
	}
	return out
}

// windowCount is the number of windows in groups.
func windowCount(groups []quota.RawGroup) int {
	n := 0
	for _, g := range groups {
		n += len(g.Windows)
	}
	return n
}

// noteFiveResets keeps the reset of each 5-hour window in groups, a kept
// reading of cred, that has one (keptFiveReset).
func (e *Engine) noteFiveResets(cred *Cred, groups []quota.RawGroup) {
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, g := range groups {
		for _, w := range g.Windows {
			if quota.IsFiveHour(w) && !w.Reset.IsZero() {
				e.keptFiveReset[prefix+g.Key] = w.Reset
			}
		}
	}
}

// pruneKeptWindows removes the windows of cred, an account whose quota
// comes only from Magpie, that groups, the groups of its kept card, do not
// have, and the groups left without a window, other than those loadCreds
// declares for an account read only when asked (GroupView asked); nil
// groups remove them all.
// Magpie's card has every window of the account Magpie knows of: a window
// it no longer gives, such as the 5-hour window of an account Magpie found
// to have none, or a weekly window of a model the plan no longer has, is
// gone. As when an active query no longer reports a window, the
// notification baseline of a removed window starts afresh when it returns
// (store.WindowState Rebase), and an ignition target that loses its 5-hour
// window forgets its observation of it.
//
// keep, for a card that gives no reading (keepUnreadGroups), removes
// every window and keeps the groups without windows, marked unread. A
// reading ends the unread state: the groups kept unread that it does not
// have are removed, and its windows go to the others.
func (e *Engine) pruneKeptWindows(cred *Cred, groups []quota.RawGroup, keep bool) {
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	have := map[string]bool{}
	read := map[string]bool{}
	for _, g := range groups {
		read[prefix+g.Key] = true
		for _, w := range g.Windows {
			have[prefix+g.Key+"|"+w.ID] = true
		}
	}
	var removed [][2]string
	var lostFive []string
	e.mu.Lock()
	for key, g := range e.groups {
		if g.AuthIndex != cred.AuthIndex || !strings.HasPrefix(key, prefix) || g.withheld {
			continue
		}
		if g.unread && !keep {
			g.unread, g.unreadFive = false, false
			if !read[key] && len(g.Windows) == 0 && !g.asked {
				delete(e.groups, key)
				continue
			}
		}
		_, hadFive := g.fiveHour()
		windows := make([]WindowView, 0, len(g.Windows))
		for _, w := range g.Windows {
			if have[key+"|"+w.ID] {
				windows = append(windows, w)
			} else {
				removed = append(removed, [2]string{key, w.ID})
			}
		}
		if len(windows) == len(g.Windows) {
			if keep && len(windows) == 0 {
				g.unread = true
			}
			continue
		}
		g.Windows = windows
		if _, hasFive := g.fiveHour(); hadFive && !hasFive {
			lostFive = append(lostFive, key)
			g.rolling, g.startKnown = false, false
		}
		if len(windows) == 0 {
			switch {
			case keep:
				g.unread = true
				g.unreadFive = g.unreadFive || hadFive
			case !g.asked:
				delete(e.groups, key)
			}
		}
	}
	e.mu.Unlock()
	if len(removed) == 0 || e.state == nil {
		return
	}
	for _, r := range removed {
		if stored := e.state.Groups[r[0]]; stored != nil {
			if ws := stored.Windows[r[1]]; ws != nil {
				ws.Rebase = true
			}
		}
	}
	for _, key := range lostFive {
		if target := e.state.Scheduler[key]; target != nil {
			target.ResetObservation, target.RollingReset = nil, false
		}
	}
	e.dirty = true
}

// monitored reports whether the config the engine has monitors the
// provider of cred. The config counts as soon as the engine has it
// (Configure): the accounts loaded keep an account whose monitoring was
// switched off until the next round loads them (loadCreds).
func (e *Engine) monitored(cred *Cred) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.Provider(cred.Provider).Monitor
}

// keptAlerts runs the alerts on the windows of cred, an account whose quota
// comes only from Magpie, as they stand, at every reading of Magpie's kept
// quotas (pollKept): Magpie's reading of an idle account does not change
// for hours, so a reset reminder that comes due meanwhile, or a
// notification that failed and is to be sent again, would otherwise wait
// for the next new reading. A group the alerts processed within half a
// keptInterval is left alone, and nothing runs while the account has a
// keptTrouble: its windows are then an earlier reading that may be out of
// date. Nothing runs either while cfg does not monitor the account's
// provider.
func (e *Engine) keptAlerts(ctx context.Context, cfg config.Config, cred *Cred) {
	if e.alerts == nil || e.state == nil || !cfg.Provider(cred.Provider).Monitor || e.keptTroubleOf(cred.AuthIndex) != "" {
		return
	}
	now := e.now()
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	var groups []GroupView
	e.mu.Lock()
	for key, g := range e.groups {
		if g.AuthIndex != cred.AuthIndex || !strings.HasPrefix(key, prefix) || g.withheld || len(g.Windows) == 0 {
			continue
		}
		snapshot := *g
		snapshot.Windows = append([]WindowView(nil), g.Windows...)
		groups = append(groups, snapshot)
	}
	e.mu.Unlock()
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	for i := range groups {
		if last, ok := e.alertedAt[groups[i].Key]; ok && now.Sub(last) < keptInterval/2 && !now.Before(last) {
			continue
		}
		key := groups[i].Key
		var before *store.GroupState
		if !e.dirty {
			before = alertBaseline(e.state.Groups[key])
		}
		e.processAlerts(ctx, cfg, &groups[i], now)
		if !e.dirty && !reflect.DeepEqual(before, e.state.Groups[key]) {
			e.dirty = true
		}
	}
}

// 每分钟复查同一份读数也可能触发提醒。复制 ProcessGroup 会原地更新的字段，
// 使未变化的读数不用重写 state.json。最低值和待发恢复记录只会整体替换。
func alertBaseline(g *store.GroupState) *store.GroupState {
	if g == nil {
		return nil
	}
	before := *g
	before.Windows = maps.Clone(g.Windows)
	for id, w := range g.Windows {
		if w != nil {
			copy := *w
			copy.ResetNotices = maps.Clone(w.ResetNotices)
			copy.Undelivered = maps.Clone(w.Undelivered)
			copy.UndeliveredReminders = maps.Clone(w.UndeliveredReminders)
			before.Windows[id] = &copy
		}
	}
	return &before
}

// elapsedWindow is the full window shown after its known reset passes.
func elapsedWindow(w quota.Window) quota.Window {
	w.Remaining, w.Reset, w.Elapsed = 100, time.Time{}, w.Reset
	return w
}

// renewElapsed renews the windows of cred, an account whose quota comes
// only from Magpie, whose reset has passed: each becomes a full window
// (remaining 100) of a cycle that has not started (no reset), as the
// vendor reports such a window, read at its reset or, when its reading
// was taken later, at that reading. Magpie stops reading an idle
// account, whose quota does not change, so its kept reading stays the one
// from before the reset until the account is used or refreshed; Magpie
// shows the window renewed (elapsed in its
// internal/provider/subscription_usage.go) without a new reading time.
// The renewed windows are applied as Magpie's readings, with history,
// alerts and ignition as for any reading.
//
// Only a reading Magpie stands by is renewed: nothing is while the
// account has a keptTrouble, as when Magpie's card says that its last
// attempt to read the account failed. A window without a reset, whose
// reset is not known, is never renewed, nor is the 5-hour window of an
// agy-cli account that is a placeholder (GroupView placeholder), whose
// reset is made up. Nothing is renewed while cfg does not monitor the
// account's provider.
//
// A renewed window keeps the time Magpie read the window it renews
// (WindowView MagpieReadAt), which the status (read_at) and list_quotas
// show for every reading from Magpie, and has the reset that passed in
// quota.Window Elapsed, by which the history times its sample
// (askedSampleTime); ignition does not use it. Both are set as the window
// is applied.
func (e *Engine) renewElapsed(ctx context.Context, cfg config.Config, cred *Cred) {
	if !cfg.Provider(cred.Provider).Monitor || e.keptTroubleOf(cred.AuthIndex) != "" {
		return
	}
	now := e.now()
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	renewed := map[time.Time]map[string]*quota.RawGroup{}
	readBy := map[string]time.Time{}
	e.mu.Lock()
	for key, g := range e.groups {
		if g.AuthIndex != cred.AuthIndex || !strings.HasPrefix(key, prefix) || g.withheld {
			continue
		}
		for _, w := range g.Windows {
			if w.Reset.IsZero() || now.Before(w.Reset) || g.placeholder && quota.IsFiveHour(w.Window) {
				continue
			}
			at := w.Reset
			if w.ReadAt.After(at) {
				at = w.ReadAt
			}
			if renewed[at] == nil {
				renewed[at] = map[string]*quota.RawGroup{}
			}
			rg := renewed[at][key]
			if rg == nil {
				rg = &quota.RawGroup{Key: strings.TrimPrefix(key, prefix), SourceLabel: g.SourceLabel}
				renewed[at][key] = rg
			}
			rg.Windows = append(rg.Windows, elapsedWindow(w.Window))
			magpieRead := w.MagpieReadAt
			if magpieRead.IsZero() {
				magpieRead = w.ReadAt
			}
			readBy[key+"|"+w.ID] = magpieRead
		}
	}
	e.mu.Unlock()
	times := make([]time.Time, 0, len(renewed))
	for at := range renewed {
		times = append(times, at)
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	for _, at := range times {
		keys := make([]string, 0, len(renewed[at]))
		for key := range renewed[at] {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		groups := make([]quota.RawGroup, 0, len(keys))
		for _, key := range keys {
			groups = append(groups, *renewed[at][key])
		}
		e.applyGroupsFrom(ctx, cfg, cred, groups, quota.SourcePassive, fromMagpie, now, at, true, readBy)
	}
}

// refreshKept asks Magpie to read the quota of cred again, for an account
// whose quota comes only from Magpie or whose token has expired, and then
// applies Magpie's new reading. Magpie's
// last reading applies in any case, for display, but the refresh only
// counts when it brought a new one: a failed refresh returns its error,
// and a refresh without a new reading (refresh_stale, or a kept reading no
// newer than the one applied before) a stale refreshFailure, each with the
// outcome of applying the last reading.
//
// A host.KeptRefresher answers the account's card with the refresh, which
// is applied as it is. It answers a card only when the card is newer than
// Magpie's reading from before the refresh, so the refresh counts only
// with a card: one that succeeds without a card is a format error. Without
// a host.KeptRefresher, and after a refresh that failed, the kept quota is
// read again within keptRereadWait, which manualPoll keeps free after
// renew; then the refresh counts when its reading is newer than the one
// applied before.
//
// An account whose quota comes only from Magpie is refreshed at most once
// per keptSendGap (keptSendWait), counted from the last refresh sent;
// within the gap no refresh is asked for, and the refresh fails as
// Magpie's own limit would make it fail (errRefreshLimitedReason) after the
// kept quota is read again. The refresh is recorded as sent, and
// state.json saved, right before the host sends it (host.WithBeforeSend,
// markKeptSent): a refresh that runs Claude Code counts even when
// Lamplighter stops before the answer. When state.json cannot be saved,
// or the refresh has run out of time meanwhile, the host sends nothing. A
// refresh that turns out not to have been sent (host.ErrRefreshUnsent) is
// taken back. A host that does not tell when it sends is recorded after
// the refresh, as sent when it answered.
//
// While a scheduled refresh of the account is in progress, the refresh
// waits for it within renew (awaitKeptJob): a scheduled refresh that is
// sent answers in its place.
func (e *Engine) refreshKept(ctx, renew context.Context, cfg config.Config, cred *Cred) error {
	if !cred.keptOnly() {
		before := e.keptAt[cred.AuthIndex]
		return e.settleRefresh(ctx, cred, before, e.fetchRefresh(ctx, renew, cred.AuthIndex))
	}
	if answered, err := e.awaitKeptJob(ctx, renew, cfg, cred); answered {
		return err
	}
	before := e.keptAt[cred.AuthIndex]
	now := e.now()
	if wait := e.keptSendWait(cred.AuthIndex, now); wait > 0 {
		return e.settleRefresh(ctx, cred, before, e.limitedRefresh(ctx, now, wait))
	}
	record := e.keptRecord(cred.AuthIndex)
	previous, noted := record.Sent, false
	sending := host.WithBeforeSend(renew, func() error {
		if noted {
			return nil
		}
		if err := e.markKeptSent(renew, record, previous, nil); err != nil {
			return err
		}
		noted = true
		return nil
	})
	r := e.fetchRefresh(ctx, sending, cred.AuthIndex)
	e.settleSent(record, r.sent, noted, previous, nil)
	return e.settleRefresh(ctx, cred, before, r)
}

// settleSent settles the time of sending in record, whose time before the
// refresh was previous, once the refresh has returned: noted tells whether
// markKeptSent recorded it as sent. A refresh sent without markKeptSent,
// by a host that does not tell when it sends, is recorded as sent now;
// one recorded but not sent is taken back, and state.json saved. unsent,
// when not nil, takes back what the caller recorded of the refresh
// before it, and runs before that save, so that state.json keeps nothing
// of it.
func (e *Engine) settleSent(record *store.KeptRefreshState, sent, noted bool, previous int64, unsent func()) {
	switch {
	case sent && !noted:
		record.Sent = ceilUnix(e.now())
		e.dirty = true
	case !sent && noted:
		if unsent != nil {
			unsent()
		}
		record.Sent = previous
		e.dirty = true
		e.saveState()
	}
}

// markKeptSent records the refresh about to be sent in record, whose time
// of the last refresh sent was previous, and saves state.json, right
// before the host sends it; an error tells the host not to send it, and
// leaves record as it was.
//
// state.json records the refresh as sent keptSaveLimit after the save
// starts. After the save, the refresh is recorded as sent at that moment,
// rounded up to the second (ceilUnix), which state.json has with its next
// save: so neither is before the moment the host sends the refresh, and
// keptSendGap is never shorter for the time the save took or the rounding.
// The refresh is not sent when state.json could not be saved, as after a
// restart nothing would tell it was; when the save took longer than
// keptSaveLimit; or when renew has ended meanwhile, so that it would not
// be sent. unsent, when not nil, runs before the save that takes the
// refresh back (settleSent).
func (e *Engine) markKeptSent(renew context.Context, record *store.KeptRefreshState, previous int64, unsent func()) error {
	_, at, err := e.prewriteKeptSent(renew, record, previous, unsent)
	if err == nil {
		record.Sent = ceilUnix(at)
		e.dirty = true
	}
	return err
}

// prewriteKeptSent is markKeptSent up to the save: it returns limit, the
// time of sending state.json now has, which record has too, and at, when
// the save ended. The caller records when the refresh was sent.
func (e *Engine) prewriteKeptSent(renew context.Context, record *store.KeptRefreshState, previous int64, unsent func()) (limit int64, at time.Time, err error) {
	limit = ceilUnix(e.now().Add(keptSaveLimit))
	record.Sent = limit
	e.dirty = true
	if err := e.saveStateErr(); err != nil {
		record.Sent = previous
		e.logf("warn", "保存 state.json 失败，没有发出 Magpie 额度刷新：%v", err)
		return 0, time.Time{}, &refreshFailure{reason: errSaveBeforeSendReason, err: err}
	}
	at = e.now()
	switch {
	case renew.Err() != nil:
		err = fmt.Errorf("保存 state.json 后已到期限，没有发出刷新：%w", context.Cause(renew))
	case ceilUnix(at) > limit:
		e.logf("warn", "保存 state.json 用时超过 %s，没有发出 Magpie 额度刷新", keptSaveLimit)
		err = &refreshFailure{reason: "保存 state.json 用时过长，没有发出刷新请求，详见日志", err: errors.New("保存 state.json 用时过长")}
	default:
		return limit, at, nil
	}
	if unsent != nil {
		unsent()
	}
	record.Sent = previous
	e.dirty = true
	e.saveState()
	return 0, time.Time{}, err
}

// errSaveBeforeSendReason is the reason of a refresh not sent because
// state.json could not be saved before it (markKeptSent).
const errSaveBeforeSendReason = "保存 state.json 失败，没有发出刷新请求，详见日志"

// limitedRefresh is the refreshResult of a refresh that is not asked for
// because the account was refreshed within keptSendGap, wait before the
// gap ends at now+wait: it fails with errRefreshLimitedReason, and
// Magpie's kept quota is read again for display within keptRereadWait.
func (e *Engine) limitedRefresh(ctx context.Context, now time.Time, wait time.Duration) refreshResult {
	return e.unaskedRefresh(ctx, &refreshFailure{
		reason:  errRefreshLimitedReason,
		err:     fmt.Errorf("%w：%s 后才能再次刷新", host.ErrRefreshLimited, wait.Round(time.Second)),
		limited: true,
		retryAt: now.Add(wait),
		gap:     keptSendGap,
	})
}

// unaskedRefresh is the refreshResult of a refresh that is not asked for
// and fails with err: Magpie's kept quota is read again for display within
// keptRereadWait.
func (e *Engine) unaskedRefresh(ctx context.Context, err error) refreshResult {
	var r refreshResult
	_, r.cards = e.host.(host.KeptRefresher)
	r.err = err
	reread, cancel := context.WithTimeout(ctx, keptRereadWait)
	r.kept, r.keptErr = e.host.KeptQuotas(reread)
	cancel()
	return r
}

// refreshResult is what a refresh of Magpie brought, before it is
// applied (settleRefresh).
type refreshResult struct {
	// cards tells whether the host is a host.KeptRefresher, and card is
	// the account's card it answered when answered is set.
	cards    bool
	card     host.KeptQuota
	answered bool
	// err is the refresh's error, as refreshKept gives it.
	err error
	// sent is false when the refresh failed before it was sent
	// (host.ErrRefreshUnsent), as when the host refused it: the account
	// was refreshed too recently, is switched off or not found, or Magpie
	// reads no usage of it.
	sent bool
	// kept and keptErr are Magpie's kept quotas, read again when the
	// refresh answered no card (fetchRefresh, finishKeptJob).
	kept    []host.KeptQuota
	keptErr error
}

// fetchRefresh has Magpie refresh the quota of the account pin within
// renew (requestRefresh), and reads the kept quota again within
// keptRereadWait of ctx when the refresh answered no card.
func (e *Engine) fetchRefresh(ctx, renew context.Context, pin string) refreshResult {
	r := e.requestRefresh(renew, pin)
	if !r.answered {
		reread, cancel := context.WithTimeout(ctx, keptRereadWait)
		r.kept, r.keptErr = e.host.KeptQuotas(reread)
		cancel()
	}
	return r
}

// requestRefresh has Magpie refresh the quota of the account pin within
// renew, and reads nothing more. It touches no state of the engine, so
// that the goroutine of a scheduled refresh can run it (sendKeptRefresh).
func (e *Engine) requestRefresh(renew context.Context, pin string) refreshResult {
	var r refreshResult
	var refresher host.KeptRefresher
	refresher, r.cards = e.host.(host.KeptRefresher)
	if r.cards {
		r.card, r.answered, r.err = refresher.RefreshKept(renew, pin)
		r.answered = r.answered && r.card.Pin == pin
		if r.err == nil && !r.answered {
			r.err = fmt.Errorf("%w: 刷新没有返回这个账号可用的额度卡", host.ErrFormat)
		}
	} else {
		r.err = e.host.RefreshQuota(renew, pin)
	}
	var hostErr *host.Error
	r.sent = !errors.Is(r.err, host.ErrRefreshUnsent) && !errors.Is(r.err, host.ErrRefreshLimited) &&
		!(errors.As(r.err, &hostErr) && unsentCodes[hostErr.Code])
	switch {
	case errors.As(r.err, &hostErr) && hostErr.Code == refreshStaleCode:
		r.err = staleRefresh(hostErr.Message, r.err)
	case errors.As(r.err, &hostErr) && refreshReasons[hostErr.Code] != "":
		r.err = &refreshFailure{reason: refreshReasons[hostErr.Code], err: r.err}
	case errors.Is(r.err, host.ErrRefreshLimited):
		r.err = &refreshFailure{reason: errRefreshLimitedReason, err: r.err, limited: true}
	case r.err != nil && timeUp(renew):
		r.err = fmt.Errorf("超过手动刷新的时限，未完成：%w", r.err)
	}
	return r
}

// keptRefreshMark is the account whose refresh settleRefresh is applying
// (Engine keptRefreshing): pin is its auth index, before the time of its
// reading applied before the refresh.
type keptRefreshMark struct {
	pin    string
	before time.Time
}

// settleRefresh applies r, a refresh of cred, and returns the refresh's
// error as refreshKept gives it; before is the time of the account's
// reading applied before the refresh.
//
// A refresh Magpie answered without an error of an account Magpie reads
// on its own (Claude) marks the account (keptRefreshing) while its card is
// applied: the card's reading, when newer than the one applied before
// (before), is the one the refresh brought (applyKeptQuota, shownSource).
// A refresh that brought no new reading records none.
//
// A card answered that removes the windows of the account (keptDrops)
// leaves no reading to show: the refresh then returns the card's failure
// (keptUnreadable), as when the card is read again after the refresh.
func (e *Engine) settleRefresh(ctx context.Context, cred *Cred, before time.Time, r refreshResult) error {
	refreshErr := r.err
	if r.err == nil && cred.keptOnly() && !cred.askedOnly() {
		e.keptRefreshing = keptRefreshMark{pin: cred.AuthIndex, before: before}
		defer func() { e.keptRefreshing = keptRefreshMark{} }()
	}
	var readAt time.Time
	var err error
	if r.answered {
		if _, stale := e.takeKept(ctx, r.card, true); stale != nil {
			// A card older than the latest good one is no new reading:
			// the refresh is stale, with the account's trouble, if any.
			if refreshErr == nil {
				refreshErr = staleRefresh("", nil)
			}
			if trouble := e.keptTroubleOf(cred.AuthIndex); trouble != "" {
				err = errors.New(trouble)
			}
		} else {
			readAt = r.card.ReadAt
			if cred.keptOnly() && keptDrops(cred, r.card) {
				err = keptUnreadable(r.card)
			} else if cred.askedOnly() && r.card.Unreadable {
				err = keptUnreadable(r.card)
			}
			if cred.askedOnly() && refreshErr == nil && err == nil && (r.card.NotRead || !readAt.After(before)) {
				refreshErr = staleRefresh("", nil)
			}
		}
	} else {
		readAt, err = e.applyKeptFrom(ctx, cred, r.kept, r.keptErr, true)
		if err == errRepeatedClaudeCard {
			err = nil
			if refreshErr == nil {
				refreshErr = staleRefresh("", nil)
			}
		}
	}
	if !r.cards && refreshErr == nil && err == nil && !readAt.After(before) {
		// Magpie reported the refresh as done, but its reading is the one
		// applied before.
		refreshErr = staleRefresh("", nil)
	}
	var failure *refreshFailure
	stale := errors.As(refreshErr, &failure) && failure.stale
	e.mu.Lock()
	notRead := e.keptNotRead[cred.AuthIndex]
	e.mu.Unlock()
	switch {
	case refreshErr == nil:
		return err
	case stale && err != nil:
		return fmt.Errorf("%w；%w", refreshErr, err)
	case stale && notRead:
		return fmt.Errorf("%w；Magpie 还没有这个账号的读数", refreshErr)
	case stale:
		return fmt.Errorf("%w；已显示 Magpie 记下的读数", refreshErr)
	case err != nil:
		return fmt.Errorf("Magpie 刷新额度失败：%w；%w", refreshErr, err)
	case notRead:
		return fmt.Errorf("Magpie 刷新额度失败，Magpie 还没有这个账号的读数：%w", refreshErr)
	default:
		return fmt.Errorf("Magpie 刷新额度失败，已显示 Magpie 记下的读数：%w", refreshErr)
	}
}

// refreshCred runs the active query of one credential.
func (e *Engine) refreshCred(ctx context.Context, cfg config.Config, cred *Cred) error {
	return e.queryCredWith(ctx, cfg, cred, true, nil, queryOther)
}

// queryCred runs the active query of one credential. Without track, the
// result does not change the credential state: no new or ended credential
// problem, event or notification.
func (e *Engine) queryCred(ctx context.Context, cfg config.Config, cred *Cred, track bool) error {
	return e.queryCredWith(ctx, cfg, cred, track, nil, queryOther)
}

// queryCredWith is queryCred for a query of kind; with renew set (a manual
// refresh), an expired credential has Magpie refresh its quota first
// (refreshKept). A scheduled round and a probe do the same at most once per
// scheduledRenewGap for each account (renewDue). An account whose quota
// comes only from Magpie reads no credential (queryKept). An account whose
// usage Magpie withholds has no quota to query: a tracked query only reads
// its sign-in (noteSignIn).
func (e *Engine) queryCredWith(ctx context.Context, cfg config.Config, cred *Cred, track bool, renew context.Context, kind queryKind) error {
	p := providers.Lookup(cred.Provider)
	if p == nil {
		return fmt.Errorf("不支持的额度 provider: %s", cred.Provider)
	}
	if cred.usageWithheld() {
		if track {
			e.noteSignIn(ctx, cred)
		}
		return nil
	}
	if cred.keptOnly() {
		return e.queryKept(ctx, cfg, cred, track, renew, kind)
	}
	credential, err := e.host.Credential(ctx, hostAccount(cred))
	if err != nil {
		return fmt.Errorf("读取凭证失败：%w", err)
	}
	credential.Provider, credential.ID, credential.Name = cred.HostProvider, cred.ID, cred.Name
	fingerprint := credential.Fingerprint
	if track {
		e.noteFingerprint(cred, fingerprint)
	}
	if credential.Expired {
		// The token can only be renewed by Magpie or the agent CLI that
		// owns it; Magpie's own last reading stands in.
		if renew != nil {
			return e.refreshKept(ctx, renew, cfg, cred)
		}
		if (kind == queryScheduled || kind == queryProbe) && credential.RenewedByRefresh && e.renewDue(cred) {
			scheduledRenew, cancel := context.WithTimeout(ctx, scheduledRenewTimeout)
			defer cancel()
			return e.refreshKept(ctx, scheduledRenew, cfg, cred)
		}
		return e.keptFallback(ctx, cfg, cred, track)
	}
	readAt := e.now()
	groups, err := providers.Fetch(ctx, p, e.doer, credential, readAt)
	if err != nil {
		if track {
			e.noteQueryFailure(ctx, cred, fingerprint, err)
		}
		return err
	}
	now := e.now()
	e.activeAt[cred.AuthIndex] = now
	if track {
		e.noteCredentialOK(ctx, cred, sourceQuery)
	}
	// The plan comes first, so that a changed plan resets the notification
	// baselines before the new windows are compared with them.
	e.notePlan(ctx, p, cred, groups, now)
	e.applyGroups(ctx, cfg, cred, groups, quota.SourceActive, now, readAt, true)
	return nil
}

// queryKept is the query of cred, an account whose quota comes only from
// Magpie (Cred.keptOnly): it reads no credential and asks the vendor
// nothing. A manual refresh (renew set) has Magpie refresh the account's
// quota (refreshKept), which for Claude can run Claude Code's /usage.
// Otherwise Magpie's kept reading of the account is applied, as for the
// confirmation of an ignition and a refresh only to update the page
// (queryView), which therefore never have Magpie refresh; after a
// scheduled round or a probe, the loop has Magpie refresh one such account
// whose reading has grown old at the end of its pass (startKeptRefresh). The
// windows whose reset has passed since the reading are renewed
// (renewElapsed), except for the confirmation of a manual ignition (track
// false) that read no reading.
//
// A good card no older than the latest good one counts as a working
// query (noteCredentialOK). A repeat with an earlier timestamp is silent
// but does not end a credential problem. A refresh counts only when it
// brought a new reading.
// A tracked query also reads the sign-in of an agy-cli account
// (noteSignIn).
func (e *Engine) queryKept(ctx context.Context, cfg config.Config, cred *Cred, track bool, renew context.Context, kind queryKind) error {
	var err error
	before := e.keptAt[cred.AuthIndex]
	if renew != nil {
		err = e.refreshKept(ctx, renew, cfg, cred)
	} else {
		kept, keptErr := e.host.KeptQuotas(ctx)
		_, err = e.applyKeptCard(ctx, cred, kept, keptErr, track)
		if keptErr == nil && (kind == queryScheduled || kind == queryProbe) {
			e.keptRefreshWanted = true
		}
	}
	// The confirmation of a manual ignition (track false) handles the
	// windows only with a good new reading, which applyKeptQuota marks
	// with a later keptAt. Anything else changes nothing (takeKept): a
	// card that says Magpie cannot read the account or asks to sign in
	// again, one that says Magpie has not read it, no card, an old one,
	// or a scheduled refresh of the account in progress (keptLocked),
	// whose cards are not even looked at. It renews no window either,
	// which would count a window as full that Magpie may no longer read,
	// with history and alerts.
	if fresh := err == nil && e.keptAt[cred.AuthIndex].After(before); track || fresh {
		e.renewElapsed(ctx, cfg, cred)
	}
	if track {
		e.noteSignIn(ctx, cred)
	}
	if err == errRepeatedClaudeCard {
		return nil
	}
	if err == nil && track {
		e.noteCredentialOK(ctx, cred, sourceQuery)
	}
	return err
}

// planNoticeAge is how long an undelivered plan change notification is
// retried.
const planNoticeAge = time.Hour

// windowSet lists the quota groups and windows of an active result, sorted,
// to tell when an account starts or stops reporting a window.
func windowSet(groups []quota.RawGroup) string {
	var ids []string
	for _, g := range groups {
		for _, w := range g.Windows {
			ids = append(ids, g.Key+"|"+w.ID)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, "\n")
}

// notePlan records the plan of cred after a successful quota query, from
// the usage response, and the windows it reported (store.PlanState
// Windows).
func (e *Engine) notePlan(ctx context.Context, p *providers.Provider, cred *Cred, groups []quota.RawGroup, now time.Time) {
	if p.Plan == nil {
		return
	}
	state := e.state.PlanFor(cred.AuthIndex)
	if windows := windowSet(groups); windows != state.Windows {
		state.Windows = windows
		e.dirty = true
	}
	raw := ""
	for _, g := range groups {
		if g.Plan != "" {
			raw = g.Plan
		}
	}
	e.recordPlan(ctx, cred, state, raw, now)
}

// recordPlan records raw, the raw plan of cred just read ("" for none),
// with its change (planChanged), and sends the pending plan notification.
// A new raw value that names the same plan (providers.SamePlan), such as
// Magpie's "max" after the "Max" an older version stored, is no change.
func (e *Engine) recordPlan(ctx context.Context, cred *Cred, state *store.PlanState, raw string, now time.Time) {
	if raw != "" && raw != state.Plan {
		old := state.Plan
		state.Plan = raw
		e.dirty = true
		e.mu.Lock()
		e.plans[cred.AuthIndex] = raw
		e.mu.Unlock()
		from, to := providers.PlanOf(cred.Provider, old).Name, providers.PlanOf(cred.Provider, raw).Name
		if old != "" && !providers.SamePlan(cred.Provider, from, to) {
			e.planChanged(cred, state, from, to, now)
		}
	}
	e.sendPlanNotice(ctx, cred, state, now)
}

// noteMagpiePlans records the plans Magpie's account list gives the
// accounts whose usage Magpie withholds or that Magpie reads only when
// asked (Cred.MagpiePlan), with every loading of the list: the agy-cli
// plugin states the plan of each account, also of one Magpie has not
// read.
func (e *Engine) noteMagpiePlans(ctx context.Context, creds []*Cred) {
	if e.state == nil {
		return
	}
	now := e.now()
	for _, cred := range creds {
		if (cred.usageWithheld() || cred.askedOnly()) && cred.MagpiePlan != "" {
			e.recordPlan(ctx, cred, e.state.PlanFor(cred.AuthIndex), cred.MagpiePlan, now)
		}
	}
}

// planChanged records a changed plan for its notification and marks the
// notification baselines of the account for a new start. The quota of the
// new plan is unrelated to the old one: a fresh 7-day quota on an expired
// plan is no recovery, and the quota that returns with a renewal is no drop.
// Like a window seen for the first time, each window then only records its
// baseline.
func (e *Engine) planChanged(cred *Cred, state *store.PlanState, from, to string, now time.Time) {
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	for key, group := range e.state.Groups {
		if !strings.HasPrefix(key, prefix) || group == nil {
			continue
		}
		for _, ws := range group.Windows {
			if ws != nil {
				ws.Rebase = true
			}
		}
	}
	label := labelFor(providers.Title(cred.Provider), cred)
	e.addEventDetail("info", "plan_change", "", label, from+" → "+to, fmt.Sprintf("%s 套餐变化：%s → %s", label, from, to),
		map[string]string{"from": from, "to": to})
	// A change back before the first one was delivered cancels both.
	if n := state.Notice; n != nil {
		from = n.From
	}
	state.Notice = &store.PlanNotice{From: from, To: to, At: now.Unix()}
	if from == to {
		state.Notice = nil
	}
}

// sendPlanNotice sends the pending plan change notification of cred, and
// retries it with every active query for planNoticeAge after a failure.
func (e *Engine) sendPlanNotice(ctx context.Context, cred *Cred, state *store.PlanState, now time.Time) {
	n := state.Notice
	if n == nil || e.alerts == nil || e.alerts.Sender == nil {
		return
	}
	if now.Sub(time.Unix(n.At, 0)) > planNoticeAge {
		state.Notice = nil
		e.dirty = true
		return
	}
	msg := notify.PlanMessage(e.language(), labelFor(providers.Title(cred.Provider), cred), n.From, n.To)
	switch err := e.alerts.Sender.Send(ctx, msg); {
	case errors.Is(err, notify.ErrNotConfigured):
		// Notifications are off.
	case err != nil:
		e.notifyFailed("", msg, err)
		return
	default:
		e.notified("", msg)
	}
	state.Notice = nil
	e.dirty = true
}

// applyGroups merges new windows into the current view, records history,
// updates the reset observation of ignition targets and, when alerts is
// set, runs the alerts. An active result replaces the group; a passive result only updates the
// windows it contains. Once an active query has described the group, a
// passive result does not add windows: response headers can carry a window
// the usage API does not report, such as a 5-hour window on a ChatGPT Pro
// account whose usage API reports only the weekly one. A new window then
// appears with the next active query.
//
// readAt is when the provider produced the readings: the start of the
// active query, or the start of the request whose response headers carry
// them. A usage record arrives when its request completes, so with parallel
// requests an older reading can arrive after a newer one. A passive window
// read before the current one is dropped; its higher quota would otherwise
// count as a recovery and repeat the threshold alert just sent. A passive
// group whose windows are all dropped is not processed further.
func (e *Engine) applyGroups(ctx context.Context, cfg config.Config, cred *Cred, raw []quota.RawGroup, source quota.Source, now, readAt time.Time, alerts bool) {
	origin := fromQuery
	if source == quota.SourcePassive {
		origin = fromHeaders
	}
	e.applyGroupsFrom(ctx, cfg, cred, raw, source, origin, now, readAt, alerts, nil)
}

// readingOrigin is where the readings that applyGroupsFrom applies come
// from.
type readingOrigin int

const (
	// fromQuery is an active query of the vendor, observed when applied.
	fromQuery readingOrigin = iota
	// fromHeaders is the response of a request, which starts the 5-hour
	// window: such a reading is never taken for a rolling placeholder
	// (ignite.Observe).
	fromHeaders
	// fromMagpie is a reading of Magpie's kept quota. It is not
	// requested, and is observed at readAt, when Magpie made it.
	fromMagpie
)

// applyGroupsFrom is applyGroups, with origin telling where the readings
// come from. readBy gives, by "<group key>|<window ID>", the time Magpie
// read a window renewElapsed renews (WindowView MagpieReadAt); nil for
// readings.
func (e *Engine) applyGroupsFrom(ctx context.Context, cfg config.Config, cred *Cred, raw []quota.RawGroup, source quota.Source, origin readingOrigin, now, readAt time.Time, alerts bool, readBy map[string]time.Time) {
	requested := origin == fromHeaders
	keptOnly := cred.keptOnly()
	var changed []*GroupView
	previous := map[string][]WindowView{}
	// freshFive holds the groups whose 5-hour window this reading gives.
	freshFive := map[string]bool{}
	e.mu.Lock()
	if source == quota.SourceActive {
		// A successful active response describes the whole credential. Keep empty
		// groups as tombstones so passive headers cannot resurrect retired pools.
		prefix := cred.Provider + ":" + cred.AuthIndex + ":"
		seen := map[string]bool{}
		for _, rg := range raw {
			seen[prefix+rg.Key] = true
		}
		addMissing := func(key, label string) {
			if strings.HasPrefix(key, prefix) && !seen[key] {
				raw = append(raw, quota.RawGroup{Key: strings.TrimPrefix(key, prefix), SourceLabel: label})
				seen[key] = true
			}
		}
		for key, g := range e.groups {
			addMissing(key, g.SourceLabel)
		}
		if e.state != nil {
			for key := range e.state.Groups {
				addMissing(key, "")
			}
		}
	}
	for _, rg := range raw {
		key := cred.Provider + ":" + cred.AuthIndex + ":" + rg.Key
		group, ok := e.groups[key]
		if !ok {
			group = &GroupView{Key: key, Provider: cred.Provider, AuthIndex: cred.AuthIndex}
			e.groups[key] = group
		}
		previous[key] = append([]WindowView(nil), group.Windows...)
		group.SourceLabel = rg.SourceLabel
		group.Label = labelFor(group.SourceLabel, cred)
		var activeWindows []string
		legacyUnconfirmed := false
		if e.state != nil {
			stored := e.state.Group(key)
			activeWindows = stored.ActiveWindows
			legacyUnconfirmed = stored.LegacyUnconfirmed
		}
		if source == quota.SourceActive {
			group.Windows = group.Windows[:0]
			activeWindows = make([]string, 0, len(rg.Windows))
			for _, w := range rg.Windows {
				activeWindows = append(activeWindows, w.ID)
			}
			if e.state != nil {
				stored := e.state.Group(key)
				if stored.LegacyUnconfirmed {
					// 无可靠存在信息的旧组，以首次主动结果重新建立通知基线。
					for _, ws := range stored.Windows {
						if ws != nil {
							ws.Rebase = true
						}
					}
				}
				stored.ActiveWindows = activeWindows
				stored.LegacyUnconfirmed = false
			}
		}
		stale := 0
		// An account whose quota comes only from Magpie has no active
		// query to tell its windows: Magpie's readings and the response
		// headers add any window.
		limited := source == quota.SourcePassive && !keptOnly
		for _, w := range rg.Windows {
			if limited && legacyUnconfirmed && activeWindows == nil && !slices.ContainsFunc(group.Windows, func(existing WindowView) bool { return existing.ID == w.ID }) {
				stale++
				continue
			}
			if limited && activeWindows != nil && !slices.Contains(activeWindows, w.ID) {
				stale++
				continue
			}
			view := WindowView{Window: w, Source: source, ObservedAt: now, ReadAt: readAt}
			if origin == fromMagpie {
				view.MagpieReadAt = readAt
				if at, ok := readBy[key+"|"+w.ID]; ok {
					view.MagpieReadAt = at
				}
			}
			view.Shown = e.shownSource(cred, source, origin, view.MagpieReadAt)
			replaced := false
			for i := range group.Windows {
				if group.Windows[i].ID == w.ID {
					if source == quota.SourcePassive && readAt.Before(group.Windows[i].ReadAt) {
						stale++
					} else {
						group.Windows[i] = view
						freshFive[key] = freshFive[key] || quota.IsFiveHour(w)
					}
					replaced = true
					break
				}
			}
			if !replaced {
				group.Windows = append(group.Windows, view)
				freshFive[key] = freshFive[key] || quota.IsFiveHour(w)
			}
		}
		if stale > 0 && stale == len(rg.Windows) {
			continue
		}
		sort.SliceStable(group.Windows, func(i, j int) bool {
			return windowOrder(group.Windows[i].Window) < windowOrder(group.Windows[j].Window)
		})
		e.noteStartLocked(group, requested, keptOnly, freshFive[key], source, origin, now, readAt)
		snapshot := *group
		snapshot.Windows = append([]WindowView(nil), group.Windows...)
		changed = append(changed, &snapshot)
	}
	e.mu.Unlock()
	if groupsAppliedHook != nil {
		groupsAppliedHook()
	}

	for _, group := range changed {
		if source == quota.SourceActive {
			// Missing windows keep their baseline across restarts, but their
			// first reading after a return must not compare unrelated cycles.
			if stored := e.state.Groups[group.Key]; stored != nil {
				present := make(map[string]bool, len(group.Windows))
				for _, w := range group.Windows {
					present[w.ID] = true
				}
				for id, ws := range stored.Windows {
					if ws != nil && !present[id] {
						ws.Rebase = true
					}
				}
			}
		}
		e.recordQuotaTransitions(group, previous[group.Key], now)
		e.recordSamples(group, source, now, cred.askedOnly())
		if e.alerts != nil && alerts {
			e.processAlerts(ctx, cfg, group, now)
		}
	}
	e.dirty = true
}

// shownSource is the source the status, the history and the MCP tools
// give for a reading of cred that applyGroupsFrom applies with source
// from origin; magpieRead is when Magpie read it (WindowView
// MagpieReadAt). It differs from source only for a reading of Magpie's
// kept quota of an account whose quota comes only from Magpie, which
// applyGroupsFrom processes as passive data:
//
//   - Magpie reads an account it reads only when asked (agy-cli) only to
//     read it, never from the requests it serves: its readings are active.
//   - A Claude reading is active when Magpie read it for the last refresh
//     Lamplighter asked for (store.KeptRefreshState Refreshed): the
//     scheduled refresh, a refresh on the page and refresh_quotas. Magpie
//     takes its other readings from Claude Code's replies, or runs
//     /usage on its own, which Lamplighter cannot tell apart: they are
//     passive.
//
// The caller holds mu.
func (e *Engine) shownSource(cred *Cred, source quota.Source, origin readingOrigin, magpieRead time.Time) quota.Source {
	if origin != fromMagpie || !cred.keptOnly() {
		return source
	}
	if cred.askedOnly() {
		return quota.SourceActive
	}
	if e.state != nil {
		if r := e.state.KeptRefresh[cred.AuthIndex]; r != nil && !r.Refreshed.IsZero() && r.Refreshed.Equal(magpieRead) {
			return quota.SourceActive
		}
	}
	return source
}

// groupsAppliedHook, when set by a test, runs in applyGroupsFrom right
// after the new windows are published, between the locks.
var groupsAppliedHook func()

// noteStartLocked notes, with engine.mu held, whether the 5-hour window of
// group, whose windows a reading has just replaced, has started: the
// placeholder, unstarted, rolling and startKnown marks the status and MCP
// read. They are published in the same lock as the windows, so that a
// Status in between never pairs a new window with the marks of the old
// one, such as a real 40% window with a hidden reset and started:false.
//
// A reading of an account whose quota comes only from Magpie without the
// 5-hour window, as when withoutUnknownResets left it out, leaves the
// window shown as it was, and its marks with it.
func (e *Engine) noteStartLocked(group *GroupView, requested, keptOnly, freshFive bool, source quota.Source, origin readingOrigin, now, readAt time.Time) {
	seen := now
	if origin == fromMagpie {
		seen = readAt
	}
	w, hasFive := group.fiveHour()
	switch {
	case hasFive && group.asked && freshFive:
		// agy's placeholder of a window that has not started is no rolling
		// placeholder (ignite.Observe): its reset stays 5 hours after the
		// reading, which Magpie takes only when asked. agy shows a window
		// that has not started as a full one that resets 5 hours after the
		// reading; askedRolling tells it.
		group.rolling = false
		group.startKnown = requested || w.Reset.Sub(seen) < quota.FiveHours-placeholderSlack
		e.notePlaceholderLocked(group)
	case hasFive && !group.asked && (!keptOnly || freshFive):
		if e.state == nil {
			return
		}
		target := e.state.Target(group.Key)
		// ignite.Observe tells a rolling placeholder only from an earlier
		// observation with a reset; after one without, a reset 5 hours
		// away may be either.
		prev := target.ResetObservation
		group.startKnown = requested || prev != nil && prev.ResetEpoch != nil || w.Reset.Sub(seen) < quota.FiveHours-2*time.Minute
		ignite.Observe(target, w.Reset, seen, requested)
		group.rolling = target.RollingReset
	case !hasFive && source == quota.SourceActive:
		if e.state != nil {
			if target := e.state.Scheduler[group.Key]; target != nil {
				target.ResetObservation = nil
				target.RollingReset = false
			}
		}
		group.startKnown = false
		group.rolling = false
	}
}

// processAlerts runs the alerts on the windows of group at now, and records
// when it did for keptAlerts. The windows of an account whose quota comes
// only from Magpie count as seen when Magpie read them (WindowView ReadAt,
// notify.Group ReadAt): the same kept reading is processed again with
// every reading of Magpie's kept quotas, and may be hours old.
//
// The 5-hour window of an agy-cli account goes without its reset when it
// is a placeholder (askedVirtual), whose reset is 5 hours after Magpie's
// reading and no reset: no alert before it, also once a success makes
// the reading older than the window that runs. Only a reset that is the
// window's own counts for an agy-cli account.
func (e *Engine) processAlerts(ctx context.Context, cfg config.Config, group *GroupView, now time.Time) {
	g := notify.Group{Key: group.Key, Label: group.Label, Windows: group.windows(), Hidden: cfg.GroupHidden(group.Provider, group.SourceLabel),
		Provider: group.Provider, SourceLabel: group.SourceLabel, Single: map[string]bool{}}
	for _, w := range group.Windows {
		g.Single[w.ID] = e.singleQuotaWindow(group.Key, w.ID)
	}
	if group.asked && e.state != nil {
		ts := e.state.Scheduler[group.Key]
		if ts == nil {
			ts = &store.TargetState{}
		}
		if askedVirtual(*group, ts) {
			for i := range g.Windows {
				if quota.IsFiveHour(g.Windows[i]) {
					g.Windows[i].Reset = time.Time{}
				}
			}
		}
	}
	e.mu.Lock()
	cred := e.creds[group.AuthIndex]
	accounts := e.accountsLocked(cfg)
	if cred != nil && e.state != nil {
		g.Limits = map[string][]notify.Limit{}
		for _, w := range group.Windows {
			if w.Remaining <= notify.ExhaustedRemaining {
				g.Limits[w.ID] = e.limitsLocked(cfg, cred, group, w.ID, now)
			}
		}
	}
	e.mu.Unlock()
	if i := slices.IndexFunc(accounts, func(a AccountStatus) bool { return a.AuthIndex == group.AuthIndex }); i >= 0 {
		g.Account = accountLabels(accounts)[i]
	}
	if cred != nil && cred.keptOnly() {
		g.ReadAt = make(map[string]time.Time, len(group.Windows))
		for _, w := range group.Windows {
			g.ReadAt[w.ID] = w.ReadAt
		}
	}
	if since, shown, ok := e.hiddenStretch(group.Provider, group.SourceLabel, group.Key, now); ok {
		g.HiddenSince, g.Shown = since, shown
	}
	e.alerts.ProcessGroup(ctx, e.state, g, now)
	e.alertedAt[group.Key] = now
}

func windowOrder(w quota.Window) int {
	switch {
	case quota.IsFiveHour(w):
		return 0
	case w.ID == quota.WindowSevenDay:
		return 1
	case quota.IsSevenDay(w):
		return 2
	}
	return 3
}

// recordSamples writes history samples of the windows of group that a
// reading with source has just updated, each with the source shown for it
// (WindowView Shown). Active samples are always written. Passive samples
// are written when the value changes, at most once per minute per window;
// a newer value inside that minute waits in pendingSamp. A sample counts
// as written (lastSample) only once the history has it: one whose write
// fails waits in pendingSamp, and flushSamples writes it again. The
// samples of a group of an account Magpie reads only when asked (asked)
// are written by recordAskedSamples instead.
func (e *Engine) recordSamples(group *GroupView, source quota.Source, now time.Time, asked bool) {
	if asked {
		e.recordAskedSamples(group, source, now)
		return
	}
	var records []store.Record
	for _, w := range group.Windows {
		if w.Source != source || !w.ObservedAt.Equal(now) {
			continue
		}
		key := group.Key + "|" + w.ID
		shown := w.shown()
		record := store.Record{
			Kind:      "s",
			Time:      now.Unix(),
			Group:     group.Key,
			Window:    w.ID,
			Remaining: w.Remaining,
			Source:    string(shown),
		}
		if !w.Reset.IsZero() {
			record.Reset = w.Reset.Unix()
		}
		last, seen := e.lastSample[key]
		if shown == quota.SourcePassive && seen {
			unchanged := last.remaining == record.Remaining && absInt64(last.reset-record.Reset) <= 10
			if unchanged {
				delete(e.pendingSamp, key)
				continue
			}
			if now.Sub(last.at) < time.Minute {
				e.pendingSamp[key] = record
				continue
			}
		}
		delete(e.pendingSamp, key)
		records = append(records, record)
	}
	e.writeSamples(records, now)
}

// writeSamples writes records, passive and active samples timed by their
// reading, to the history at now. Once written, each counts as the last sample of its window
// (lastSample); when the write fails, each waits in pendingSamp, unless a
// newer sample of its window waits there already, and flushSamples writes
// it again.
func (e *Engine) writeSamples(records []store.Record, now time.Time) {
	if len(records) == 0 {
		return
	}
	if e.history == nil {
		// No history yet, as before openStores: nothing to write to.
	} else if err := e.history.Append(records...); err != nil {
		e.logf("warn", "写入历史记录失败，稍后重试：%v", err)
		for _, record := range records {
			key := record.Group + "|" + record.Window
			if _, newer := e.pendingSamp[key]; !newer {
				e.pendingSamp[key] = record
			}
		}
		return
	}
	for _, record := range records {
		e.lastSample[record.Group+"|"+record.Window] = sampleMark{at: now, remaining: record.Remaining, reset: record.Reset}
	}
}

// askedSampleTime is the time of the history sample of w, a window of an
// account Magpie reads only when asked: the reset that passed for a
// window renewed after it (quota.Window Elapsed), else the time Magpie
// read it.
func askedSampleTime(w WindowView) time.Time {
	if !w.Elapsed.IsZero() {
		return w.Elapsed
	}
	if !w.MagpieReadAt.IsZero() {
		return w.MagpieReadAt
	}
	return w.ReadAt
}

// historyCutoff is the start of the oldest day the history keeps
// (store.History Prune): a sample before it is not written, as it would
// make again a day file pruned.
func historyCutoff(cfg config.Config, now time.Time) time.Time {
	return now.UTC().Add(-time.Duration(cfg.HistoryRetentionDays) * 24 * time.Hour).Truncate(24 * time.Hour)
}

// askedGroup reports whether the quota group key, "<provider>:<pin>:
// <group>", is of a provider whose accounts Magpie reads only when asked.
func askedGroup(key string) bool {
	provider, _, _ := strings.Cut(key, ":")
	p := providers.Lookup(provider)
	return p != nil && p.ReadWhenAsked
}

// recordAskedSamples writes the history samples of group, a group of an
// account Magpie reads only when asked, applied now. Each sample is timed
// by its reading (askedSampleTime), and a window gets a sample only when
// that time is after that of the last sample this process took of it
// (askedLast): Magpie may give the same reading for days. Nothing of it is
// kept over a restart, which applies Magpie's reading again and may write
// the same sample again, with the same time and values; the history read
// for the page and get_quota_history merges such repeats of these
// accounts (store.MergeRepeatedSamples, askedGroup). The samples wait in
// askedUnwritten until written (writeAsked).
func (e *Engine) recordAskedSamples(group *GroupView, source quota.Source, now time.Time) {
	for _, w := range group.Windows {
		if w.Source != source || !w.ObservedAt.Equal(now) {
			continue
		}
		key := group.Key + "|" + w.ID
		at := askedSampleTime(w)
		if at.IsZero() || !at.After(e.askedLast[key]) {
			continue
		}
		if e.askedLast == nil {
			e.askedLast = map[string]time.Time{}
		}
		e.askedLast[key] = at
		record := store.Record{Kind: "s", Time: at.Unix(), Group: group.Key, Window: w.ID, Remaining: w.Remaining, Source: string(w.shown())}
		if !w.Reset.IsZero() {
			record.Reset = w.Reset.Unix()
		}
		e.askedUnwritten = append(e.askedUnwritten, record)
	}
	e.writeAsked()
}

// writeAsked writes the samples waiting in askedUnwritten one at a time,
// in order, each leaving the queue once written. A sample that fails to
// be written stays, with those after it, and is written by the next call:
// recordAskedSamples and flushSamples call it. A sample before the oldest
// day the history keeps (historyCutoff), checked before each write, is
// dropped, so that no pruned day file is made again.
func (e *Engine) writeAsked() {
	if len(e.askedUnwritten) == 0 || e.history == nil {
		return
	}
	cutoff := historyCutoff(e.config(), e.now())
	for len(e.askedUnwritten) > 0 {
		r := e.askedUnwritten[0]
		if r.Time >= cutoff.Unix() {
			if err := e.history.Append(r); err != nil {
				e.logf("warn", "写入历史记录失败，稍后重试：%v", err)
				return
			}
		}
		e.askedUnwritten = e.askedUnwritten[1:]
	}
	e.askedUnwritten = nil
}

// flushSamples writes pending samples whose minute has passed, or all of
// them when force is set, and the samples of accounts read only when asked
// still to be written (writeAsked). Each keeps the time of its reading; one
// before the oldest day the history keeps (historyCutoff) is dropped, so
// that no pruned day file is made again. Samples whose write fails stay
// pending (writeSamples).
func (e *Engine) flushSamples(now time.Time, force bool) {
	e.writeAsked()
	cutoff := historyCutoff(e.config(), now).Unix()
	var records []store.Record
	for key, record := range e.pendingSamp {
		last := e.lastSample[key]
		if !force && now.Sub(last.at) < time.Minute {
			continue
		}
		delete(e.pendingSamp, key)
		if record.Time < cutoff {
			continue
		}
		records = append(records, record)
	}
	e.writeSamples(records, now)
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// resetFeed is a site whose reset signals the loop reads and forwards.
type resetFeed struct {
	source notify.ResetSource
	// updates returns the site's settings.
	updates func(config.Config) config.ResetUpdates
	// state returns where state.json keeps the site's records.
	state func(*store.State) **store.ResetFeedState
	// next is when the site is read next, if its forwarding is on.
	next time.Time
}

// resetFeeds returns the sites, each to be read first at next.
func resetFeeds(next time.Time) []*resetFeed {
	return []*resetFeed{{
		source:  notify.DidCodexReset,
		updates: func(cfg config.Config) config.ResetUpdates { return cfg.CodexResetUpdates },
		state:   func(st *store.State) **store.ResetFeedState { return &st.CodexReset },
		next:    next,
	}, {
		source:  notify.AgyReset,
		updates: func(cfg config.Config) config.ResetUpdates { return cfg.AgyResetUpdates },
		state:   func(st *store.State) **store.ResetFeedState { return &st.AgyReset },
		next:    next,
	}}
}

// Notification delivery and early ignition share the Agy Reset request,
// but neither one's switch or delivery progress enables the other.
func (f *resetFeed) enabled(cfg config.Config) bool {
	return f.updates(cfg).Enabled || f.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg)
}

// nextFeed is when the first enabled site is read next, zero for none.
func nextFeed(cfg config.Config, feeds []*resetFeed) time.Time {
	var next time.Time
	for _, feed := range feeds {
		if feed.enabled(cfg) && (next.IsZero() || feed.next.Before(next)) {
			next = feed.next
		}
	}
	return next
}

// pollResetFeeds reads the sites that are on and due at now, and forwards
// their signals. The sites are read at the same time, so that the loop waits
// for one request timeout at most when none of them answers.
func (e *Engine) pollResetFeeds(ctx context.Context, cfg config.Config, feeds []*resetFeed, now time.Time) []agyResetSignal {
	if !agyResetEnabled(cfg) && e.state.AgyIgnition != nil {
		e.state.AgyIgnition = nil // take a fresh baseline when enabled again
		e.dirty = true
	}
	type reading struct {
		feed    *resetFeed
		records []notify.ResetRecord
		err     error
	}
	var due []*reading
	for _, feed := range feeds {
		if feed.enabled(cfg) && !now.Before(feed.next) {
			due = append(due, &reading{feed: feed})
		}
	}
	client, userAgent := &http.Client{Timeout: cfg.RequestTimeout()}, "magpie-lamplighter/"+e.version
	var wg sync.WaitGroup
	for _, r := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					r.err = fmt.Errorf("panic: %v", p)
				}
			}()
			c := client
			if r.feed.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg) {
				c = &http.Client{Timeout: cfg.RequestTimeout(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			}
			r.records, r.err = notify.FetchResetRecords(ctx, r.feed.source, c, userAgent)
		}()
	}
	wg.Wait()
	var resets []agyResetSignal
	for _, r := range due {
		if r.err == nil && r.feed.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg) {
			resets = e.newAgyResets(r.records, e.now())
		}
		if r.err != nil || r.feed.updates(cfg).Enabled {
			e.forwardResetRecords(ctx, cfg, r.feed, r.records, r.err)
		}
		r.feed.next = alignedAfter(e.now(), time.Duration(r.feed.updates(cfg).PollSeconds)*time.Second)
	}
	return resets
}

// forwardResetRecords sends the news among the records read from feed, or
// logs the error of reading them.
func (e *Engine) forwardResetRecords(ctx context.Context, cfg config.Config, feed *resetFeed, records []notify.ResetRecord, err error) {
	name := feed.source.Name
	if err != nil {
		e.logf("warn", "%s 检查失败：%v", name, err)
		return
	}
	var sender notify.Sender
	if e.alerts != nil && e.alerts.Sender != nil {
		sender = recordingSender{e: e, next: e.alerts.Sender}
	}
	state := feed.state(e.state)
	if *state == nil {
		*state = &store.ResetFeedState{}
	}
	sent := notify.ProcessResetRecords(ctx, feed.source, *state, records, feed.updates(cfg).NotifyCurrentPending, sender, cfg.Location(), e.language(), e.now())
	if sent > 0 {
		e.addEventDetail("info", feed.source.Kind, "", name, fmt.Sprintf("已发送 %d 条通知", sent), fmt.Sprintf("%s：已发送 %d 条通知", name, sent),
			map[string]string{"count": strconv.Itoa(sent)})
	}
	e.dirty = true
}

var errNoTarget = errors.New("找不到该点火目标")
