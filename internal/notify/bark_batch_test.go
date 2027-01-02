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
