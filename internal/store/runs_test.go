package store_test

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const roomB = "!b:example.com"

// mustValue fails the test on an error and returns the value.
func mustValue[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func createRun(t *testing.T, db store.DB, roomID, kind string, session *uuid.UUID) store.Run {
	t.Helper()
	return mustValue[store.Run](t)(store.CreateRun(t.Context(), db, store.NewRun{RoomID: roomID, Agent: "agents/chat", Kind: kind, SessionID: session, At: t0}))
}

func finishRun(t *testing.T, db store.DB, id int64, status, reason string) bool {
	t.Helper()
	return mustValue[bool](t)(store.FinishRun(t.Context(), db, id, status, reason, t0.Add(time.Minute)))
}

func runOf(t *testing.T, db store.DB, id int64) store.Run {
	t.Helper()
	rows, err := db.Query(t.Context(), "SELECT * FROM runs WHERE id = $1", id)
	if err != nil {
		t.Fatal(err)
	}
	return mustValue[store.Run](t)(pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[store.Run]))
}

// queued stores new messages of a room, one per event id.
func queued(t *testing.T, db store.DB, roomID string, eventIDs ...string) {
	t.Helper()
	for _, id := range eventIDs {
		m := msg(id)
		m.RoomID = roomID
		put(t, db, store.NewInbound{Message: m})
	}
}

func events(rows []store.Inbound) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.EventID
	}
	return out
}

// Port of test_create_run.
func TestCreateRun(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	first := createRun(t, db, room, "first", nil)
	if first.Status != "starting" || first.Kind != "first" || first.Agent != "agents/chat" || first.SessionID != nil ||
		first.TaskID != nil || !first.StartedAt.Equal(t0) || first.RequestID == uuid.Nil || first.MessageID == uuid.Nil || first.RequestID == first.MessageID {
		t.Errorf("first run = %+v", first)
	}
	session := uuid.New()
	follow := createRun(t, db, roomB, "follow", &session)
	if follow.Kind != "follow" || follow.SessionID == nil || *follow.SessionID != session {
		t.Errorf("follow run = %+v", follow)
	}
	open := mustValue[[]store.Run](t)(store.OpenRuns(ctx, db))
	if len(open) != 2 || open[0].ID != first.ID || open[1].ID != follow.ID {
		t.Errorf("open runs = %+v", open)
	}
	if _, err := store.CreateRun(ctx, db, store.NewRun{RoomID: "!c:example.com", Agent: "a/b", Kind: "other", At: t0}); err == nil {
		t.Error("an unknown kind was stored")
	}
	if _, err := store.CreateRun(ctx, db, store.NewRun{RoomID: room, Agent: "a/b", Kind: "follow", At: t0}); err == nil {
		t.Error("a second open run of the room was stored")
	}
}

// Port of test_run_store_protocol_and_guards: each step is stored once, in its order, and nothing
// changes a run that has ended.
func TestRun_StepsAndGuards(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	run := createRun(t, db, room, "first", nil)
	session := uuid.New()
	step := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	step(store.SetRunPrompt(ctx, db, run.ID, "the prompt"))
	step(store.SetRunSession(ctx, db, run.ID, session))
	step(store.SetRunWaiting(ctx, db, run.ID, t0)) // not running yet: no effect
	if r := runOf(t, db, run.ID); r.Status != "starting" || *r.Prompt != "the prompt" || *r.SessionID != session || r.WaitingSince != nil {
		t.Fatalf("run = %+v", r)
	}
	step(store.SetRunAccepted(ctx, db, run.ID, "task-1", t0, t0.Add(30*time.Minute)))
	step(store.SetRunAccepted(ctx, db, run.ID, "task-2", t0, t0)) // accepted already: no effect
	if r := runOf(t, db, run.ID); r.Status != "running" || *r.TaskID != "task-1" || !r.AcceptedAt.Equal(t0) || !r.DeadlineAt.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("run = %+v", r)
	}
	step(store.SetRunReceiptSent(ctx, db, run.ID))
	// The time a question waits does not count.
	step(store.SetRunWaiting(ctx, db, run.ID, t0.Add(10*time.Minute)))
	if r := runOf(t, db, run.ID); r.Status != "waiting" || !r.WaitingSince.Equal(t0.Add(10*time.Minute)) || !r.ReceiptSent {
		t.Fatalf("run = %+v", r)
	}
	step(store.SetRunResumed(ctx, db, run.ID, t0.Add(3*time.Hour)))
	step(store.SetRunResumed(ctx, db, run.ID, t0.Add(9*time.Hour))) // not waiting: no effect
	if r := runOf(t, db, run.ID); r.Status != "running" || r.WaitingSince != nil || !r.DeadlineAt.Equal(t0.Add(3*time.Hour+20*time.Minute)) {
		t.Fatalf("run = %+v", r)
	}

	if !finishRun(t, db, run.ID, "failed", "boom") {
		t.Fatal("the run did not finish")
	}
	if finishRun(t, db, run.ID, "done", "") {
		t.Error("a finished run finished again")
	}
	step(store.SetRunSession(ctx, db, run.ID, uuid.New()))
	step(store.SetRunPrompt(ctx, db, run.ID, "other"))
	step(store.SetRunWaiting(ctx, db, run.ID, t0))
	r := runOf(t, db, run.ID)
	if r.Status != "failed" || *r.Reason != "boom" || *r.SessionID != session || *r.Prompt != "the prompt" || *r.TaskID != "task-1" || !r.FinishedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("run = %+v", r)
	}
	if _, err := store.FinishRun(ctx, db, run.ID, "running", "", t0); err == nil {
		t.Error("finish took a status that is not an end")
	}
	if got := mustValue[*store.Run](t)(store.RunOfTask(ctx, db, "task-1")); got == nil || got.ID != run.ID {
		t.Errorf("run of task-1 = %+v", got)
	}
	if got := mustValue[*store.Run](t)(store.RunOfTask(ctx, db, "task-2")); got != nil {
		t.Errorf("run of task-2 = %+v", got)
	}
}

// Port of test_has_other_run.
func TestHasOtherRun(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	s1, s2 := uuid.New(), uuid.New()
	has := func(session uuid.UUID, roomID string, except int64) bool {
		t.Helper()
		return mustValue[bool](t)(store.HasOtherRun(ctx, db, session, roomID, except))
	}
	first := createRun(t, db, room, "first", &s1)
	if has(s1, room, first.ID) {
		t.Error("the run itself counts")
	}
	finishRun(t, db, first.ID, "done", "")
	follow := createRun(t, db, room, "follow", &s1)
	if !has(s1, room, follow.ID) {
		t.Error("a finished run does not count")
	}
	elsewhere := createRun(t, db, roomB, "follow", &s2)
	if has(s2, room, 0) || has(s2, roomB, elsewhere.ID) {
		t.Error("a run of the session in another room counts")
	}
}

// Port of test_count_first_in_progress. A run that waits for an answer holds no place: a question
// can wait for days.
func TestCountFirstRuns(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	a := createRun(t, db, room, "first", nil)
	b := createRun(t, db, roomB, "first", nil)
	createRun(t, db, "!c:example.com", "follow", nil)
	count := func() int { t.Helper(); return mustValue[int](t)(store.CountFirstRuns(ctx, db)) }
	if count() != 2 {
		t.Errorf("count = %d, want 2", count())
	}
	finishRun(t, db, a.ID, "done", "")
	if count() != 1 {
		t.Errorf("after one ended: count = %d, want 1", count())
	}
	exec(t, db, "UPDATE runs SET status = 'waiting' WHERE id = $1", b.ID)
	if count() != 0 {
		t.Errorf("while one waits: count = %d, want 0", count())
	}
}

// Port of test_release_reservation.
func TestReleaseReservation(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session := uuid.New()
	inTx(t, db, func(tx pgx.Tx) error {
		for roomID, run := range map[string]int64{room: 20, roomB: 21} {
			if ok, err := store.ReserveBinding(ctx, tx, roomID, run); err != nil || !ok {
				t.Fatalf("reserve %s: %v, %v", roomID, ok, err)
			}
		}
		return store.FillBinding(ctx, tx, 21, session, "agents/chat")
	})
	releaseOf := func(run int64, reason string) bool {
		t.Helper()
		return mustValue[bool](t)(store.ReleaseReservation(ctx, db, run, reason))
	}
	if releaseOf(99, "run_failed") {
		t.Error("an unknown run released something")
	}
	if releaseOf(21, "run_failed") || activeForRoom(t, db, roomB).SessionID == nil {
		t.Error("a binding with its session was released")
	}
	if !releaseOf(20, "run_failed") || releaseOf(20, "again") {
		t.Error("the reservation is not released exactly once")
	}
	if got := scalar[string](t, db, "SELECT release_reason FROM bindings WHERE run_id = 20"); got != "run_failed" {
		t.Errorf("reason = %s", got)
	}
	if activeForRoom(t, db, room) != nil {
		t.Error("the room is still reserved")
	}
}

// Port of test_rooms_ready.
func TestRoomsReady(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	const c, d = "!c:example.com", "!d:example.com"
	queued(t, db, roomB, "$b1")
	queued(t, db, room, "$a1")
	queued(t, db, c, "$c1")
	queued(t, db, roomB, "$b2")
	m := msg("$d1")
	m.RoomID = d
	put(t, db, store.NewInbound{Message: m, Status: "ignored", Reason: "x"})
	ready := func() []string { t.Helper(); return mustValue[[]string](t)(store.RoomsReady(ctx, db)) }
	if got := ready(); !slices.Equal(got, []string{roomB, room, c}) {
		t.Errorf("ready = %v", got)
	}
	createRun(t, db, room, "first", nil)
	ended := createRun(t, db, c, "first", nil)
	finishRun(t, db, ended.ID, "done", "")
	if got := ready(); !slices.Equal(got, []string{roomB, c}) {
		t.Errorf("ready = %v", got)
	}
}

// Port of test_claim_room and test_run_rows.
func TestClaimRoom(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	queued(t, db, room, "$1")
	queued(t, db, roomB, "$o")
	queued(t, db, room, "$2")
	put(t, db, store.NewInbound{Message: msg("$ig"), Status: "ignored", Reason: "x"})
	run := createRun(t, db, room, "first", nil)
	other := createRun(t, db, roomB, "first", nil)
	claim := func(roomID string, id int64) []store.Inbound {
		t.Helper()
		return mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, roomID, id, 100, 1<<20))
	}
	rows := claim(room, run.ID)
	if !slices.Equal(events(rows), []string{"$1", "$2"}) {
		t.Fatalf("claimed %v", events(rows))
	}
	for _, r := range rows {
		if r.Status != "in-progress" || *r.RunID != run.ID || *r.Body != "body "+r.EventID || !r.OriginTS.Equal(t0) {
			t.Errorf("row = %+v", r)
		}
	}
	for id, want := range map[string]string{"$1": "in-progress", "$2": "in-progress", "$o": "new", "$ig": "ignored"} {
		if got := rowOf(t, db, id).Status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if again := claim(room, run.ID); len(again) != 0 {
		t.Errorf("claimed again: %v", events(again))
	}
	claim(roomB, other.ID)
	queued(t, db, room, "$3")
	if got := events(mustValue[[]store.Inbound](t)(store.RunRows(ctx, db, run.ID))); !slices.Equal(got, []string{"$1", "$2"}) {
		t.Errorf("rows of the run = %v", got)
	}
	if err := store.FinishRunRows(ctx, db, other.ID, "handled", ""); err != nil {
		t.Fatal(err)
	}
	if got := mustValue[[]store.Inbound](t)(store.RunRows(ctx, db, other.ID)); len(got) != 0 {
		t.Errorf("rows of the ended run = %v", events(got))
	}
}

// A batch has an upper bound of messages and bytes; the oldest message always goes, the rest stays
// new in order.
func TestClaimRoom_Bounded(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	queued(t, db, room, "$1", "$2", "$3", "$4") // each body is "body $n", 7 bytes
	claim := func(maxRows, maxBytes int) []string {
		t.Helper()
		run := createRun(t, db, room, "first", nil)
		got := events(mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, room, run.ID, maxRows, maxBytes)))
		if err := store.FinishRunRows(ctx, db, run.ID, "handled", ""); err != nil {
			t.Fatal(err)
		}
		finishRun(t, db, run.ID, "done", "")
		return got
	}
	if got := claim(2, 1000); !slices.Equal(got, []string{"$1", "$2"}) {
		t.Errorf("by count: %v", got)
	}
	if got := claim(10, 3); !slices.Equal(got, []string{"$3"}) {
		t.Errorf("an oversized first message still goes alone: %v", got)
	}
	if got := claim(10, 14); !slices.Equal(got, []string{"$4"}) {
		t.Errorf("the rest: %v", got)
	}
}

// R48: a newest run that failed ends the turn of a session in a room, and so does a newest run
// that has no task yet when the run before it failed (its task may still run).
func TestTurnEnded(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session := uuid.New()
	ended := func(roomID string) string {
		t.Helper()
		reason, ok, err := store.TurnEnded(ctx, db, session, roomID)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return "-"
		}
		return reason
	}
	if got := ended(room); got != "-" {
		t.Errorf("without a run: %s", got)
	}
	first := createRun(t, db, room, "first", &session)
	if got := ended(room); got != "-" {
		t.Errorf("open run: %s", got)
	}
	finishRun(t, db, first.ID, "failed", "question_expired")
	if got := ended(room); got != "question_expired" {
		t.Errorf("failed run: %s", got)
	}
	if got := ended(roomB); got != "-" {
		t.Errorf("another room: %s", got)
	}
	second := createRun(t, db, room, "follow", &session)
	// The scenario of the final review: the first run timed out and its cancel did not reach
	// kagent. The new run is starting and has no task yet, so a call can only come from the
	// leftover task of the first run.
	if got := ended(room); got != "question_expired" {
		t.Errorf("a new run that has no task yet: %s, want the end of the run before it", got)
	}
	if _, err := db.Exec(ctx, "UPDATE runs SET status = 'running', task_id = 't2' WHERE id = $1", second.ID); err != nil {
		t.Fatal(err)
	}
	if got := ended(room); got != "-" {
		t.Errorf("a new run that has its task: %s", got)
	}
	finishRun(t, db, second.ID, "done", "")
	if got := ended(room); got != "-" {
		t.Errorf("a later completed run: %s", got)
	}
	third := createRun(t, db, room, "follow", &session)
	if got := ended(room); got != "-" {
		t.Errorf("a new run after a completed one: %s", got)
	}
	finishRun(t, db, third.ID, "done", "")
}

func TestIgnoreRow(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	queued(t, db, room, "$1")
	row := rowOf(t, db, "$1")
	rule := int64(7)
	if ok := mustValue[bool](t)(store.IgnoreRow(ctx, db, row.ID, "denied: user", &rule)); !ok {
		t.Fatal("not ignored")
	}
	got := rowOf(t, db, "$1")
	if got.Status != "ignored" || *got.Reason != "denied: user" || *got.RuleID != 7 {
		t.Errorf("row = %+v", got)
	}
	if ok := mustValue[bool](t)(store.IgnoreRow(ctx, db, row.ID, "x", nil)); ok {
		t.Error("ignored twice")
	}
}

// A claim never takes a message that a redaction has emptied: the redaction is one statement.
func TestClaimRoom_NeverSeesAHalfRedaction(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	for i := range 150 {
		id := fmt.Sprintf("$r%d", i)
		queued(t, db, room, id)
		run := createRun(t, db, room, "first", nil)
		var wg sync.WaitGroup
		var claimed []store.Inbound
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = store.ApplyRedaction(ctx, db, room, id)
		}()
		go func() {
			defer wg.Done()
			claimed, _ = store.ClaimRoom(ctx, db, room, run.ID, 100, 1<<20)
		}()
		wg.Wait()
		for _, r := range claimed {
			if r.Body == nil || r.Redacted {
				t.Fatalf("round %d claimed an emptied row: %+v", i, r)
			}
		}
		if err := store.FinishRunRows(ctx, db, run.ID, "handled", ""); err != nil {
			t.Fatal(err)
		}
		finishRun(t, db, run.ID, "done", "")
	}
}

// Port of test_guarded_transitions.
func TestInbound_GuardedTransitions(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	queued(t, db, room, "$1", "$2")
	queued(t, db, roomB, "$o")
	run, other := createRun(t, db, room, "first", nil), createRun(t, db, roomB, "first", nil)
	mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, room, run.ID, 100, 1<<20))
	mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, roomB, other.ID, 100, 1<<20))
	ignore := func() int { t.Helper(); return mustValue[int](t)(store.IgnoreNew(ctx, db, room, "paused")) }
	requeue := func(id int64) int { t.Helper(); return mustValue[int](t)(store.RequeueRunRows(ctx, db, id)) }
	finish := func(id int64, status, reason string) {
		t.Helper()
		if err := store.FinishRunRows(ctx, db, id, status, reason); err != nil {
			t.Fatal(err)
		}
	}
	if n := ignore(); n != 0 {
		t.Errorf("ignored %d rows of a run", n)
	}
	finish(run.ID+100, "handled", "")
	if n := requeue(run.ID); n != 2 {
		t.Errorf("requeued %d, want 2", n)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM inbound WHERE run_id IS NOT NULL"); n != 1 {
		t.Errorf("%d rows have a run, want 1", n)
	}
	finish(run.ID, "handled", "")
	if n := ignore(); n != 2 {
		t.Errorf("ignored %d, want 2", n)
	}
	if n := ignore(); n != 0 {
		t.Errorf("ignored %d again", n)
	}
	finish(other.ID, "failed", "boom")
	finish(other.ID, "handled", "")
	if n := requeue(other.ID); n != 0 {
		t.Errorf("requeued %d rows that had ended", n)
	}
	if r := rowOf(t, db, "$o"); r.Status != "failed" || *r.Reason != "boom" {
		t.Errorf("row = %+v", r)
	}
	if r := rowOf(t, db, "$1"); r.Status != "ignored" || *r.Reason != "paused" {
		t.Errorf("row = %+v", r)
	}
	if err := store.FinishRunRows(ctx, db, run.ID, "new", ""); err == nil {
		t.Error("finish took a status that is not an end")
	}
}

// Port of test_requeue_keeps_fifo.
func TestRequeueRunRows_KeepsOrder(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	queued(t, db, room, "$1")
	run := createRun(t, db, room, "first", nil)
	mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, room, run.ID, 100, 1<<20))
	queued(t, db, room, "$2")
	mustValue[int](t)(store.RequeueRunRows(ctx, db, run.ID))
	if got := events(mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, room, run.ID, 100, 1<<20))); !slices.Equal(got, []string{"$1", "$2"}) {
		t.Errorf("claimed %v", got)
	}
}

// Port of test_set_media_outcome_guarded.
func TestSetMediaOutcome_Guarded(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	m := msg("$m")
	m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/a", Mime: "image/png"}
	put(t, db, store.NewInbound{Message: m})
	run, other := createRun(t, db, room, "first", nil), createRun(t, db, roomB, "first", nil)
	row := mustValue[[]store.Inbound](t)(store.ClaimRoom(ctx, db, room, run.ID, 100, 1<<20))[0]
	set := func(runID int64, reason string) bool {
		t.Helper()
		return mustValue[bool](t)(store.SetMediaOutcome(ctx, db, row.ID, runID, reason))
	}
	if set(other.ID, "") {
		t.Error("another run set the outcome")
	}
	if !set(run.ID, "too_large") {
		t.Error("the run did not set the outcome")
	}
	if r := rowOf(t, db, "$m"); *r.MediaStatus != "not_attached" || *r.MediaReason != "too_large" {
		t.Errorf("row = %+v", r)
	}
	if !set(run.ID, "") {
		t.Error("the run did not set the outcome again")
	}
	if r := rowOf(t, db, "$m"); *r.MediaStatus != "attached" || r.MediaReason != nil {
		t.Errorf("row = %+v", r)
	}
	if err := store.FinishRunRows(ctx, db, run.ID, "handled", ""); err != nil {
		t.Fatal(err)
	}
	if set(run.ID, "x") {
		t.Error("the outcome of an ended row changed")
	}
}
