package notify

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/store"
)

func TestDeliveryRepeatedGroup(t *testing.T) {
	for _, recovering := range []bool{true, false} {
		ctx := context.Background()
		now := time.Now()
		st := store.NewState()
		bark, hook := &fakeSender{}, &fakeSender{}
		f := &Fanout{Batch: &BarkBatch{Now: func() time.Time { return now }, Language: func() string { return "zh" }}, Channels: []Channel{{Name: "Bark", Sender: bark}, {Name: "Webhook", Sender: hook}}}
		a := alerts(config.Default(), f)
		full, zero := 90., 0.
		if recovering {
			full, zero = zero, full
		}
		a.ProcessGroup(ctx, st, group(full, full, now), now)
		now = now.Add(time.Hour)
		g := group(zero, full, now)
		a.ProcessGroup(ctx, st, g, now)
		if !recovering {
			g.Windows[1].Remaining = zero
		}
		a.ProcessGroup(ctx, st, g, now.Add(31*time.Second))
		a.PrepareBark(st, nil)
		a.FlushBark(ctx, st, nil)
		if len(bark.sent) != 1 || !recovering && len(bark.sent[0].Items) != 2 {
			t.Errorf("recovery %t: %v", recovering, bark.sent)
		}
	}
}

func TestDeliveryInvalidWebhook(t *testing.T) {
	now := time.Now()
	ctx := context.Background()
	st := store.NewState()
	bark := &fakeSender{}
	f := &Fanout{Batch: &BarkBatch{Now: func() time.Time { return now }, Language: func() string { return "zh" }}, Channels: []Channel{{Name: "Bark", Sender: bark}}, Invalid: errors.New("bad hook")}
	a := alerts(config.Default(), f)
	a.OnError = func(m Message, err error) { t.Errorf("unexpected error %s %s", m.Title, err) }
	a.ProcessGroup(ctx, st, group(90, 90, now), now)
	a.ProcessGroup(ctx, st, group(0, 90, now), now)
	a.PrepareBark(st, nil)
	a.FlushBark(ctx, st, nil)
	if len(bark.sent) != 1 {
		t.Fatal(bark.sent)
	}
}

func TestDeliverySharedReturnSameSecondPools(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	at := now.Add(-6 * time.Minute).Unix()
	st := store.NewState()
	st.Totals = map[string]*store.TotalState{}
	pools := map[string]*Pool{}
	for _, key := range []string{"first", "second"} {
		st.Totals[key] = &store.TotalState{PendingRecovery: &store.TotalRecovery{At: at, Back: true, Delivery: store.Delivery{Queued: true}}}
		p := &Pool{Label: key, due: true, summary: BarkAvailability{Available: 1, Total: 2}}
		p.State.Available = 1
		p.State.Pending = &store.AvailabilityNotice{At: at, Classes: []bool{false}}
		p.previous = []store.BarkBatch{{
			Kind: KindRecovery, RetryAt: now.Unix(),
			Totals: []store.BarkRef{{Window: AvailabilityWindow, At: at}, {Key: key, Window: "seven-day", At: at}},
		}}
		pools[key] = p
	}
	sent, failed := &fakeSender{}, &fakeSender{fail: true}
	f := &Fanout{Batch: &BarkBatch{Now: func() time.Time { return now }, Language: func() string { return "zh" }}, Channels: []Channel{{Name: "Bark", Sender: sent}}}
	a := alerts(config.Default(), f)
	a.PrepareBark(st, pools)
	a.FinishPool(ctx, pools["first"], now)
	f.Channels[0].Sender = failed
	a.FinishPool(ctx, pools["second"], now)
	a.FlushBark(ctx, st, pools)
	if len(sent.sent) != 1 || st.Totals["first"].PendingRecovery != nil || pools["first"].State.Pending != nil {
		t.Fatal("successful pool still pending")
	}
	other := st.Totals["second"].PendingRecovery
	retry := pools["second"].State.Batches
	if other == nil || other.Delivery.Pushed || !other.Delivery.Queued || len(retry) != 1 || len(retry[0].Totals) != 2 || st.Totals["second"].RetryAt != retry[0].RetryAt {
		t.Fatal(other, retry)
	}
}
