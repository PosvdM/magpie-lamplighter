package engine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/PosvdM/magpie-lamplighter/internal/config"
	"github.com/PosvdM/magpie-lamplighter/internal/notify"
)

type resetSender struct{ sent []notify.Message }

func (s *resetSender) Send(_ context.Context, msg notify.Message) error {
	s.sent = append(s.sent, msg)
	return nil
}

func TestNextFeedOfTheSitesThatAreOn(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	feeds := resetFeeds(now)
	feeds[1].next = now.Add(-time.Minute)
	cfg := config.Default()
	if got := nextFeed(cfg, feeds); !got.IsZero() {
		t.Fatalf("both off: %v", got)
	}
	cfg.CodexResetUpdates.Enabled = true
	if got := nextFeed(cfg, feeds); !got.Equal(now) {
		t.Fatalf("Did Codex Reset on: %v", got)
	}
	cfg.AgyResetUpdates.Enabled = true
	if got := nextFeed(cfg, feeds); !got.Equal(now.Add(-time.Minute)) {
		t.Fatalf("both on: %v", got)
	}
}

// Each site keeps its own records: the same ID on both is news on both, and
// each records an event of its own.
func TestResetFeedsAreKeptApart(t *testing.T) {
	c := &clock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	e, _ := newTestEngine(t, standardHost(c), c)
	sender := &resetSender{}
	e.alerts = &notify.Alerts{Sender: sender}
	items := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"ok":true,"data":{"items":[`+items+`]}}`)
	}))
	defer server.Close()
	feeds := resetFeeds(c.t)
	poll := func() {
		for _, feed := range feeds {
			feed.source.RecordsURL = server.URL
			e.pollResetFeed(context.Background(), e.config(), feed)
		}
	}
	poll()
	items = `{"id":"1","kind":"reset_completed","resetType":"global","announcedAt":"2026-12-25T11:00:00Z"}`
	poll()
	poll()
	if len(sender.sent) != 2 || sender.sent[0].Kind != notify.KindCodexReset || sender.sent[1].Kind != notify.KindAgyReset {
		t.Fatalf("sent %+v", sender.sent)
	}
	if e.state.CodexReset == nil || e.state.AgyReset == nil || e.state.CodexReset == e.state.AgyReset ||
		len(e.state.CodexReset.SeenKeys) != 1 || len(e.state.AgyReset.SeenKeys) != 1 {
		t.Fatalf("state %+v, %+v", e.state.CodexReset, e.state.AgyReset)
	}
}
