package store_test

import (
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

var c0 = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

func bindRoom(t *testing.T, db store.DB, roomID string, released bool) {
	t.Helper()
	var at *time.Time
	if released {
		at = &c0
	}
	exec(t, db, "INSERT INTO bindings (room_id, origin, run_id, released_at) VALUES ($1, 'inbound', 1, $2)", roomID, at)
}

func next(t *testing.T, db store.DB, now time.Time) *store.HistoryCrawl {
	t.Helper()
	c, err := store.NextReadyCrawl(t.Context(), db, now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func must(t *testing.T, ok bool, err error, want bool, what string) {
	t.Helper()
	if err != nil || ok != want {
		t.Errorf("%s = %v %v, want %v", what, ok, err, want)
	}
}

func TestCrawls_EnqueueBoundOncePerRoom(t *testing.T) {
	db := storetest.New(t)
	bindRoom(t, db, "!a:example.com", false)
	bindRoom(t, db, "!gone:example.com", true)
	if n, err := store.EnqueueBoundCrawls(t.Context(), db); err != nil || n != 1 {
		t.Fatalf("enqueue = %d %v, want 1", n, err)
	}
	if n, _ := store.EnqueueBoundCrawls(t.Context(), db); n != 0 {
		t.Errorf("second enqueue = %d", n)
	}
	c := next(t, db, c0)
	ok, err := store.StartCrawl(t.Context(), db, c.ID, "t1")
	must(t, ok, err, true, "start")
	ok, err = store.FinishCrawl(t.Context(), db, c.ID, "done", "complete")
	must(t, ok, err, true, "finish")
	exec(t, db, "UPDATE bindings SET released_at = now()")
	bindRoom(t, db, "!a:example.com", false)
	if n, _ := store.EnqueueBoundCrawls(t.Context(), db); n != 0 {
		t.Errorf("a room that had its crawl is queued again: %d", n)
	}
	if got := scalar[string](t, db, "SELECT status || '/' || reason || '/' || token FROM history_crawls"); got != "done/complete/t1" {
		t.Errorf("row = %s", got)
	}
}

func TestCrawls_NextReadyRespectsNotBefore(t *testing.T) {
	db := storetest.New(t)
	bindRoom(t, db, "!a:example.com", false)
	bindRoom(t, db, "!b:example.com", false)
	if _, err := store.EnqueueBoundCrawls(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	first := next(t, db, c0)
	if first.RoomID != "!a:example.com" || first.Status != "queued" {
		t.Fatalf("first = %+v", first)
	}
	ok, err := store.DeferCrawl(t.Context(), db, first.ID, "queued", c0.Add(time.Minute))
	must(t, ok, err, true, "defer")
	second := next(t, db, c0)
	if second.RoomID != "!b:example.com" {
		t.Fatalf("second = %+v", second)
	}
	ok, err = store.FinishCrawl(t.Context(), db, second.ID, "failed", "matrix_error")
	must(t, ok, err, true, "finish")
	if c := next(t, db, c0.Add(59*time.Second)); c != nil {
		t.Errorf("crawl ready too early: %+v", c)
	}
	again := next(t, db, c0.Add(time.Minute))
	if again == nil || again.ID != first.ID || !again.NotBefore.Equal(c0.Add(time.Minute)) {
		t.Fatalf("again = %+v", again)
	}
	ok, err = store.StartCrawl(t.Context(), db, first.ID, "t9")
	must(t, ok, err, true, "start")
	crawling := next(t, db, c0.Add(time.Minute))
	if crawling.Status != "crawling" || *crawling.Token != "t9" {
		t.Errorf("crawling = %+v", crawling)
	}
	ok, err = store.DeferCrawl(t.Context(), db, first.ID, "crawling", c0.Add(2*time.Minute))
	must(t, ok, err, true, "defer crawling")
	ok, err = store.CrawlProgress(t.Context(), db, first.ID, "t5", 3, 2)
	must(t, ok, err, true, "progress")
	p := next(t, db, c0)
	if *p.Token != "t5" || p.Events != 3 || p.Inserted != 2 || p.NotBefore != nil {
		t.Errorf("progressed = %+v", p)
	}
}

func TestCrawls_TransitionsAreStatusGuarded(t *testing.T) {
	db := storetest.New(t)
	bindRoom(t, db, "!a:example.com", false)
	_, _ = store.EnqueueBoundCrawls(t.Context(), db)
	c := next(t, db, c0)
	ok, err := store.CrawlProgress(t.Context(), db, c.ID, "t1", 1, 1)
	must(t, ok, err, false, "progress of a queued crawl")
	ok, err = store.DeferCrawl(t.Context(), db, c.ID, "crawling", c0)
	must(t, ok, err, false, "defer as crawling while queued")
	ok, err = store.StartCrawl(t.Context(), db, c.ID, "t1")
	must(t, ok, err, true, "start")
	ok, err = store.StartCrawl(t.Context(), db, c.ID, "t2")
	must(t, ok, err, false, "second start")
	ok, err = store.FinishCrawl(t.Context(), db, c.ID, "done", "cap")
	must(t, ok, err, true, "finish")
	ok, err = store.FinishCrawl(t.Context(), db, c.ID, "failed", "matrix_error")
	must(t, ok, err, false, "finish of a done crawl")
	ok, err = store.CrawlProgress(t.Context(), db, c.ID, "t3", 1, 1)
	must(t, ok, err, false, "progress of a done crawl")
	if _, err := store.DeferCrawl(t.Context(), db, c.ID, "done", c0); err == nil {
		t.Error("deferring a done crawl is not an error")
	}
	if next(t, db, c0) != nil {
		t.Error("a done crawl is ready")
	}
	if got := scalar[string](t, db, "SELECT status || '/' || reason || '/' || (done_at IS NOT NULL)::text FROM history_crawls"); got != "done/cap/true" {
		t.Errorf("row = %s", got)
	}
	bindRoom(t, db, "!b:example.com", false)
	_, _ = store.EnqueueBoundCrawls(t.Context(), db)
	q := next(t, db, c0)
	ok, err = store.FinishCrawl(t.Context(), db, q.ID, "done", "not_visible")
	must(t, ok, err, true, "finish of a queued crawl")
	for _, bad := range []string{"queued", "crawling"} {
		if _, err := store.FinishCrawl(t.Context(), db, q.ID, bad, "x"); err == nil {
			t.Errorf("finish as %s is not an error", bad)
		}
	}
}
