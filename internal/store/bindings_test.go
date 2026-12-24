package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const insertBinding = "INSERT INTO bindings (room_id, session_id, origin, run_id, send_id) VALUES ($1, $2, $3, $4, $5)"

func activeForRoom(t *testing.T, db store.DB, roomID string) *store.Binding {
	t.Helper()
	b, err := store.ActiveBindingForRoom(t.Context(), db, roomID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func activeForSession(t *testing.T, db store.DB, session uuid.UUID) *store.Binding {
	t.Helper()
	b, err := store.ActiveBindingForSession(t.Context(), db, session)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func release(t *testing.T, db store.DB, id int64, reason string) {
	t.Helper()
	if err := store.ReleaseBinding(t.Context(), db, id, reason); err != nil {
		t.Fatal(err)
	}
}

func bindingCount(t *testing.T, db store.DB) int {
	t.Helper()
	return scalar[int](t, db, "SELECT count(*) FROM bindings")
}

func TestBindings_OneActivePerRoomAndSession(t *testing.T) {
	db := storetest.New(t)
	s1, s2 := uuid.New(), uuid.New()
	exec(t, db, insertBinding, room, s1, "inbound", 1, nil)
	first := activeForRoom(t, db, room)
	violates(t, db, uniqueViolation, "bindings_active_room_idx", insertBinding, room, s2, "inbound", 1, nil)
	violates(t, db, uniqueViolation, "bindings_active_room_idx", insertBinding, room, nil, "inbound", 2, nil)
	violates(t, db, uniqueViolation, "bindings_active_session_idx", insertBinding, "!b:example.com", s1, "agent", nil, 1)

	// Reservations have no session yet, so any number of them may exist.
	exec(t, db, insertBinding, "!r1:example.com", nil, "inbound", 3, nil)
	exec(t, db, insertBinding, "!r2:example.com", nil, "inbound", 4, nil)

	// A released binding frees its room and its session.
	release(t, db, first.ID, "session_gone")
	exec(t, db, insertBinding, room, s2, "inbound", 1, nil)
	exec(t, db, insertBinding, "!b:example.com", s1, "agent", nil, 1)
	release(t, db, activeForRoom(t, db, room).ID, "session_gone")
	exec(t, db, insertBinding, room, nil, "inbound", 5, nil)

	violates(t, db, checkViolation, "bindings_inbound_check", insertBinding, "!c:example.com", uuid.New(), "inbound", nil, nil)
	violates(t, db, checkViolation, "bindings_agent_check", insertBinding, "!c:example.com", nil, "agent", nil, 1)
	violates(t, db, checkViolation, "bindings_agent_check", insertBinding, "!c:example.com", uuid.New(), "agent", nil, nil)
	exec(t, db, insertBinding, "!c:example.com", uuid.New(), "agent", nil, 2)
}

func TestBindings_ReserveFillRelease(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session, other := uuid.New(), uuid.New()
	reserve := func(run int64) (ok bool) {
		t.Helper()
		inTx(t, db, func(tx pgx.Tx) (err error) { ok, err = store.ReserveBinding(ctx, tx, room, run); return err })
		return ok
	}
	fill := func(run int64, s uuid.UUID, agent string) error {
		return store.InTx(ctx, db, func(tx pgx.Tx) error { return store.FillBinding(ctx, tx, run, s, agent) })
	}

	if !reserve(10) {
		t.Fatal("the unbound room was not reserved")
	}
	b := activeForRoom(t, db, room)
	if b == nil || b.Origin != "inbound" || b.RunID == nil || *b.RunID != 10 || b.SessionID != nil || b.Agent != nil {
		t.Fatalf("reservation = %+v", b)
	}
	if reserve(11) {
		t.Error("a reserved room was reserved again")
	}
	if n := bindingCount(t, db); n != 1 {
		t.Errorf("%d bindings, want 1", n)
	}

	// Filling twice with the same session is fine: a restart repeats the step.
	for range 2 {
		if err := fill(10, session, "kagent/chat"); err != nil {
			t.Fatal(err)
		}
	}
	if err := fill(10, other, "kagent/other"); !errors.Is(err, store.ErrNoReservation) {
		t.Errorf("another session: err = %v, want ErrNoReservation", err)
	}
	if err := fill(99, session, "kagent/chat"); !errors.Is(err, store.ErrNoReservation) {
		t.Errorf("unknown run: err = %v, want ErrNoReservation", err)
	}
	b = activeForRoom(t, db, room)
	if b == nil || b.SessionID == nil || *b.SessionID != session || b.Agent == nil || *b.Agent != "kagent/chat" {
		t.Fatalf("filled binding = %+v", b)
	}
	if reserve(12) {
		t.Error("a bound room was reserved")
	}

	release(t, db, b.ID, "session_gone")
	released := func() (string, time.Time) {
		t.Helper()
		return scalar[string](t, db, "SELECT release_reason FROM bindings WHERE id = $1", b.ID),
			scalar[time.Time](t, db, "SELECT released_at FROM bindings WHERE id = $1", b.ID)
	}
	reason, at := released()
	if reason != "session_gone" || at.IsZero() {
		t.Errorf("released with %q at %v", reason, at)
	}
	release(t, db, b.ID, "again") // keeps the first reason and time
	if r, a := released(); r != reason || !a.Equal(at) {
		t.Errorf("the second release changed the row to %q at %v", r, a)
	}
	if err := fill(10, session, "kagent/chat"); !errors.Is(err, store.ErrNoReservation) {
		t.Errorf("released: err = %v, want ErrNoReservation", err)
	}
	if b := activeForRoom(t, db, room); b != nil {
		t.Errorf("active binding %+v after the release", b)
	}

	if !reserve(13) {
		t.Fatal("the released room was not reserved")
	}
	failed := activeForRoom(t, db, room)
	release(t, db, failed.ID, "run_failed")
	if got := scalar[string](t, db, "SELECT release_reason FROM bindings WHERE id = $1", failed.ID); got != "run_failed" {
		t.Errorf("release reason %q, want run_failed", got)
	}
	if b := activeForRoom(t, db, room); b != nil {
		t.Errorf("active binding %+v after the second release", b)
	}
}

// A session that another room already has cannot fill a reservation; the transaction stays usable.
func TestFillBinding_SessionOfAnotherRoom(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session := uuid.New()
	exec(t, db, insertBinding, "!b:example.com", session, "agent", nil, 1)
	inTx(t, db, func(tx pgx.Tx) error {
		if _, err := store.ReserveBinding(ctx, tx, room, 10); err != nil {
			return err
		}
		if err := store.FillBinding(ctx, tx, 10, session, "kagent/chat"); !errors.Is(err, store.ErrSessionBound) {
			t.Errorf("err = %v, want ErrSessionBound", err)
		}
		return nil
	})
	if b := activeForRoom(t, db, room); b == nil || b.SessionID != nil || b.Agent != nil {
		t.Errorf("reservation = %+v, want it unchanged", b)
	}
	if b := activeForSession(t, db, session); b == nil || b.RoomID != "!b:example.com" {
		t.Errorf("binding of the session = %+v, want it unchanged", b)
	}
}

func TestBindForSend_Outcomes(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	s, other, fresh := uuid.New(), uuid.New(), uuid.New()
	want := func(tx pgx.Tx, roomID string, session uuid.UUID, sendID int64, refusal string) error {
		t.Helper()
		got, err := store.BindForSend(ctx, tx, roomID, session, "kagent/chat", sendID)
		if got != refusal {
			t.Errorf("room %s, send %d: refusal %q, want %q", roomID, sendID, got, refusal)
		}
		return err
	}
	try := func(roomID string, session uuid.UUID, sendID int64, refusal string) {
		t.Helper()
		inTx(t, db, func(tx pgx.Tx) error { return want(tx, roomID, session, sendID, refusal) })
	}

	try(room, s, 1, "")
	b := activeForRoom(t, db, room)
	if b == nil || b.Origin != "agent" || b.SessionID == nil || *b.SessionID != s || b.Agent == nil || *b.Agent != "kagent/chat" ||
		b.SendID == nil || *b.SendID != 1 || b.RunID != nil {
		t.Fatalf("binding = %+v", b)
	}
	try(room, s, 2, "") // its own room already
	if n := bindingCount(t, db); n != 1 {
		t.Errorf("%d bindings, want 1", n)
	}
	try(room, other, 3, "room_bound")
	try("!b:example.com", s, 4, "session_bound")
	inTx(t, db, func(tx pgx.Tx) error { _, err := store.ReserveBinding(ctx, tx, "!r:example.com", 7); return err })
	try("!r:example.com", fresh, 5, "room_bound")
	try("!r:example.com", s, 6, "room_bound")
	if n := bindingCount(t, db); n != 2 {
		t.Errorf("%d bindings, want 2", n)
	}

	inTx(t, db, func(tx pgx.Tx) error {
		return errors.Join(want(tx, "!b:example.com", fresh, 8, ""), want(tx, "!b:example.com", fresh, 9, ""))
	})
	if n := bindingCount(t, db); n != 3 {
		t.Errorf("%d bindings, want 3", n)
	}
	if b := activeForSession(t, db, fresh); b == nil || b.RoomID != "!b:example.com" {
		t.Errorf("binding of the session = %+v", b)
	}
}

// A binding committed between the check and the insert refuses and leaves the transaction usable.
func TestBindForSend_LostRaceRefuses(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	s := uuid.New()
	for _, tc := range []struct {
		refusal, rivalRoom, myRoom string
		rival                      uuid.UUID
	}{
		{"room_bound", room, room, uuid.New()},
		{"session_bound", "!b:example.com", "!c:example.com", s},
	} {
		t.Run(tc.refusal, func(t *testing.T) {
			racer, err := db.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = racer.Rollback(ctx) }()
			exec(t, racer, insertBinding, tc.rivalRoom, tc.rival, "agent", nil, 1)

			pid := make(chan int, 1)
			done := make(chan error, 1)
			var refusal string
			go func() {
				done <- store.InTx(ctx, db, func(tx pgx.Tx) error {
					var p int
					if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&p); err != nil {
						return err
					}
					pid <- p
					var err error
					if refusal, err = store.BindForSend(ctx, tx, tc.myRoom, s, "kagent/chat", 2); err != nil {
						return err
					}
					_, err = tx.Exec(ctx, "SELECT 1")
					return err
				})
			}()
			select {
			case p := <-pid:
				waitBlocked(t, db, p)
			case err := <-done:
				t.Fatal(err)
			}
			if err := racer.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if refusal != tc.refusal {
				t.Errorf("refusal %q, want %q", refusal, tc.refusal)
			}
		})
	}
	if n := bindingCount(t, db); n != 2 {
		t.Errorf("%d bindings, want only the two of the rivals", n)
	}
}

// waitBlocked returns once the backend waits for another transaction.
func waitBlocked(t *testing.T, db store.DB, pid int) {
	t.Helper()
	for range 500 {
		if scalar[bool](t, db, "SELECT cardinality(pg_blocking_pids($1)) > 0", pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the insert did not wait for the rival transaction")
}

func TestActiveBindings_Lookups(t *testing.T) {
	db := storetest.New(t)
	s1, s2, s3 := uuid.New(), uuid.New(), uuid.New()
	exec(t, db, insertBinding, room, s1, "inbound", 1, nil)
	exec(t, db, insertBinding, "!r:example.com", nil, "inbound", 2, nil)
	exec(t, db, insertBinding, "!b:example.com", s2, "agent", nil, 5)
	exec(t, db, insertBinding, "!c:example.com", s3, "inbound", 3, nil)
	release(t, db, activeForSession(t, db, s3).ID, "session_gone")

	a := activeForRoom(t, db, room)
	if a == nil || a.RoomID != room || a.SessionID == nil || *a.SessionID != s1 || a.Origin != "inbound" || a.RunID == nil || *a.RunID != 1 ||
		a.SendID != nil || a.CreatedAt.IsZero() || a.ReleasedAt != nil || a.ReleaseReason != nil {
		t.Fatalf("binding = %+v", a)
	}
	if b := activeForSession(t, db, s1); b == nil || b.ID != a.ID {
		t.Errorf("by session: %+v, want id %d", b, a.ID)
	}
	if b := activeForRoom(t, db, "!r:example.com"); b == nil || b.SessionID != nil {
		t.Errorf("reservation: %+v", b)
	}
	if b := activeForSession(t, db, s2); b == nil || b.RoomID != "!b:example.com" {
		t.Errorf("agent binding: %+v", b)
	}
	if b := activeForRoom(t, db, "!c:example.com"); b != nil {
		t.Errorf("released, by room: %+v", b)
	}
	if b := activeForSession(t, db, s3); b != nil {
		t.Errorf("released, by session: %+v", b)
	}

	// Runs and sends of a session never count as a binding.
	ran, sent := uuid.New(), uuid.New()
	newRun(t, db, "!d:example.com", "running", &ran)
	exec(t, db, "INSERT INTO sends (session_id, agent, kind, room_id, text, status) VALUES ($1, 'kagent/chat', 'message', '!e:example.com', 'hi', 'queued')", sent)
	for _, roomID := range []string{"!d:example.com", "!e:example.com"} {
		if b := activeForRoom(t, db, roomID); b != nil {
			t.Errorf("%s: %+v", roomID, b)
		}
	}
	for _, s := range []uuid.UUID{ran, sent} {
		if b := activeForSession(t, db, s); b != nil {
			t.Errorf("session without a binding: %+v", b)
		}
	}
}
