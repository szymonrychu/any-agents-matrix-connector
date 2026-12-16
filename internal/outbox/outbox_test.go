package outbox_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/outbox"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot   = "@bot:example.com"
	alice = "@alice:example.com"
	roomA = "!a:example.com"
	roomB = "!b:example.com"
)

type policy struct {
	mu   sync.Mutex
	deny map[string]string // room to reason
	asks []string
}

func (p *policy) AgentMaySend(_ context.Context, _ store.DB, _ *settings.Snapshot, roomID string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asks = append(p.asks, roomID)
	return p.deny[roomID], nil
}

type metrics struct {
	mu      sync.Mutex
	results []string
}

func (m *metrics) Sent(result string) {
	m.mu.Lock()
	m.results = append(m.results, result)
	m.mu.Unlock()
}

// spy is the matrix client with a look at the database at the moment of each post.
type spy struct {
	contract.Matrix
	db     *pgxpool.Pool
	onSend func(txn string, tried bool)
}

func (s *spy) Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (string, error) {
	if s.onSend != nil {
		var tried bool
		_ = s.db.QueryRow(ctx, "SELECT first_try_at IS NOT NULL AND status = 'pending' AND event_id IS NULL FROM outbound WHERE txn_id = $1", txnID).Scan(&tried)
		s.onSend(txnID, tried)
	}
	return s.Matrix.Send(ctx, roomID, eventType, txnID, content)
}

type rig struct {
	t   *testing.T
	f   *fakesynapse.Server
	db  *pgxpool.Pool
	pol *policy
	cfg *settings.Tables
	met *metrics
	m   *spy
	ob  *outbox.Outbox
	w   contract.Wake
}

func newRig(t *testing.T, rooms ...string) *rig {
	t.Helper()
	f := fakesynapse.New(t)
	for _, r := range rooms {
		f.AddRoom(r, nil, map[string]string{bot: "Bot", alice: "Alice"})
	}
	c, err := matrix.New(config.Matrix{
		Identity: config.Identity{UserID: f.UserID}, HomeserverURL: f.URL, AccessToken: config.Secret(f.Token),
		DeviceID: f.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.SetBackoff(time.Millisecond)
	db := storetest.New(t)
	r := &rig{t: t, f: f, db: db, cfg: settingstest.Tables(t, db, settings.DefaultValues()), pol: &policy{deny: map[string]string{}}, met: &metrics{}, m: &spy{Matrix: c, db: db}, w: contract.NewWake()}
	r.ob = mustNew(t, db, r.cfg, r.m, r.pol, r.w, r.met, bot)
	return r
}

func mustNew(t *testing.T, db *pgxpool.Pool, src settings.Source, m contract.Matrix, sp contract.SendPolicy, w contract.Wake, sm contract.SendMetrics, user string) *outbox.Outbox {
	t.Helper()
	ob, err := outbox.New(db, m, src, sp, w, sm, user)
	if err != nil {
		t.Fatal(err)
	}
	return ob
}

// anonymize turns the anonymized names on for the room.
func (r *rig) anonymize(room string) {
	r.t.Helper()
	if err := r.cfg.PatchRoom(r.t.Context(), room, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)}, nil); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) once() {
	r.t.Helper()
	if err := r.ob.Once(r.t.Context()); err != nil {
		r.t.Fatalf("Once: %v", err)
	}
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(r.t.Context(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) tx(f func(pgx.Tx) error) {
	r.t.Helper()
	if err := store.InTx(r.t.Context(), r.db, f); err != nil {
		r.t.Fatal(err)
	}
}

// send stores an agent send with its rows.
func (r *rig) send(room string, text string, files ...store.SendFile) int64 {
	r.t.Helper()
	var id int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(r.t.Context(), tx, store.NewSend{SessionID: uuid.New(), Agent: "ns/a", Kind: "message", RoomID: room, Text: &text})
		if err != nil {
			return err
		}
		_, err = store.AddOutbound(r.t.Context(), tx, store.NewOutbound{RoomID: room, Kind: "agent", SendID: id, Chunks: chunksOf(text), Files: files})
		return err
	})
	return id
}

func chunksOf(text string) []string {
	if text == "" {
		return nil
	}
	return []string{text}
}

func (r *rig) addRows(o store.NewOutbound) {
	r.t.Helper()
	r.tx(func(tx pgx.Tx) error { _, err := store.AddOutbound(r.t.Context(), tx, o); return err })
}

type row struct {
	TxnID, Status string
	EventID       *string
	Reason        *string
	FirstTry      bool
}

func (r *rig) rows() []row {
	r.t.Helper()
	q, err := r.db.Query(r.t.Context(), "SELECT txn_id, status, event_id, reason, first_try_at IS NOT NULL FROM outbound ORDER BY id")
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(q, func(rw pgx.CollectableRow) (row, error) {
		var x row
		return x, rw.Scan(&x.TxnID, &x.Status, &x.EventID, &x.Reason, &x.FirstTry)
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) bodies(room string) []string {
	var out []string
	for _, s := range r.f.Sent(room) {
		b, _ := s.Content["body"].(string)
		out = append(out, b)
	}
	return out
}

func (r *rig) sendStatus(id int64) (status string, reason *string, event *string) {
	r.t.Helper()
	if err := r.db.QueryRow(r.t.Context(), "SELECT status, reason, event_id FROM sends WHERE id = $1", id).Scan(&status, &reason, &event); err != nil {
		r.t.Fatal(err)
	}
	return
}

func TestOutbox_PostsRowsOnceInOrder(t *testing.T) {
	r := newRig(t, roomA)
	relation := json.RawMessage(`{"m.in_reply_to": {"event_id": "$quoted"}}`)
	var id int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: uuid.New(), Agent: "ns/a", Kind: "message", RoomID: roomA})
		if err != nil {
			return err
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomA, Kind: "agent", SendID: id, Chunks: []string{"one", "two"}, RelatesTo: relation})
		return err
	})
	r.once()
	r.once()
	sent := r.f.Sent(roomA)
	if len(sent) != 2 || sent[0].TxnID != fmt.Sprintf("kmc-s%d-0", id) || sent[1].TxnID != fmt.Sprintf("kmc-s%d-1", id) {
		t.Fatalf("sent = %+v", sent)
	}
	want := map[string]any{"msgtype": "m.text", "body": "one", "m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": "$quoted"}}}
	if fmt.Sprint(sent[0].Content) != fmt.Sprint(want) {
		t.Errorf("first content = %v", sent[0].Content)
	}
	if fmt.Sprint(sent[1].Content) != fmt.Sprint(map[string]any{"msgtype": "m.text", "body": "two"}) {
		t.Errorf("second content = %v (the reply is on the first row only)", sent[1].Content)
	}
	status, _, event := r.sendStatus(id)
	if status != "sent" || event == nil || *event != sent[0].EventID {
		t.Errorf("send = %s %v, want sent with the first event", status, event)
	}
	if got := r.met.results; !slices.Equal(got, []string{"sent", "sent"}) {
		t.Errorf("metrics = %v", got)
	}
}

func TestOutbox_ReactionContentIsItsRelation(t *testing.T) {
	r := newRig(t, roomA)
	var id int64
	relation := json.RawMessage(`{"rel_type": "m.annotation", "event_id": "$target", "key": "k"}`)
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: uuid.New(), Agent: "ns/a", Kind: "reaction", RoomID: roomA, Key: new("k")})
		if err != nil {
			return err
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomA, Kind: "reaction", EventType: "m.reaction", SendID: id, Chunks: []string{"k"}, RelatesTo: relation})
		return err
	})
	r.once()
	sent := r.f.Sent(roomA)
	if len(sent) != 1 || sent[0].EventType != "m.reaction" {
		t.Fatalf("sent = %+v", sent)
	}
	want := map[string]any{"m.relates_to": map[string]any{"rel_type": "m.annotation", "event_id": "$target", "key": "k"}}
	if fmt.Sprint(sent[0].Content) != fmt.Sprint(want) {
		t.Errorf("content = %v", sent[0].Content)
	}
}

func TestOutbox_FirstTryIsWrittenBeforeThePost(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "hello")
	var tried []bool
	r.m.onSend = func(_ string, ok bool) { tried = append(tried, ok) }
	r.once()
	if !slices.Equal(tried, []bool{true}) {
		t.Errorf("first_try_at set at the time of the post: %v", tried)
	}
}

func TestOutbox_RowsOfOneRoomKeepTheirOrder(t *testing.T) {
	r := newRig(t, roomA, roomB)
	r.send(roomA, "a1")
	r.send(roomA, "a2")
	r.send(roomB, "b1")
	for range 5 { // the client retries 4 times
		r.f.FailNext("/rooms/"+roomA+"/send/", 503, 0)
	}
	r.once()
	if got := r.bodies(roomA); len(got) != 0 {
		t.Errorf("room A got %v while its first row could not be posted", got)
	}
	if got := r.bodies(roomB); !slices.Equal(got, []string{"b1"}) {
		t.Errorf("room B got %v: it must not wait for room A", got)
	}
	if rows := r.rows(); rows[0].Status != "pending" || !rows[0].FirstTry {
		t.Errorf("row 1 = %+v, want pending and tried", rows[0])
	}
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"a1", "a2"}) {
		t.Errorf("room A got %v", got)
	}
}

func TestOutbox_LostAnswer(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "once")
	r.f.DropNextResponse("/rooms/" + roomA + "/send/")
	r.once()
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"once"}) {
		t.Errorf("events = %v, want one", got)
	}
	if rows := r.rows(); rows[0].Status != "sent" || rows[0].EventID == nil {
		t.Errorf("row = %+v", rows[0])
	}
}

func TestOutbox_RestartPostsOnce(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "once")
	restore := crash.Set(func(name string) {
		if name == "after-outbox-post" {
			panic("crash")
		}
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the crash point did not fire")
			}
		}()
		_ = r.ob.Once(t.Context())
	}()
	restore()
	if rows := r.rows(); rows[0].Status != "pending" || !rows[0].FirstTry {
		t.Fatalf("row after the crash = %+v", rows[0])
	}
	// A new process posts the same row again, with the same transaction id.
	r.ob = mustNew(t, r.db, r.cfg, r.m, r.pol, r.w, r.met, bot)
	r.once()
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"once"}) {
		t.Errorf("events = %v", got)
	}
	if rows := r.rows(); rows[0].Status != "sent" {
		t.Errorf("row = %+v", rows[0])
	}
}

// ago is a Matrix timestamp (milliseconds) the given time before now.
func ago(d time.Duration) int64 { return time.Now().Add(-d).UnixMilli() }

func (r *rig) postAt(room, sender, body string, at int64) string {
	return r.f.PostType(room, sender, "m.room.message", map[string]any{"msgtype": "m.text", "body": body}, at)
}

func TestOutbox_OlderThan24h(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "the old one")
	// The post went through, but the answer was lost, and the homeserver has forgotten the txn id.
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	posted := r.postAt(roomA, bot, "the old one", ago(25*time.Hour-time.Minute))
	r.f.ForgetTxn()
	r.once()
	if got := r.f.Sent(roomA); len(got) != 0 {
		t.Fatalf("posted again: %+v", got)
	}
	rows := r.rows()
	if rows[0].Status != "sent" || rows[0].EventID == nil || *rows[0].EventID != posted {
		t.Errorf("row = %+v, want sent as %s", rows[0], posted)
	}
}

func TestOutbox_OlderThan24h_FoundBehindManyNewerMessages(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "the old one")
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	posted := r.postAt(roomA, bot, "the old one", ago(25*time.Hour-time.Minute))
	for i := range 200 {
		r.postAt(roomA, alice, fmt.Sprintf("chatter %d", i), ago(time.Hour))
	}
	r.f.ForgetTxn()
	r.once()
	if got := r.f.Sent(roomA); len(got) != 0 {
		t.Fatalf("posted again: %+v", got)
	}
	if rows := r.rows(); rows[0].Status != "sent" || rows[0].EventID == nil || *rows[0].EventID != posted {
		t.Errorf("row = %+v, want sent as %s", rows[0], posted)
	}
}

func TestOutbox_OlderThan24h_AnIdenticalOlderPostDoesNotCount(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "same text")
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	// The bot said the same thing a day before the first try: not the post of this row.
	r.postAt(roomA, bot, "same text", ago(60*time.Hour))
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"same text"}) {
		t.Errorf("posted = %v: the row was not posted", got)
	}
}

// clock is a clock a test moves.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (r *rig) clock() *clock {
	c := &clock{t: time.Now()}
	r.ob.SetClock(c.now)
	return c
}

func TestOutbox_NewRefusesAnEmptyUserID(t *testing.T) {
	if _, err := outbox.New(nil, nil, nil, nil, nil, nil, ""); err == nil {
		t.Error("an empty user id was taken")
	}
}

func TestOutbox_OlderThan24h_SearchWorksAtTheThirdTry(t *testing.T) {
	r := newRig(t, roomA)
	c := r.clock()
	r.send(roomA, "the old one")
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	posted := r.postAt(roomA, bot, "the old one", ago(25*time.Hour-time.Minute))
	r.f.ForgetTxn()
	r.f.FailNext("/messages", 400, 0) // a rejection is not retried by the client
	r.once()
	r.once() // inside the pause: no call
	c.add(31 * time.Second)
	r.f.FailNext("/messages", 400, 0)
	r.once()
	if rows := r.rows(); rows[0].Status != "pending" || len(r.f.Sent(roomA)) != 0 {
		t.Fatalf("row = %+v", rows[0])
	}
	c.add(61 * time.Second)
	r.once()
	if rows := r.rows(); rows[0].Status != "sent" || rows[0].EventID == nil || *rows[0].EventID != posted || len(r.f.Sent(roomA)) != 0 {
		t.Errorf("row = %+v, want sent as %s", rows[0], posted)
	}
	if r.ob.Unclear() != 0 {
		t.Error("unclear counted")
	}
}

func TestOutbox_OlderThan24h_SearchFailsForGoodEndsAsUnclear(t *testing.T) {
	r := newRig(t, roomA, roomB)
	c := r.clock()
	r.send(roomA, "the old one")
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	r.send(roomB, "another room")
	r.send(roomA, "the next one")
	r.f.ForgetTxn()
	for range 40 {
		r.f.FailNext("/messages", 400, 0)
	}
	r.once()
	// The other room is not held up, the later row of this room waits.
	if got := r.bodies(roomB); !slices.Equal(got, []string{"another room"}) {
		t.Errorf("other room = %v", got)
	}
	if got := r.bodies(roomA); len(got) != 0 {
		t.Errorf("room A = %v", got)
	}
	for range 20 {
		c.add(11 * time.Minute)
		r.once()
	}
	rows := r.rows()
	if rows[0].Status != "failed" || rows[0].Reason == nil || *rows[0].Reason != "unclear" {
		t.Fatalf("row = %+v", rows[0])
	}
	if got := r.bodies(roomA); !slices.Equal(got, []string{"the next one"}) {
		t.Errorf("room A = %v: the old row must not be posted, the next one must", got)
	}
	if r.ob.Unclear() != 1 {
		t.Errorf("unclear = %d", r.ob.Unclear())
	}
}

func TestOutbox_OlderThan24h_NotFoundIsPostedAndTakenEventsAreNot(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "same text")
	r.send(roomA, "same text two")
	r.exec("UPDATE outbound SET first_try_at = now() - interval '25 hours'")
	// An identical message of a person, and one of the bot that another row owns already.
	r.postAt(roomA, alice, "same text", ago(time.Hour))
	owned := r.postAt(roomA, bot, "same text two", ago(time.Hour))
	r.exec("INSERT INTO outbound (room_id, kind, body, txn_id, status, event_id) VALUES ($1, 'error', 'same text two', 'kmc-r1-error-0', 'sent', $2)", roomA, owned)
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"same text", "same text two"}) {
		t.Errorf("posted = %v: neither is the lost post", got)
	}
}

func TestOutbox_PausedRoomStillGetsAnAcceptedAnswer(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "the last word")
	r.pol.deny[roomA] = "room_paused"
	r.once()
	if got := r.bodies(roomA); !slices.Equal(got, []string{"the last word"}) {
		t.Errorf("posted = %v", got)
	}
	r.pol.deny[roomA] = "denied: room"
	r.send(roomA, "second")
	r.once()
	if got := r.bodies(roomA); len(got) != 1 {
		t.Errorf("a deny rule did not refuse: %v", got)
	}
}

func TestOutbox_NamesHiddenWhileTheRowWaited(t *testing.T) {
	r := newRig(t, roomA)
	text := "ask the " + anonymize.Pseudonym(alice, false) + " about it"
	id := r.send(roomA, text)
	r.anonymize(roomA)
	r.once()
	if got := r.f.Sent(roomA); len(got) != 0 {
		t.Fatalf("posted: %+v", got)
	}
	status, reason, _ := r.sendStatus(id)
	if status != "refused" || reason == nil || *reason != anonymize.Refusal {
		t.Errorf("send = %s %v", status, reason)
	}
}

func TestOutbox_RefusedByNewDenyRule(t *testing.T) {
	r := newRig(t, roomA)
	session := uuid.New()
	var id int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: session, Agent: "ns/a", Kind: "message", RoomID: roomA, Text: new("a")})
		if err != nil {
			return err
		}
		if _, err = store.BindForSend(t.Context(), tx, roomA, session, "ns/a", id); err != nil {
			return err
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomA, Kind: "agent", SendID: id, Chunks: []string{"a", "b"}})
		return err
	})
	r.pol.deny[roomA] = "denied: room" // added after the send was queued
	r.once()
	if got := r.f.Sent(roomA); len(got) != 0 {
		t.Fatalf("posted into a denied room: %+v", got)
	}
	for _, x := range r.rows() {
		if x.Status != "failed" || x.Reason == nil || *x.Reason != "denied: room" {
			t.Errorf("row = %+v", x)
		}
	}
	status, reason, _ := r.sendStatus(id)
	if status != "refused" || reason == nil || *reason != "denied: room" {
		t.Errorf("send = %s %v", status, reason)
	}
	if b, err := store.ActiveBindingForRoom(t.Context(), r.db, roomA); err != nil || b != nil {
		t.Errorf("the binding of the refused send stays: %+v %v", b, err)
	}
	if got := r.met.results; !slices.Equal(got, []string{"refused"}) {
		t.Errorf("metrics = %v", got)
	}
}

func TestOutbox_AcceptEventHasEmptyContent(t *testing.T) {
	r := newRig(t, roomA)
	r.addRows(store.NewOutbound{RoomID: roomA, Kind: "notice", EventType: outbox.AcceptEvent, RequestID: 4, Chunks: []string{"accept"}})
	r.once()
	sent := r.f.Sent(roomA)
	if len(sent) != 1 || sent[0].EventType != "com.beeper.accept_message_request" || sent[0].TxnID != "kmc-d4-0" || len(sent[0].Content) != 0 {
		t.Errorf("sent = %+v", sent)
	}
}

func TestOutbox_UnknownEventType(t *testing.T) {
	r := newRig(t, roomA)
	r.addRows(store.NewOutbound{RoomID: roomA, Kind: "notice", EventType: "m.room.topic", RequestID: 5, Chunks: []string{"topic"}})
	r.addRows(store.NewOutbound{RoomID: roomA, Kind: "notice", EventType: "m.room.redaction", RequestID: 6, Chunks: []string{"x"}})
	r.once()
	if got := r.f.Sent(roomA); len(got) != 0 {
		t.Errorf("sent = %+v", got)
	}
	for _, x := range r.rows() {
		if x.Status != "failed" || x.Reason == nil || *x.Reason != "unknown_event_type" || x.FirstTry {
			t.Errorf("row = %+v", x)
		}
	}
}

func TestOutbox_NoticeSkipsSendPolicy(t *testing.T) {
	r := newRig(t, roomA) // the room has no allow rule: the policy refuses agents there
	r.pol.deny[roomA] = "not_allowed"
	r.addRows(store.NewOutbound{RoomID: roomA, Kind: "notice", EventType: outbox.AcceptEvent, RequestID: 1, Chunks: []string{"accept"}})
	r.send(roomA, "an agent speaks")
	r.once()
	sent := r.f.Sent(roomA)
	if len(sent) != 1 || sent[0].EventType != outbox.AcceptEvent {
		t.Fatalf("sent = %+v: the accept event goes out, the agent's message does not", sent)
	}
	rows := r.rows()
	if rows[0].Status != "sent" || rows[1].Status != "failed" {
		t.Errorf("rows = %+v", rows)
	}
	for _, kind := range []string{"error", "question"} {
		r.addRows(store.NewOutbound{RoomID: roomA, Kind: kind, RunID: 3, QuestionID: map[string]int64{"question": 8}[kind], Chunks: []string{kind}})
	}
	r.once()
	if got := r.f.Sent(roomA); len(got) != 1 {
		t.Errorf("an error or a question of a run went into a refused room: %+v", got)
	}
}

func TestOutbox_RejectionsFailOnlyTheirRow(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "refused")
	r.send(roomA, "fine")
	r.f.FailNext("/rooms/"+roomA+"/send/", 403, 0)
	r.once()
	rows := r.rows()
	if rows[0].Status != "failed" || *rows[0].Reason != "forbidden" || rows[1].Status != "sent" {
		t.Errorf("rows = %+v", rows)
	}
	if got := r.bodies(roomA); !slices.Equal(got, []string{"fine"}) {
		t.Errorf("posted = %v", got)
	}
}

func TestOutbox_SettlesSends(t *testing.T) {
	r := newRig(t, roomA, roomB)
	okSend := r.send(roomA, "fine")
	badSend := r.send(roomB, "refused")
	r.f.FailNext("/rooms/"+roomB+"/send/", 403, 0)
	r.once()
	if status, _, event := r.sendStatus(okSend); status != "sent" || event == nil {
		t.Errorf("good send = %s %v", status, event)
	}
	if status, reason, _ := r.sendStatus(badSend); status != "failed" || reason == nil || *reason != "forbidden" {
		t.Errorf("bad send = %s %v", status, reason)
	}
}

func TestOutbox_FailedInitiationReleasesItsBindingUnlessALaterSendArrived(t *testing.T) {
	r := newRig(t, roomA, roomB)
	session := uuid.New()
	initiate := func(room, text string) int64 {
		var id int64
		r.tx(func(tx pgx.Tx) error {
			var err error
			id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: session, Agent: "ns/a", Kind: "message", RoomID: room, Text: &text})
			if err != nil {
				return err
			}
			if refused, err := store.BindForSend(t.Context(), tx, room, session, "ns/a", id); err != nil || refused != "" {
				return fmt.Errorf("bind: %q %v", refused, err)
			}
			_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: room, Kind: "agent", SendID: id, Chunks: []string{text}})
			return err
		})
		return id
	}
	initiate(roomA, "never arrives")
	r.f.FailNext("/rooms/"+roomA+"/send/", 403, 0)
	r.once()
	if b, _ := store.ActiveBindingForRoom(t.Context(), r.db, roomA); b != nil {
		t.Errorf("binding of a send that never arrived: %+v", b)
	}
	// Another room: the initiating send fails, but a later send of the session arrives there. The
	// person may already have a message to answer, so the binding stays.
	failing := initiate(roomB, "fails")
	var later int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		later, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: session, Agent: "ns/a", Kind: "message", RoomID: roomB, Text: new("arrives")})
		if err != nil {
			return err
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomB, Kind: "agent", SendID: later, Chunks: []string{"arrives"}})
		return err
	})
	r.f.FailNext("/rooms/"+roomB+"/send/", 403, 0)
	r.once()
	if status, _, _ := r.sendStatus(failing); status != "failed" {
		t.Errorf("failing send = %s", status)
	}
	if status, _, _ := r.sendStatus(later); status != "sent" {
		t.Errorf("later send = %s", status)
	}
	if b, _ := store.ActiveBindingForRoom(t.Context(), r.db, roomB); b == nil {
		t.Error("the binding went with the failed send, although a later send arrived")
	}
}

func TestOutbox_FilesUploadOnceAndDropTheirBytes(t *testing.T) {
	r := newRig(t, roomA)
	text := "caption"
	var id int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: uuid.New(), Agent: "ns/a", Kind: "message", RoomID: roomA, Text: &text})
		if err != nil {
			return err
		}
		w, h := 3, 2
		for n, f := range []struct{ name, mime, msgtype string }{{"pic.png", "image/png", "m.image"}, {"notes.txt", "text/plain", "m.file"}} {
			if _, err = tx.Exec(t.Context(), `INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256, w, h, data)
				VALUES ($1, $2, gen_random_uuid(), $3, $4, $5, 4, 'x', $6, $7, '\x01020304')`, id, n, f.name, f.mime, f.msgtype, map[bool]*int{true: &w}[n == 0], map[bool]*int{true: &h}[n == 0]); err != nil {
				return err
			}
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomA, Kind: "agent", SendID: id, Chunks: []string{text},
			Files: []store.SendFile{{Position: 0, Name: "pic.png"}, {Position: 1, Name: "notes.txt"}}})
		return err
	})
	// The first file's post fails for now: its upload must not be repeated by the next pass.
	for range 5 {
		r.f.FailNext("/send/m.room.message/kmc-s"+fmt.Sprint(id)+"-1", 503, 0)
	}
	r.once()
	r.once()
	sent := r.f.Sent(roomA)
	if len(sent) != 3 {
		t.Fatalf("sent = %+v", sent)
	}
	img := sent[1].Content
	info, _ := img["info"].(map[string]any)
	if img["msgtype"] != "m.image" || img["body"] != "pic.png" || img["filename"] != "pic.png" || info["mimetype"] != "image/png" || info["w"] != 3.0 || info["h"] != 2.0 || img["url"] == "" {
		t.Errorf("image content = %v", img)
	}
	file := sent[2].Content
	if _, has := file["info"].(map[string]any)["w"]; has || file["msgtype"] != "m.file" {
		t.Errorf("file content = %v", file)
	}
	if n := len(r.f.Uploads()); n != 2 {
		t.Errorf("uploads = %d, want 2 (one per file)", n)
	}
	var kept int
	if err := r.db.QueryRow(t.Context(), "SELECT count(*) FROM send_files WHERE data IS NOT NULL").Scan(&kept); err != nil || kept != 0 {
		t.Errorf("bytes kept after the send settled: %d %v", kept, err)
	}
	if status, _, _ := r.sendStatus(id); status != "sent" {
		t.Errorf("send = %s", status)
	}
}

func TestOutbox_FileWithoutBytesFails(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "", store.SendFile{Position: 0, Name: "gone.txt"})
	r.once()
	if rows := r.rows(); rows[0].Status != "failed" || *rows[0].Reason != "file_unavailable" {
		t.Errorf("row = %+v", rows[0])
	}
}

func TestOutbox_RunPostsWhenWokenAndStopsWithItsContext(t *testing.T) {
	r := newRig(t, roomA)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.ob.Run(ctx) }()
	r.send(roomA, "woken")
	r.w.Ring()
	deadline := time.Now().Add(5 * time.Second)
	for len(r.f.Sent(roomA)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := r.bodies(roomA); !slices.Equal(got, []string{"woken"}) {
		t.Errorf("posted = %v", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestOutbox_RefusedTokenEndsRun(t *testing.T) {
	r := newRig(t, roomA)
	r.send(roomA, "x")
	r.f.RevokeToken()
	if err := r.ob.Run(t.Context()); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("Run = %v", err)
	}
	if rows := r.rows(); rows[0].Status != "pending" {
		t.Errorf("row = %+v", rows[0])
	}
}

func TestOutbox_HiddenNameInAFileNameIsRefusedBeforeTheUpload(t *testing.T) {
	r := newRig(t, roomA)
	name := anonymize.Pseudonym(alice, false) + ".txt"
	var id int64
	r.tx(func(tx pgx.Tx) error {
		var err error
		id, err = store.InsertSend(t.Context(), tx, store.NewSend{SessionID: uuid.New(), Agent: "ns/a", Kind: "message", RoomID: roomA})
		if err != nil {
			return err
		}
		if _, err = tx.Exec(t.Context(), `INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256, data)
			VALUES ($1, 0, gen_random_uuid(), $2, 'text/plain', 'm.file', 4, 'x', '\x01020304')`, id, name); err != nil {
			return err
		}
		_, err = store.AddOutbound(t.Context(), tx, store.NewOutbound{RoomID: roomA, Kind: "agent", SendID: id, Files: []store.SendFile{{Position: 0, Name: name}}})
		return err
	})
	r.anonymize(roomA)
	r.once()
	if got := r.f.Uploads(); len(got) != 0 {
		t.Errorf("uploaded before the check: %d", len(got))
	}
	if status, reason, _ := r.sendStatus(id); status != "refused" || reason == nil || *reason != anonymize.Refusal {
		t.Errorf("send = %s %v", status, reason)
	}
}
