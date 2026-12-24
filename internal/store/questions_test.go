package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func questionOf(t *testing.T, db store.DB, id int64) store.Question {
	t.Helper()
	rows, err := db.Query(t.Context(), "SELECT * FROM questions WHERE id = $1", id)
	if err != nil {
		t.Fatal(err)
	}
	return mustValue[store.Question](t)(pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[store.Question]))
}

// arrive stores a message that arrived at the given time.
func arrive(t *testing.T, db store.DB, eventID string, at time.Time) {
	t.Helper()
	queued(t, db, room, eventID)
	exec(t, db, "UPDATE inbound SET received_at = $2 WHERE event_id = $1", eventID, at)
}

func TestQuestion_OneRowPerAsk(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	run := createRun(t, db, room, "first", nil)
	add := func(ask, kind string) (store.Question, bool) {
		t.Helper()
		q, isNew, err := store.AddQuestion(ctx, db, run.ID, ask, kind, json.RawMessage(`{"n": 1}`))
		if err != nil {
			t.Fatal(err)
		}
		return q, isNew
	}
	last := func() string { t.Helper(); return mustValue[string](t)(store.LastAnsweredAsk(ctx, db, run.ID)) }
	open := func() *store.Question {
		t.Helper()
		return mustValue[*store.Question](t)(store.OpenQuestion(ctx, db, run.ID))
	}
	if open() != nil || last() != "" {
		t.Error("a run without a question has one")
	}
	q, isNew := add("ask-1", "question")
	if !isNew || q.Status != "open" || q.NextIndex != 0 || q.MessageID == uuid.Nil || q.PostedAt != nil || string(q.Answers) != "[]" {
		t.Errorf("question = %+v, new %v", q, isNew)
	}
	if again, isNew := add("ask-1", "question"); isNew || again.ID != q.ID || again.MessageID != q.MessageID {
		t.Errorf("the same ask made another row: %+v", again)
	}
	if got := open(); got == nil || got.ID != q.ID {
		t.Errorf("open = %+v", got)
	}
	if last() != "" {
		t.Errorf("last answered = %q", last())
	}
	if err := store.EndQuestion(ctx, db, q.ID, "answered"); err != nil {
		t.Fatal(err)
	}
	if open() != nil || last() != "ask-1" {
		t.Errorf("open = %+v, last = %q", open(), last())
	}
	q2, _ := add("ask-2", "approval")
	if err := store.EndQuestion(ctx, db, q2.ID, "closed"); err != nil {
		t.Fatal(err)
	}
	if err := store.EndQuestion(ctx, db, q2.ID, "answered"); err != nil { // ended already: no effect
		t.Fatal(err)
	}
	if got := questionOf(t, db, q2.ID).Status; got != "closed" || last() != "ask-2" {
		t.Errorf("status = %s, last = %q", got, last())
	}
}

// posted_at is the time of the first try to post: an answer cannot be older than that.
func TestQuestionPost_TimeAndFailure(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	run := createRun(t, db, room, "first", nil)
	q, _, err := store.AddQuestion(ctx, db, run.ID, "ask-1", "question", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	inTx(t, db, func(tx pgx.Tx) error {
		_, err := store.AddOutbound(ctx, tx, store.NewOutbound{RoomID: room, Kind: "question", RunID: run.ID, QuestionID: q.ID, Chunks: []string{"a", "b"}})
		return err
	})
	post := func() (*time.Time, bool) {
		t.Helper()
		at, failed, err := store.QuestionPosted(ctx, db, questionOf(t, db, q.ID))
		if err != nil {
			t.Fatal(err)
		}
		return at, failed
	}
	if at, failed := post(); at != nil || failed {
		t.Errorf("before the post: %v, %v", at, failed)
	}
	exec(t, db, "UPDATE outbound SET first_try_at = $1 WHERE body = 'a'", t0)
	exec(t, db, "UPDATE outbound SET first_try_at = $1 WHERE body = 'b'", t0.Add(time.Second))
	if at, failed := post(); at == nil || !at.Equal(t0) || failed {
		t.Errorf("after the first try: %v, %v", at, failed)
	}
	if got := questionOf(t, db, q.ID).PostedAt; got == nil || !got.Equal(t0) {
		t.Errorf("posted_at = %v", got)
	}
	exec(t, db, "UPDATE outbound SET status = 'failed' WHERE body = 'b'")
	if _, failed := post(); !failed {
		t.Error("a failed part of the question is not reported")
	}
}

func TestNextAnswer_OnlyAfterThePost(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	run := createRun(t, db, room, "first", nil)
	q, _, err := store.AddQuestion(ctx, db, run.ID, "ask-1", "question", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	arrive(t, db, "$old", t0.Add(-time.Second))
	arrive(t, db, "$same", t0)
	next := func() string {
		t.Helper()
		in := mustValue[*store.Inbound](t)(store.NextAnswer(ctx, db, room, t0))
		if in == nil {
			return ""
		}
		return in.EventID
	}
	if got := next(); got != "" {
		t.Errorf("answer = %s, want none", got)
	}
	arrive(t, db, "$ans", t0.Add(time.Second))
	arrive(t, db, "$later", t0.Add(2*time.Second))
	exec(t, db, "UPDATE questions SET posted_at = $2 WHERE id = $1", q.ID, t0)
	if got := next(); got != "$ans" {
		t.Errorf("answer = %s, want $ans", got)
	}
	row := rowOf(t, db, "$ans")
	take := func() bool {
		t.Helper()
		return mustValue[bool](t)(store.TakeAnswer(ctx, db, q.ID, run.ID, row.ID, json.RawMessage(`["x"]`)))
	}
	if !take() || take() {
		t.Error("a message is not taken exactly once")
	}
	if r := rowOf(t, db, "$ans"); r.Status != "handled" || *r.RunID != run.ID {
		t.Errorf("row = %+v", r)
	}
	if got := questionOf(t, db, q.ID); got.NextIndex != 1 || got.PostedAt != nil || !equalJSON(t, got.Answers, json.RawMessage(`[["x"]]`)) {
		t.Errorf("question = %+v, answers %s", got, got.Answers)
	}
	if got := next(); got != "$later" {
		t.Errorf("next answer = %s, want $later", got)
	}
	if err := store.RequeueAnswers(ctx, db, run.ID, []int64{row.ID, rowOf(t, db, "$old").ID}); err != nil {
		t.Fatal(err)
	}
	if r := rowOf(t, db, "$ans"); r.Status != "new" || r.RunID != nil {
		t.Errorf("row = %+v", r)
	}
}

func TestMarkAnswerTried_KeepsTheFirstTime(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	run := createRun(t, db, room, "first", nil)
	q, _, err := store.AddQuestion(ctx, db, run.ID, "ask-1", "question", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{t0, t0.Add(time.Hour)} {
		if err := store.MarkAnswerTried(ctx, db, q.ID, at); err != nil {
			t.Fatal(err)
		}
	}
	if got := questionOf(t, db, q.ID).AnsweredAt; got == nil || !got.Equal(t0) {
		t.Errorf("answered_at = %v", got)
	}
}
