package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResetPageCache(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		fmt.Fprintf(w, `{"ok":true,"data":{"page":%s,"items":[{"kind":"reset_completed","id":"%d"}],"hasNext":true}}`, r.URL.Query().Get("page"), n)
	}))
	defer srv.Close()
	now := time.Now()
	e := New(Options{Now: func() time.Time { return now }})
	// 未启动后台转发。页面可独立查询，不改变通知或事件。
	for _, site := range e.resetPages {
		site.source.RecordsURL = srv.URL
	}
	read := func(source string, n, fresh int) {
		data, err := e.ResetPage(t.Context(), source, n)
		if err != nil || len(data.Items) != 1 || data.FreshFor != fresh {
			t.Errorf("%s page %d: %+v, %v", source, n, data, err)
		}
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() { read("codex", 1, 300) })
	}
	group.Wait()
	if hits.Load() != 1 {
		t.Fatalf("concurrent requests: %d", hits.Load())
	}
	now = now.Add(4 * time.Minute)
	read("codex", 1, 60)
	read("agy", 1, 300)
	read("codex", 2, 300)
	if hits.Load() != 3 {
		t.Fatalf("after cache hit and two misses: %d", hits.Load())
	}
	now = now.Add(time.Minute)
	read("codex", 1, 300)
	// 首屏改变，第二页即使没有到期也需要重读。
	read("codex", 2, 300)
	read("agy", 1, 240)
	if hits.Load() != 5 || len(e.events) != 0 {
		t.Fatalf("hits %d events %v", hits.Load(), e.events)
	}
}

func TestResetPageBackoff(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprintf(w, `{"ok":true,"data":{"page":%s,"items":[],"hasNext":false}}`, r.URL.Query().Get("page"))
	}))
	defer srv.Close()
	now := time.Now()
	e := New(Options{Now: func() time.Time { return now }})
	e.resetPages["agy"].source.RecordsURL = srv.URL
	read := func(page int) error {
		_, err := e.ResetPage(t.Context(), "agy", page)
		return err
	}
	if read(1) == nil {
		t.Fatal("expected 429")
	}
	now = now.Add(time.Minute)
	if read(2) == nil || hits.Load() != 1 {
		t.Fatal("did not wait for Retry-After")
	}
	now = now.Add(time.Minute)
	if err := read(1); err != nil {
		t.Fatal(err)
	}
	for i := range resetPageBudget - 2 {
		if err := read(i + 2); err != nil {
			t.Fatal(err)
		}
	}
	if read(resetPageBudget) == nil || hits.Load() != resetPageBudget {
		t.Fatalf("unexpected hits: %d", hits.Load())
	}
	if err := read(1); err != nil {
		t.Fatalf("cached page: %v", err)
	}
	now = now.Add(time.Hour)
	if err := read(1); err != nil {
		t.Fatal(err)
	}
}

func TestResetPageCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	e := New(Options{})
	e.resetPages["codex"].source.RecordsURL = srv.URL
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := e.ResetPage(ctx, "codex", 1); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiting, stop := context.WithCancel(ctx)
	stop()
	if _, err := e.ResetPage(waiting, "codex", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting: %v", err)
	}
	e.Cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("during request: %v", err)
	}
}

func TestResetPreviewsJoinOnRecordNotSignalOrTime(t *testing.T) {
	var lookups atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("kind") == "reset_scheduled" {
			lookups.Add(1)
			if q.Get("page") == "1" {
				fmt.Fprint(w, `{"ok":true,"data":{"page":1,"items":[{"id":"3","kind":"reset_scheduled","scheduleState":"fulfilled","completionRecordId":"other","announcedAt":"2026-12-30T02:00:00Z"}],"hasNext":true}}`)
			} else {
				fmt.Fprint(w, `{"ok":true,"data":{"page":2,"items":[
					{"id":"1","kind":"reset_scheduled","scheduleState":"fulfilled","completionRecordId":"manual:1","announcedAt":"2026-12-29T00:58:05Z","effectiveAt":"2026-12-29T08:00:00Z"},
					{"id":"2","kind":"reset_scheduled","scheduleState":"fulfilled","completionRecordId":"5","announcedAt":"2026-12-31T04:13:28Z","completedAt":"2027-01-01T01:10:43Z"}],"hasNext":false}}`)
			}
			return
		}
		fmt.Fprintf(w, `{"ok":true,"data":{"page":%s,"items":[
			{"id":"manual:1","kind":"reset_completed","relatedRecordIds":["1"],"completedAt":"2026-12-30T01:50:00Z"},
			{"id":"5","signalId":"rs_f","kind":"reset_completed","relatedRecordIds":["2","3"],"announcedAt":"2027-01-01T01:10:43Z"},
			{"id":"6","kind":"reset_completed","relatedRecordIds":["3"]}],"hasNext":false}}`, q.Get("page"))
	}))
	defer srv.Close()
	e := New(Options{})
	e.resetPages["codex"].source.RecordsURL = srv.URL + "?kind=all&pageSize=10"
	for _, n := range []int{1, 2} {
		p, err := e.ResetPage(t.Context(), "codex", n)
		if err != nil || len(p.Items) != 3 {
			t.Fatalf("page: %+v, %v", p, err)
		}
		a, b, c := p.Items[0], p.Items[1], p.Items[2]
		if a.Preview.Format(time.RFC3339) != "2026-12-29T00:58:05Z" || !a.Announced.IsZero() || a.Start.Format(time.RFC3339) != "2026-12-30T01:50:00Z" ||
			b.Preview.Format(time.RFC3339) != "2026-12-31T04:13:28Z" || !b.Start.IsZero() || b.Announced.Format(time.RFC3339) != "2027-01-01T01:10:43Z" || !c.Preview.IsZero() {
			t.Fatalf("mixed fields: %+v", p.Items)
		}
	}
	if lookups.Load() != 2 {
		t.Errorf("schedule pages fetched %d times", lookups.Load())
	}
}

func TestPreviewsOptionalAndShareBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("kind") == "reset_scheduled" {
			w.Header().Set("Retry-After", "90")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, `{"ok":true,"data":{"page":1,"items":[{"id":"1","kind":"reset_completed","relatedRecordIds":["p"],"effectiveAt":"2026-12-30T01:50:00Z"}],"hasNext":false}}`)
	}))
	defer srv.Close()
	e := New(Options{})
	site := e.resetPages["agy"]
	site.source.RecordsURL = srv.URL
	p, err := e.ResetPage(t.Context(), "agy", 1)
	if err != nil || len(p.Items) != 1 || p.Items[0].Start.IsZero() || !p.Items[0].Preview.IsZero() || len(site.attempts) != 2 {
		t.Fatalf("page=%+v, err=%v, attempts=%d", p, err, len(site.attempts))
	}
	if _, err := e.ResetPage(t.Context(), "agy", 2); err == nil || len(site.attempts) != 2 {
		t.Error("ignored Retry-After")
	}
}

func TestResetPreviewsUpdateBelowPinnedSchedule(t *testing.T) {
	now := time.Now()
	var updated atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var items string
		if r.URL.Query().Get("kind") == "reset_scheduled" {
			items = `{"id":"p0","kind":"reset_scheduled","scheduleState":"fulfilled","completionRecordId":"c0","announcedAt":"2026-12-25T00:00:00Z"}`
			if updated.Load() {
				items += `,{"id":"p2","kind":"reset_scheduled","scheduleState":"fulfilled","completionRecordId":"c2","announcedAt":"2026-12-27T00:00:00Z"}`
			}
		} else {
			items = `{"id":"pin","kind":"reset_scheduled","scheduleState":"pending"}`
			if updated.Load() {
				items += `,{"id":"c2","kind":"reset_completed","relatedRecordIds":["p2"]}`
			}
			items += `,{"id":"c0","kind":"reset_completed","relatedRecordIds":["p0"]}`
		}
		fmt.Fprintf(w, `{"ok":true,"data":{"page":1,"items":[%s],"hasNext":false}}`, items)
	}))
	defer srv.Close()
	e := New(Options{Now: func() time.Time { return now }})
	e.resetPages["codex"].source.RecordsURL = srv.URL
	first, err := e.ResetPage(t.Context(), "codex", 1)
	if err != nil || len(first.Items) != 2 || first.Items[1].Preview.IsZero() {
		t.Fatalf("initial page %+v, %v", first, err)
	}
	now = now.Add(5 * time.Minute)
	updated.Store(true)
	next, err := e.ResetPage(t.Context(), "codex", 1)
	if err != nil || len(next.Items) != 3 || next.Items[1].Preview.Format(time.DateOnly) != "2026-12-27" {
		t.Fatalf("updated page %+v, %v", next, err)
	}
}

func TestPreviewDeadlineDoesNotBlockHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("kind") == "reset_scheduled" {
			<-r.Context().Done()
			return
		}
		if r.URL.Query().Get("page") == "1" {
			fmt.Fprint(w, `{"ok":true,"data":{"page":1,"items":[{"id":"a","kind":"reset_completed","relatedRecordIds":["p"]}],"hasNext":true}}`)
		} else {
			fmt.Fprint(w, `{"ok":true,"data":{"page":2,"items":[],"hasNext":false}}`)
		}
	}))
	defer srv.Close()
	e := New(Options{})
	e.resetPages["codex"].source.RecordsURL = srv.URL
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if p, err := e.ResetPage(ctx, "codex", 1); err != nil || len(p.Items) != 1 {
		t.Fatalf("first page: %+v, %v", p, err)
	}
	if _, err := e.ResetPage(t.Context(), "codex", 2); err != nil {
		t.Fatalf("next page: %v", err)
	}
}
