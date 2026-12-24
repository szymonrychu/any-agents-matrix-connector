package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// crashPoints are the places where the process is cut off. The brief's after-put is the point
// after-outbox-post of the outbox (the PUT of an event that Synapse answered).
var crashPoints = []string{
	"after-sync-store", "after-run-open", "after-create-session", "after-session-stored", "after-send-accepted",
	"after-task-stored", "after-send-tx", "after-outbox-post", "after-task-done", "after-create-room",
}

// TestE2E_Crash kills the process at each crash point and starts it again: each message leads to
// one turn and one answer, each send to one event, and a room is made once.
func TestE2E_Crash(t *testing.T) {
	for _, point := range crashPoints {
		t.Run(point, func(t *testing.T) {
			r := newRig(t)
			if point == "after-create-room" {
				crashCreateRoom(t, r)
				return
			}
			r.dm(roomA, alice, "Alice")
			r.allow(roomA)
			r.fk.OnTurn(answerEach)
			// A first process stores the sync position, so the message below is not history.
			first := r.serve(nil)
			r.waitReady(first)
			r.waitRoom(roomA)
			if code := first.stop(); code != 0 {
				t.Fatalf("first stop = %d", code)
			}

			event := r.hs.Post(roomA, alice, text("hello"))
			crashing := r.serve(map[string]string{"KMC_CRASH_AT": point})
			if code := crashing.exited(); code != 137 {
				t.Fatalf("exit code = %d, want 137 at %s; output:\n%s", code, point, crashing.out.String())
			}
			r.waitReady(r.serve(nil))
			id := r.waitStored(event)
			ref := fmt.Sprintf("m%d", id)
			waitFor(t, "the answer after the restart", func() bool { return r.settled() && r.repliesTo(roomA, event) >= 1 })

			if n := r.turnsWith(ref); n != 1 {
				t.Errorf("%d turns with the message, want 1", n)
			}
			if n := r.repliesTo(roomA, event); n != 1 {
				t.Errorf("%d answers in the room, want 1", n)
			}
			if n := len(r.fk.Sessions()); n != 1 {
				t.Errorf("%d sessions, want 1", n)
			}
			sends := scalar[[]int64](t, r.pool, "SELECT COALESCE(array_agg(id), '{}') FROM sends")
			if len(sends) != 1 {
				t.Errorf("sends = %v, want 1", sends)
			}
			for _, s := range sends {
				n := 0
				for _, e := range r.hs.Sent(roomA) {
					if strings.HasPrefix(e.TxnID, fmt.Sprintf("kmc-s%d-", s)) {
						n++
					}
				}
				if n != 1 {
					t.Errorf("send %d has %d events, want 1", s, n)
				}
			}
			if st := scalar[string](t, r.pool, "SELECT status FROM inbound WHERE id = $1", id); st != "handled" {
				t.Errorf("message status = %s", st)
			}
		})
	}
}

// crashCreateRoom cuts the process off right after createRoom answered: the next process finds
// the room and makes no second one.
func crashCreateRoom(t *testing.T, r *rig) {
	t.Helper()
	req, err := store.AddRoomRequest(t.Context(), r.pool, store.NewRoomRequest{
		Action: "open", Status: store.RequestConfirmed, TargetKind: "matrix", Target: "@dana:example.com",
		SessionID: uuid.New(), Agent: agent.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	crashing := r.serve(map[string]string{"KMC_CRASH_AT": "after-create-room"})
	if code := crashing.exited(); code != 137 {
		t.Fatalf("exit code = %d, want 137; output:\n%s", code, crashing.out.String())
	}
	r.waitReady(r.serve(nil))
	waitFor(t, "the request to end", func() bool {
		return scalar[string](t, r.pool, "SELECT status FROM room_requests WHERE id = $1", req.ID) == "done"
	})
	created := r.hs.Created()
	if len(created) != 1 {
		t.Fatalf("createRoom calls = %d, want 1", len(created))
	}
	if got := scalar[string](t, r.pool, "SELECT room_id FROM room_requests WHERE id = $1", req.ID); got != created[0]["room_id"] {
		t.Errorf("request room = %s, made %v", got, created[0]["room_id"])
	}
}
