package engine

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// Status and the MCP tools run outside the loop, which owns e.state: they
// read the flags the loop keeps in the groups (GroupView placeholder)
// under mu, and never e.state, whose maps the loop writes meanwhile. Run
// with -race, as CI does; without it, a write to e.state.Scheduler from a
// reader can still crash the test with Go's concurrent map check.
func TestStatusAndToolsDoNotTouchTheLoopsState(t *testing.T) {
	read := time.Date(2026, 12, 14, 8, 27, 6, 0, time.UTC)
	c := &clock{t: time.Date(2026, 12, 14, 16, 40, 0, 0, shanghai)}
	h, e := agyHost(t, c)
	ctx := context.Background()
	setKept(h, agyFiveHour(read, 100, read.Add(quota.FiveHours)))
	e.pollKept(ctx)
	e.refreshTargets(e.config())
	e.mu.Lock()
	e.running, e.lastPoll = true, c.t
	e.mu.Unlock()
	b := NewMCPBackend(e)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = e.Status()
				if _, err := b.CallTool(context.Background(), "list_quotas", map[string]string{}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	// The loop's own work on e.state: targets come and go.
	for i := 0; i < 2000; i++ {
		delete(e.state.Scheduler, agyGemini)
		e.state.Target("loop:" + strconv.Itoa(i%50)).LastAttemptEpoch = float64(i)
		e.state.Target(agyGemini)
		if i%100 == 0 {
			e.refreshTargets(e.config())
		}
	}
	close(stop)
	wg.Wait()
	if v := agyView(t, e); !v.Rolling {
		t.Fatalf("the placeholder is no longer shown: %+v", v)
	}
}
