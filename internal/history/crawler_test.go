package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func TestCrawler_PrejoinMessagesBecomeHistoryRows(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one", "two", "three")
	r.allow(dm)
	r.crawl()
	if got, want := r.rows(), []string{"one|ignored|history|history", "two|ignored|history|history", "three|ignored|history|history"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if s := r.state(); s.Status != "done" || s.Reason != "complete" || s.Events != 3 || s.Ins != 3 {
		t.Errorf("state = %+v", s)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM inbound WHERE status = 'new'"); n != 0 {
		t.Errorf("%d history rows wait for a turn", n)
	}
}

func TestCrawler_StartsFromEventToken(t *testing.T) {
	r := newCrawlRig(t)
	ids := r.room(dm, nil, "old one", "old two", "live one", "live two")
	r.allow(dm)
	// The sync stored the last two; the crawl starts where the token of its oldest row points.
	for i, id := range ids[2:] {
		exec(t, r.db, "INSERT INTO inbound (event_id, room_id, sender, body, status, source, origin_ts) VALUES ($1, $2, $3, $4, 'new', 'sync', $5)",
			id, dm, alice, []string{"live one", "live two"}[i], t0.Add(time.Duration(i)*time.Second))
	}
	r.hs.Post(dm, alice, text("not yet synced"))
	want, err := r.mx.EventToken(t.Context(), dm, ids[2])
	if err != nil || want == "" {
		t.Fatalf("EventToken = %q %v", want, err)
	}
	r.crawl()
	if q := r.messageRequests(); len(q) == 0 || !strings.Contains(q[0], "from="+want) || !strings.Contains(q[0], "dir=b") {
		t.Errorf("first /messages query = %v, want a page backwards from %s", q, want)
	}
	got := r.rows()
	if !slices.Equal(got[:2], []string{"old one|ignored|history|history", "old two|ignored|history|history"}) || len(got) != 4 {
		t.Errorf("rows = %q", got)
	}
	if strings.Contains(strings.Join(got, ";"), "not yet synced") {
		t.Error("an event newer than the sync position became a history row")
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM inbound WHERE source = 'sync' AND status = 'new'"); n != 2 {
		t.Errorf("sync rows changed: %d", n)
	}
}

func TestCrawler_StartsAtSyncPositionWhenNoSyncedRow(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "old", "live")
	r.allow(dm)
	r.crawl()
	if q := r.messageRequests(); len(q) == 0 || !strings.Contains(q[0], "from=s1000000") {
		t.Errorf("first /messages query = %v, want a start at the sync position", q)
	}
	if len(r.rows()) != 2 {
		t.Errorf("rows = %q", r.rows())
	}

	// The server gives no start token for the event: also the sync position.
	r2 := newCrawlRig(t)
	ids := r2.room(dm, nil, "old", "live")
	exec(t, r2.db, "INSERT INTO inbound (event_id, room_id, sender, body, status, source) VALUES ($1, $2, $3, 'live', 'new', 'sync')", ids[1], dm, alice)
	r2.hs.OmitContextStart(true)
	r2.allow(dm)
	r2.crawl()
	if q := r2.messageRequests(); len(q) == 0 || !strings.Contains(q[0], "from=s1000000") {
		t.Errorf("without a start token the query = %v", q)
	}
}

// Before the first sync a crawl would start at the live edge and could take in a message that is
// still to become an order: it waits for the sync position.
func TestCrawler_WaitsForTheSyncPosition(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "old")
	exec(t, r.db, "UPDATE sync_state SET next_batch = NULL")
	for range 3 {
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
	}
	if s := r.state(); s.Status != "queued" || len(r.mx.calls) != 0 || len(r.messageRequests()) != 0 || len(r.rows()) != 0 {
		t.Fatalf("state = %+v, calls %v, rows %q", s, r.mx.calls, r.rows())
	}
	exec(t, r.db, "UPDATE sync_state SET next_batch = 's1000000'")
	r.crawl()
	if len(r.rows()) != 1 {
		t.Errorf("rows = %q", r.rows())
	}
}

func TestCrawler_FallsBackToSyncPositionWhenTokenFails(t *testing.T) {
	r := newCrawlRig(t)
	ids := r.room(dm, nil, "old", "live")
	exec(t, r.db, "INSERT INTO inbound (event_id, room_id, sender, body, status, source) VALUES ($1, $2, $3, 'live', 'new', 'sync')", ids[1], dm, alice)
	exec(t, r.db, "UPDATE sync_state SET next_batch = 's5'")
	r.hs.FailNext("/context/", 404, 0)
	r.allow(dm)
	r.crawl()
	if q := r.messageRequests(); len(q) == 0 || !strings.Contains(q[0], "from=s5") {
		t.Errorf("first /messages query = %v, want a start at the sync position", q)
	}
}

func TestCrawler_ContinuesPastEmptyChunk(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one", "two")
	r.hs.EmptyPageNext()
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "crawling" || len(r.rows()) != 0 {
		t.Fatalf("after an empty page: %+v, rows %q", s, r.rows())
	}
	r.crawl()
	if len(r.rows()) != 2 || r.state().Reason != "complete" {
		t.Errorf("rows = %q state = %+v", r.rows(), r.state())
	}
}

func TestCrawler_StopsAtCap(t *testing.T) {
	r := newCrawlRig(t, func(v *settings.Values) { v.Limits.History.CrawlMaxEvents = 150 })
	var bodies []string
	for i := range 300 {
		bodies = append(bodies, fmt.Sprintf("m%d", i))
	}
	r.room(dm, nil, bodies...)
	r.crawl()
	if s := r.state(); s.Status != "done" || s.Reason != "cap" || s.Events != 150 || s.Ins != 150 {
		t.Errorf("state = %+v", s)
	}
	var limits []string
	for _, q := range r.messageRequests() {
		for _, kv := range strings.Split(q, "&") {
			if strings.HasPrefix(kv, "limit=") {
				limits = append(limits, kv)
			}
		}
	}
	if !slices.Equal(limits, []string{"limit=100", "limit=50"}) {
		t.Errorf("limits = %v, want 100 then 50", limits)
	}
	var got []string
	for _, row := range r.rows() {
		got = append(got, strings.SplitN(row, "|", 2)[0])
	}
	slices.Sort(got)
	var want []string
	for i := 150; i < 300; i++ {
		want = append(want, fmt.Sprintf("m%d", i))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the newest 150 are stored, got %d bodies", len(got))
	}
}

func TestCrawler_CompleteWhenEndIsAbsent(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "only")
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "done" || s.Reason != "complete" || s.Events != 1 || s.Ins != 1 {
		t.Errorf("state = %+v", s)
	}
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "done" || s.Events != 1 {
		t.Errorf("a finished crawl moved: %+v", s)
	}
}

func TestCrawler_OnePagePerTick(t *testing.T) {
	r := newCrawlRig(t)
	var bodies []string
	for i := range 250 {
		bodies = append(bodies, fmt.Sprintf("m%d", i))
	}
	r.room(dm, nil, bodies...)
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	s := r.state()
	if s.Status != "crawling" || s.Events > 100 || s.Ins != s.Events || len(r.messageRequests()) != 1 {
		t.Errorf("state = %+v after %d requests", s, len(r.messageRequests()))
	}
}

func TestCrawler_HonoursRetryAfter(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	r.mx.set(&contract.Unavailable{RetryAfter: 120 * time.Second})
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	s := r.state()
	if s.Status != "crawling" || s.Reason != "" || s.Events != 0 || s.NotBefore == nil || !s.NotBefore.Equal(t0.Add(120*time.Second)) {
		t.Fatalf("state = %+v, want crawling, not before t0+120s", s)
	}
	r.mx.set(nil)
	r.clock.add(119 * time.Second)
	_ = r.tick()
	if got := len(r.mx.calls); got != 1 {
		t.Errorf("a deferred crawl was tried early: %d calls", got)
	}
	r.clock.add(time.Second)
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "done" || s.Reason != "complete" || s.Ins != 1 {
		t.Errorf("state = %+v", s)
	}
}

func TestCrawler_RetryAfterIsCappedAndHasADefault(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"cap", &contract.Unavailable{RetryAfter: time.Hour}, 600 * time.Second},
		{"default", &contract.Unavailable{}, 60 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newCrawlRig(t)
			r.room(dm, nil, "one")
			r.mx.set(c.err)
			if err := r.tick(); err != nil {
				t.Fatal(err)
			}
			if s := r.state(); s.NotBefore == nil || !s.NotBefore.Equal(t0.Add(c.want)) {
				t.Errorf("not_before = %v, want t0+%s", s.NotBefore, c.want)
			}
		})
	}
}

func TestCrawler_AppliesRoomPolicy(t *testing.T) {
	r := newCrawlRig(t)
	r.hs.AddRoom(dm, []fakesynapse.Event{bridgeState()}, map[string]string{bridge: "Facebook bridge", alice: "Alice", bob: "Bob"})
	r.hs.Post(dm, alice, text("private words"))
	r.hs.Post(dm, bob, map[string]any{"msgtype": "m.image", "body": "caption", "filename": "John_Smith_passport.jpg", "url": "mxc://example.com/p",
		"info": map[string]any{"mimetype": "image/jpeg", "size": 1234, "w": 30, "h": 20}})
	r.hs.SetMember(dm, bot, "join", "bot")
	exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, 'dm', 'join', 2)", dm)
	exec(t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, gen_random_uuid(), 'kagent/chat', 'agent', 1)", dm)
	if err := r.sets.PatchRoom(t.Context(), dm, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	r.allow(dm)
	if _, err := r.sets.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "facebook", Value: "1"}); err != nil {
		t.Fatal(err)
	}
	r.crawl()
	got := scalar[string](t, r.db, `SELECT string_agg(sender || '|' || COALESCE(body, '<null>') || '|' || status || '|' || COALESCE(reason, '') || '|' || COALESCE(media_kind, '') || '|' || COALESCE(media_name, '<noname>') || '|' || source, ';' ORDER BY origin_ts, id) FROM inbound`)
	want := alice + "|<null>|ignored|denied: facebook||<noname>|history;" + bob + "|caption|ignored|history|image|<noname>|history"
	if got != want {
		t.Errorf("rows = %s\nwant   = %s", got, want)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM inbound WHERE raw IS NOT NULL AND body IS NULL"); n != 0 {
		t.Error("a withheld row kept its raw event")
	}
}

// The page is stored under the settings of the moment it is stored, not of the moment the fetch
// began: a sender blocked and names hidden while Messages runs count for that page.
func TestCrawler_SettingsChangedDuringTheFetchApply(t *testing.T) {
	r := newCrawlRig(t)
	r.hs.AddRoom(dm, []fakesynapse.Event{bridgeState()}, map[string]string{bridge: "Facebook bridge", alice: "Alice", bob: "Bob"})
	r.hs.Post(dm, alice, text("private words"))
	r.hs.Post(dm, bob, map[string]any{"msgtype": "m.image", "body": "caption", "filename": "John_Smith_passport.jpg", "url": "mxc://example.com/p",
		"info": map[string]any{"mimetype": "image/jpeg", "size": 1234, "w": 30, "h": 20}})
	r.hs.SetMember(dm, bot, "join", "bot")
	exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, 'dm', 'join', 2)", dm)
	exec(t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, gen_random_uuid(), 'kagent/chat', 'agent', 1)", dm)
	r.allow(dm)
	r.mx.mu.Lock()
	r.mx.during = func() {
		if err := r.sets.PatchRoom(t.Context(), dm, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)}, nil); err != nil {
			t.Error(err)
		}
		if _, err := r.sets.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "facebook", Value: "1"}); err != nil {
			t.Error(err)
		}
	}
	r.mx.mu.Unlock()
	r.crawl()
	got := scalar[string](t, r.db, `SELECT string_agg(sender || '|' || COALESCE(body, '<null>') || '|' || status || '|' || COALESCE(reason, '') || '|' || COALESCE(media_kind, '') || '|' || COALESCE(media_name, '<noname>') || '|' || source, ';' ORDER BY origin_ts, id) FROM inbound`)
	want := alice + "|<null>|ignored|denied: facebook||<noname>|history;" + bob + "|caption|ignored|history|image|<noname>|history"
	if got != want {
		t.Errorf("rows = %s\nwant   = %s", got, want)
	}
}

func TestCrawler_RedactedEditedAndSkippedSenders(t *testing.T) {
	r := newCrawlRig(t)
	r.hs.AddRoom(dm, []fakesynapse.Event{bridgeState()}, map[string]string{bridge: "Facebook bridge", alice: "Alice"})
	gone := r.hs.Post(dm, alice, text("regretted"))
	r.hs.Redact(dm, gone, alice)
	typo := r.hs.Post(dm, alice, text("typo"))
	r.hs.Edit(dm, alice, typo, "fixed")
	r.hs.Post(dm, bot, text("own message"))
	r.hs.Post(dm, selfFB, text("own bridge ghost"))
	r.hs.Post(dm, bridge, text("bridge notice"))
	r.hs.SetMember(dm, bot, "join", "bot")
	exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, 'dm', 'join', 2)", dm)
	exec(t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, gen_random_uuid(), 'kagent/chat', 'agent', 1)", dm)
	r.allow(dm)
	r.crawl()
	if got, want := r.rows(), []string{"<null>|ignored|redacted|history", "fixed|ignored|history|history"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM inbound WHERE redacted AND body IS NULL AND raw IS NULL"); n != 1 {
		t.Errorf("redacted rows without text = %d", n)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM inbound WHERE edited_at IS NOT NULL"); n != 1 {
		t.Errorf("edited rows = %d", n)
	}
}

func TestCrawler_BundledEditAndTruncation(t *testing.T) {
	r := newCrawlRig(t, func(v *settings.Values) { v.Limits.Turns.MaxInboundChars = 100 })
	r.room(dm, nil)
	r.allow(dm)
	exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership) VALUES ('!x:example.com', 'dm', 'join') ON CONFLICT DO NOTHING")
	raw := []byte(`{"event_id":"$e1","room_id":"` + dm + `","type":"m.room.message","sender":"` + alice + `","origin_server_ts":1700000000000,
		"content":{"msgtype":"m.text","body":"typo"},
		"unsigned":{"m.relations":{"m.replace":{"sender":"` + alice + `","origin_server_ts":1800000000000,"content":{"m.new_content":{"msgtype":"m.text","body":"bundled ` + strings.Repeat("x", 200) + `"}}}}}}`)
	room, err := store.RoomByID(t.Context(), r.db, dm)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.sets.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InTx(t.Context(), r.db, func(tx pgx.Tx) error {
		_, err := r.c.intake(t.Context(), tx, snap, room, []json.RawMessage{raw})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got := scalar[string](t, r.db, "SELECT body FROM inbound WHERE event_id = '$e1'")
	if !strings.HasPrefix(got, "bundled xxx") || !strings.HasSuffix(got, " [truncated]") || len([]rune(got)) != 100+len(" [truncated]") {
		t.Errorf("body = %q", got)
	}
	if scalar[string](t, r.db, "SELECT source FROM inbound WHERE event_id = '$e1'") != "history" {
		t.Error("not a history row")
	}
}

func TestCrawler_ForbiddenIsNotVisible(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	r.hs.FailNext("/messages", 403, 0)
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "done" || s.Reason != "not_visible" || len(r.rows()) != 0 {
		t.Errorf("state = %+v rows = %q", s, r.rows())
	}
}

func TestCrawler_OtherMatrixErrorFails(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	r.hs.FailNext("/messages", 400, 0)
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if s := r.state(); s.Status != "failed" || s.Reason != "matrix_error" {
		t.Errorf("state = %+v", s)
	}
}

func TestCrawler_UnexpectedErrorFailsAndNextRoomProceeds(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	r.room(otherDM, nil, "two")
	r.mx.set(errors.New("not a matrix error"))
	if err := r.tick(); err != nil {
		t.Fatalf("an unexpected error ended the crawler: %v", err)
	}
	r.mx.set(nil)
	for range 6 {
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]string{}
	rows, _ := r.db.Query(t.Context(), "SELECT room_id, status || '/' || COALESCE(reason, '') FROM history_crawls")
	for rows.Next() {
		var room, st string
		_ = rows.Scan(&room, &st)
		got[room] = st
	}
	rows.Close()
	if got[dm] != "failed/internal_error" || got[otherDM] != "done/complete" {
		t.Errorf("crawls = %v", got)
	}
	if strings.Contains(r.logs.String(), "not a matrix error") {
		t.Error("the text of an unexpected error is in the log")
	}
}

func TestCrawler_AuthErrorEndsTheCrawler(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	r.hs.RevokeToken()
	if err := r.tick(); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("tick = %v, want ErrMatrixAuth", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := r.c.Run(ctx); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("Run = %v, want ErrMatrixAuth", err)
	}
}

func TestCrawler_DisabledWithZero(t *testing.T) {
	r := newCrawlRig(t, func(v *settings.Values) { v.Limits.History.CrawlMaxEvents = 0 })
	r.room(dm, nil, "one")
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM history_crawls"); n != 0 || len(r.mx.calls) != 0 {
		t.Errorf("crawls = %d, calls = %v", n, r.mx.calls)
	}
}

func TestCrawler_UnstorableEventIsSkipped(t *testing.T) {
	r := newCrawlRig(t)
	r.hs.AddRoom(dm, []fakesynapse.Event{bridgeState()}, map[string]string{bridge: "Facebook bridge", alice: "Alice"})
	bad := r.hs.PostRaw(dm, alice, `{"msgtype":"m.text","body":"x","extra":"\ud800"}`)
	r.hs.Post(dm, alice, text("NUL \x00 inside"))
	r.hs.Post(dm, alice, text("next"))
	r.hs.SetMember(dm, bot, "join", "bot")
	exec(t, r.db, "INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, 'dm', 'join', 2)", dm)
	exec(t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, gen_random_uuid(), 'kagent/chat', 'agent', 1)", dm)
	r.allow(dm)
	r.crawl()
	if got, want := r.rows(), []string{"NUL � inside|ignored|history|history", "next|ignored|history|history"}; !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if r.c.Skipped() != 1 {
		t.Errorf("skipped = %d, want 1", r.c.Skipped())
	}
	if l := r.logs.String(); !strings.Contains(l, bad) || strings.Contains(l, "ud800") {
		t.Errorf("log = %s", l)
	}
	if s := r.state(); s.Status != "done" || s.Reason != "complete" {
		t.Errorf("the crawl did not finish: %+v", s)
	}
}

func TestCrawler_LogsCarryNoContent(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "CANARY-crawl-body")
	r.allow(dm)
	r.crawl()
	l := r.logs.String()
	if strings.Contains(l, "CANARY-crawl-body") || strings.Contains(l, botToken) || !strings.Contains(l, dm) {
		t.Errorf("log = %s", l)
	}
}

func TestCrawler_ReleasedBindingIsNotCrawled(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	exec(t, r.db, "UPDATE bindings SET released_at = now(), release_reason = 'x'")
	if err := r.tick(); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM history_crawls"); n != 0 {
		t.Errorf("a room without a binding was queued: %d", n)
	}
}

// A failure of the database passes; it puts the crawl off and never ends it.
func TestCrawler_DatabaseErrorDefersTheCrawl(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	exec(t, r.db, "ALTER TABLE rooms RENAME TO rooms_away")
	if err := r.tick(); err != nil {
		t.Fatalf("a database error ended the crawler: %v", err)
	}
	s := r.state()
	if s.Status == "failed" || s.Status == "done" || s.NotBefore == nil || !s.NotBefore.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("state = %+v, want put off by 60 s", s)
	}
	exec(t, r.db, "ALTER TABLE rooms_away RENAME TO rooms")
	r.clock.add(59 * time.Second)
	_ = r.tick()
	if r.state().Events != 0 {
		t.Error("a put-off crawl ran early")
	}
	r.clock.add(time.Second)
	r.crawl()
	if s := r.state(); s.Status != "done" || s.Reason != "complete" || s.Ins != 1 {
		t.Errorf("state = %+v", s)
	}
}

// The same database failure on every try makes the pause grow, 60 s doubling up to an hour, and
// no state ends the crawl; one success starts again at 60 s.
func TestCrawler_DatabaseErrorPauseGrows(t *testing.T) {
	r := newCrawlRig(t)
	r.room(dm, nil, "one")
	exec(t, r.db, "ALTER TABLE rooms RENAME TO rooms_away")
	var got []time.Duration
	for range 9 {
		at := r.clock.now()
		if err := r.tick(); err != nil {
			t.Fatal(err)
		}
		s := r.state()
		if s.Status == "failed" || s.Status == "done" || s.NotBefore == nil {
			t.Fatalf("state = %+v", s)
		}
		got = append(got, s.NotBefore.Sub(at))
		r.clock.add(s.NotBefore.Sub(at))
	}
	want := []time.Duration{60, 120, 240, 480, 960, 1920, 3600, 3600, 3600}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("pauses = %v, want %v seconds", got, want)
		}
	}
	if n := strings.Count(r.logs.String(), "history crawl deferred"); n != 9 || !strings.Contains(r.logs.String(), "sqlstate=42P01") {
		t.Errorf("%d log lines, log:\n%s", n, r.logs.String())
	}
	exec(t, r.db, "ALTER TABLE rooms_away RENAME TO rooms")
	r.crawl()
	if s := r.state(); s.Status != "done" || s.Reason != "complete" {
		t.Errorf("state = %+v", s)
	}
}
