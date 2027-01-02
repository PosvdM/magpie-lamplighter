package notify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

// Channel is one configured push channel.
type Channel struct {
	Name   string
	Sender Sender
	// Filter selects the items the channel takes, nil for all. A message
	// without items, such as a credential problem, always goes out.
	Filter *config.NotificationChannel
}

// Inbox keeps items for the get_notifications tool. Messages without items
// do not reach it.
type Inbox struct {
	Filter *config.NotificationChannel
	Put    func(items []Item) error
}

// ErrFiltered means that no channel selected the message: it is done with,
// as with ErrNotConfigured, which it wraps.
var ErrFiltered = fmt.Errorf("没有通知渠道选择这条通知：%w", ErrNotConfigured)

// ErrInboxOnly means that the message went to the MCP inbox and to no push
// channel: it is done with, and no push is recorded. It wraps
// ErrNotConfigured.
var ErrInboxOnly = fmt.Errorf("只存入 MCP 收件箱：%w", ErrNotConfigured)

// Outcome is what became of a message, by item; a message without items
// counts as one.
type Outcome struct {
	// A covered threshold shares the log event of the actual outage push.
	folded bool
	// Done marks the items with nothing left to deliver, and Progress says
	// what is done of each; it goes into the next try of the others.
	Done     []bool
	Progress []store.Delivery
	// Sent is the part of the message a push channel accepted in this try,
	// and Failed the part to try again; nil for none.
	Sent, Failed *Message
	// Err is why Failed is not nil. Otherwise it is nil when something was
	// pushed, else ErrNotConfigured, ErrFiltered or ErrInboxOnly.
	Err error
}

// ItemSender is a Sender that reports the outcome by item. progress is that
// of the earlier tries, nil for none.
type ItemSender interface {
	Sender
	SendItems(ctx context.Context, msg Message, progress []store.Delivery) Outcome
}

// SendItems sends msg with s. For a plain Sender the message succeeds or
// fails as a whole.
func SendItems(ctx context.Context, s Sender, msg Message, progress []store.Delivery) Outcome {
	if s, ok := s.(ItemSender); ok {
		return s.SendItems(ctx, msg, progress)
	}
	n := max(1, len(msg.Items))
	out := Outcome{Done: make([]bool, n), Progress: make([]store.Delivery, n), Err: s.Send(ctx, msg)}
	switch {
	case out.Err == nil:
		out.Sent = &msg
	case !errors.Is(out.Err, ErrNotConfigured):
		out.Failed = &msg
		return out
	}
	for i := range out.Done {
		out.Done[i] = true
	}
	return out
}

// Fanout sends each message to every channel that selected it at once, so a
// channel that does not answer does not hold up the others. Each channel
// gets the message with the items it selected.
//
// An item counts as pushed when one push channel accepts it; retrying it
// would repeat it on the channels that already did. The failed channels go
// to OnChannelError. The MCP inbox is apart: a push does not stand for it,
// nor it for a push, so each is retried without repeating the other.
type Fanout struct {
	Batch    *BarkBatch
	Channels []Channel
	// Invalid is why the webhook could not be built, and InvalidFilter what
	// it would take. Items no other push channel takes then fail with
	// Invalid, and are retried once the settings are fixed.
	Invalid       error
	InvalidFilter *config.NotificationChannel
	Inbox         *Inbox
	// OnChannelError runs on the caller's goroutine for each channel that
	// failed while others pushed all of its items.
	OnChannelError func(msg Message, err error)
}

// Send delivers msg. It fails when it is left to deliver; the caller then
// sends it again. Without channels it returns ErrNotConfigured:
// notifications are off. It is for messages without items, which go to the
// push channels alone: a message with items sent again repeats what is done
// of it, so its caller uses SendItems and keeps the progress.
func (f *Fanout) Send(ctx context.Context, msg Message) error {
	return f.SendItems(ctx, msg, nil).Err
}

// SendItems implements ItemSender.
func (f *Fanout) SendItems(ctx context.Context, msg Message, progress []store.Delivery) Outcome {
	n := max(1, len(msg.Items))
	out := Outcome{Done: make([]bool, n), Progress: make([]store.Delivery, n)}
	copy(out.Progress, progress)
	// wanted returns the items filter takes that are not pushed yet, and
	// whether it takes items of ScopeBoth as the total.
	quota := len(msg.Items) > 0 && msg.Items[0].Scope != ScopeGlobal
	wanted := func(filter *config.NotificationChannel) (keep []bool, total bool) {
		keep = make([]bool, n)
		for i := range keep {
			keep[i] = !out.Progress[i].Pushed
			if len(msg.Items) > 0 && keep[i] {
				var item Item
				item, keep[i] = route(filter, msg.Items[i])
				total = total || keep[i] && msg.Items[i].Scope == ScopeBoth && item.Scope == config.ScopeTotal
			}
		}
		return keep, total
	}

	failed := make([]bool, n)
	queued, inboxErr := f.queue(msg, out.Progress, failed)

	// Deferred delivery can turn a failed push into a success, never a failed inbox write.
	inboxFailed := slices.Clone(failed)
	type push struct {
		channel Channel
		keep    []bool
		msg     Message
		err     error
	}
	var pushes []*push
	tried := make([]bool, n)
	var deferred *heldBark
	var waiting []bool
	for _, channel := range f.Channels {
		keep, total := wanted(channel.Filter)
		if part, ok := msg.only(keep, total); ok {
			if channel.Name == "Bark" && quota && f.Batch != nil {
				part.Items = slices.Clone(part.Items)
				for i, item := range part.Items {
					part.Items[i], _ = route(channel.Filter, item)
				}
				if part.Group != "" && (part.Kind == KindRecovery || slices.ContainsFunc(part.Items, func(i Item) bool {
					return i.Type == SeverityExhausted || i.Type == KindReminder && i.RemainingPercent != nil && *i.RemainingPercent <= ExhaustedRemaining
				})) {
					deferred = &heldBark{msg: part, channel: channel}
					waiting = keep
					merge(tried, keep)
					continue
				}
				part = f.Batch.prepare(ctx, &channel, part)
			}
			if channel.Name != "Bark" {
				part.memberKeys, part.pool, part.rising, part.reminding = nil, nil, nil, nil
			}
			pushes = append(pushes, &push{channel: channel, keep: keep, msg: part})
			merge(tried, keep)
		}
	}
	if len(pushes) == 1 {
		out.folded = pushes[0].msg.folded && inboxErr == nil
	}
	var wg sync.WaitGroup
	for _, p := range pushes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					p.err = fmt.Errorf("%s：内部错误：%v", p.channel.Name, r)
				}
			}()
			p.err = p.channel.Sender.Send(ctx, p.msg)
			if p.err != nil && !strings.HasPrefix(p.err.Error(), p.channel.Name) {
				p.err = fmt.Errorf("%s：%w", p.channel.Name, p.err)
			}
		}()
	}
	wg.Wait()

	pushed := make([]bool, n)
	for _, p := range pushes {
		if p.err == nil {
			merge(pushed, p.keep)
		}
	}
	for _, p := range pushes {
		if m := p.msg.merged; m != nil {
			m.record(p.msg.pool, p.msg.Items[0].Window, p.err == nil, pushed[0], f.Batch.Now().Add(totalRetryGap))
		}
	}
	var errs []string
	for _, p := range pushes {
		if p.err == nil {
			continue
		}
		left := false
		for i, keep := range p.keep {
			if keep && !pushed[i] {
				left, failed[i] = true, true
			}
		}
		if left {
			errs = append(errs, p.err.Error())
		} else if f.OnChannelError != nil {
			f.OnChannelError(p.msg, p.err)
		}
	}
	if f.Invalid != nil {
		left := false
		keep, _ := wanted(f.InvalidFilter)
		for i := range keep {
			if keep[i] && !tried[i] {
				left, failed[i] = true, true
			}
		}
		if left {
			errs = append(errs, f.Invalid.Error())
		}
	}
	if inboxErr != nil {
		errs = append(errs, inboxErr.Error())
	}

	for i := range out.Done {
		out.Done[i] = !failed[i]
		if quota && f.Batch != nil && out.Progress[i].Pushed && f.Batch.pending(msg, msg.Items[i], inboxFailed[i]) {
			out.Done[i] = false
		}
		out.Progress[i].Pushed = out.Progress[i].Pushed || pushed[i]
	}
	if deferred != nil {
		for i, keep := range waiting {
			if keep {
				item := deferred.msg.Items[len(deferred.items)]
				deferred.items = append(deferred.items, &heldItem{Item: item, inboxFailed: inboxFailed[i], pushed: pushed[i]})
				out.Done[i] = false
			}
		}
		f.Batch.hold(deferred)
	}
	// A message that cannot be split is reported whole.
	part := func(keep []bool) *Message {
		if !slices.Contains(keep, true) {
			return nil
		}
		if part, ok := msg.only(keep, false); ok {
			return &part
		}
		return &msg
	}
	out.Sent, out.Failed = part(pushed), part(failed)
	if len(pushes) == 1 && inboxErr == nil {
		if d, ok := pushes[0].channel.Sender.(*barkDispatch); ok {
			if out.Sent != nil {
				out.Sent = &d.msg
			}
			if out.Failed != nil {
				out.Failed = &d.msg
			}
		}
	}
	switch {
	case out.Failed != nil:
		out.Err = errors.New(strings.Join(errs, "；"))
	case out.Sent != nil:
	case queued:
		out.Err = ErrInboxOnly
	case len(f.Channels) == 0 && f.Invalid == nil && (f.Inbox == nil || len(msg.Items) == 0):
		out.Err = ErrNotConfigured
	default:
		out.Err = ErrFiltered
	}
	return out
}

// queue puts the items of msg the inbox takes and does not hold yet into
// it, and marks them in progress, or in failed when that fails.
func (f *Fanout) queue(msg Message, progress []store.Delivery, failed []bool) (queued bool, err error) {
	if f.Inbox == nil {
		return false, nil
	}
	var items []Item
	var index []int
	for i, item := range msg.Items {
		if item, ok := route(f.Inbox.Filter, item); ok && !progress[i].Queued {
			items, index = append(items, item), append(index, i)
		}
	}
	if len(items) == 0 {
		return false, nil
	}
	defer func() {
		if r := recover(); r != nil {
			queued, err = false, fmt.Errorf("MCP：内部错误：%v", r)
		}
		for _, i := range index {
			progress[i].Queued, failed[i] = err == nil, err != nil
		}
	}()
	if err := f.Inbox.Put(items); err != nil {
		return false, fmt.Errorf("MCP：%w", err)
	}
	return true, nil
}

// merge sets the marks of from in to.
func merge(to, from []bool) {
	for i, set := range from {
		to[i] = to[i] || set
	}
}
