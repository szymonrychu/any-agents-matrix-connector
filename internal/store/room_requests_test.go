package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func addRequest(t *testing.T, db store.DB, n store.NewRoomRequest) store.RoomRequest {
	t.Helper()
	if n.Action == "" {
		n.Action = "open"
	}
	if n.Status == "" {
		n.Status = store.RequestPending
	}
	if n.TargetKind == "" && n.Action != "accept" {
		n.TargetKind, n.Target = "facebook", "123"
	}
	r, err := store.AddRoomRequest(t.Context(), db, n)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func requestStatus(t *testing.T, db store.DB, id int64) string {
	t.Helper()
	r, err := store.RoomRequestByID(t.Context(), db, id)
	if err != nil || r == nil {
		t.Fatalf("request %d: %v %v", id, r, err)
	}
	return r.Status
}

func TestRoomRequest_InsertAndGet(t *testing.T) {
	p := storetest.New(t)
	session := uuid.New()
	cands := json.RawMessage(`[{"user_id":"@a:example.com","display_name":"Jane","facebook_id":null}]`)
	row := addRequest(t, p, store.NewRoomRequest{Status: store.RequestCandidates, TargetKind: "name", Target: "Jane", Candidates: cands, SessionID: session, Agent: "ns/agent"})
	got, err := store.RoomRequestByID(t.Context(), p, row.ID)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	if got.Action != "open" || got.Status != "candidates" || *got.SessionID != session || *got.Agent != "ns/agent" {
		t.Errorf("row = %+v", got)
	}
	var back []map[string]any
	if err := json.Unmarshal(got.Candidates, &back); err != nil || back[0]["display_name"] != "Jane" {
		t.Errorf("candidates = %s", got.Candidates)
	}
	if got.DecidedAt != nil || got.DoneAt != nil || got.CreatedAt.IsZero() {
		t.Errorf("times = %+v", got)
	}
	if missing, err := store.RoomRequestByID(t.Context(), p, row.ID+1000); err != nil || missing != nil {
		t.Errorf("missing = %v %v", missing, err)
	}
	if _, err := store.AddRoomRequest(t.Context(), p, store.NewRoomRequest{Action: "close", Status: "resolving"}); err == nil {
		t.Error("an unknown action was stored")
	}
	if _, err := store.AddRoomRequest(t.Context(), p, store.NewRoomRequest{Action: "open", Status: "weird"}); err == nil {
		t.Error("an unknown status was stored")
	}
}

func TestRoomRequest_DecideOnlyFromPendingOrCandidates(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	row := addRequest(t, p, store.NewRoomRequest{})
	ok, err := store.DecideRoomRequest(ctx, p, row.ID, true, "owner", nil)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := store.RoomRequestByID(ctx, p, row.ID)
	if got.Status != "confirmed" || got.DecidedAt == nil || *got.DecidedBy != "owner" || got.Reason != nil {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.DecideRoomRequest(ctx, p, row.ID, false, "owner", nil); ok {
		t.Error("a decided request was decided again")
	}
	if requestStatus(t, p, row.ID) != "confirmed" {
		t.Error("the second decision changed the request")
	}
	for _, status := range []string{store.RequestResolving, store.RequestConfirmed, store.RequestCreating, store.RequestWorking, store.RequestDone, store.RequestFailed, store.RequestRejected} {
		r := addRequest(t, p, store.NewRoomRequest{Status: status})
		if ok, _ := store.DecideRoomRequest(ctx, p, r.ID, true, "owner", nil); ok || requestStatus(t, p, r.ID) != status {
			t.Errorf("a request in %s was decided", status)
		}
	}
}

func TestRoomRequest_DecideRejectAndPick(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	rej := addRequest(t, p, store.NewRoomRequest{})
	if ok, err := store.DecideRoomRequest(ctx, p, rej.ID, false, "owner", nil); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := store.RoomRequestByID(ctx, p, rej.ID)
	if got.Status != "rejected" || *got.Reason != "owner_declined" {
		t.Errorf("row = %+v", got)
	}
	c := addRequest(t, p, store.NewRoomRequest{Status: store.RequestCandidates, TargetKind: "name", Target: "Jane"})
	pick := &store.Pick{Kind: "facebook", Target: "101", DisplayName: "Jane B"}
	if ok, err := store.DecideRoomRequest(ctx, p, c.ID, true, "owner", pick); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ = store.RoomRequestByID(ctx, p, c.ID)
	if got.Status != "confirmed" || *got.TargetKind != "facebook" || *got.Target != "101" || *got.DisplayName != "Jane B" {
		t.Errorf("row = %+v", got)
	}
}

func TestRoomRequest_ClaimConfirmedMovesToWorking(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	a := addRequest(t, p, store.NewRoomRequest{Status: store.RequestConfirmed})
	b := addRequest(t, p, store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!r:example.com"})
	pending := addRequest(t, p, store.NewRoomRequest{})
	claimed, err := store.ClaimRoomRequests(ctx, p, store.RequestConfirmed, store.RequestWorking)
	if err != nil || len(claimed) != 2 || claimed[0].ID != a.ID || claimed[1].ID != b.ID {
		t.Fatalf("claimed = %+v %v", claimed, err)
	}
	for _, r := range claimed {
		if r.Status != "working" {
			t.Errorf("status = %s", r.Status)
		}
	}
	if again, _ := store.ClaimRoomRequests(ctx, p, store.RequestConfirmed, store.RequestWorking); len(again) != 0 {
		t.Errorf("claimed twice: %+v", again)
	}
	if requestStatus(t, p, pending.ID) != "pending_confirmation" {
		t.Error("a request without decision was claimed")
	}
	if ok, _ := store.MoveRoomRequest(ctx, p, a.ID, "working", "confirmed", store.RequestMove{}); !ok {
		t.Error("release failed")
	}
	if ok, _ := store.MoveRoomRequest(ctx, p, a.ID, "working", "confirmed", store.RequestMove{}); ok {
		t.Error("released twice")
	}
}

func TestRoomRequest_DoneGuarded(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	row := addRequest(t, p, store.NewRoomRequest{Status: store.RequestConfirmed})
	if ok, _ := store.MoveRoomRequest(ctx, p, row.ID, "working", "done", store.RequestMove{RoomID: "!r:example.com"}); ok {
		t.Error("done from confirmed")
	}
	if _, err := store.ClaimRoomRequests(ctx, p, store.RequestConfirmed, store.RequestWorking); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.MoveRoomRequest(ctx, p, row.ID, "working", "done", store.RequestMove{RoomID: "!r:example.com", Reason: "join_pending"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := store.RoomRequestByID(ctx, p, row.ID)
	if got.Status != "done" || *got.RoomID != "!r:example.com" || *got.Reason != "join_pending" || got.DoneAt == nil {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.MoveRoomRequest(ctx, p, row.ID, "working", "done", store.RequestMove{}); ok {
		t.Error("done twice")
	}
}

func TestRoomRequest_ResolvingTransitions(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	mk := func(name string) store.RoomRequest {
		return addRequest(t, p, store.NewRoomRequest{Status: store.RequestResolving, TargetKind: "name", Target: name})
	}
	a, b, c := mk("Jane"), mk("Bob"), mk("Nobody")
	if ok, err := store.ResolveRoomRequest(ctx, p, a.ID, "facebook", "9", "J"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ := store.RoomRequestByID(ctx, p, a.ID)
	if got.Status != "pending_confirmation" || *got.TargetKind != "facebook" || *got.Target != "9" || *got.DisplayName != "J" {
		t.Errorf("row = %+v", got)
	}
	cands := json.RawMessage(`[{"user_id":null,"display_name":"Bob","facebook_id":"1"}]`)
	if ok, err := store.SetRequestCandidates(ctx, p, b.ID, cands); err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, _ = store.RoomRequestByID(ctx, p, b.ID)
	if got.Status != "candidates" || len(got.Candidates) == 0 {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.MoveRoomRequest(ctx, p, c.ID, "resolving", "failed", store.RequestMove{Reason: "no_match"}); !ok {
		t.Fatal("fail did not move")
	}
	got, _ = store.RoomRequestByID(ctx, p, c.ID)
	if got.Status != "failed" || *got.Reason != "no_match" {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.ResolveRoomRequest(ctx, p, a.ID, "facebook", "9", "J"); ok {
		t.Error("resolved twice")
	}
	if ok, _ := store.MoveRoomRequest(ctx, p, a.ID, "resolving", "failed", store.RequestMove{Reason: "x"}); ok {
		t.Error("failed a request that was resolved")
	}
	if rows, _ := store.RoomRequests(ctx, p, store.RequestResolving); len(rows) != 0 {
		t.Errorf("still resolving: %+v", rows)
	}
}

func TestRoomRequest_StatusChangeBumpsUpdatedAt(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	row := addRequest(t, p, store.NewRoomRequest{})
	if _, err := p.Exec(ctx, "UPDATE room_requests SET updated_at = now() - interval '1 hour' WHERE id = $1", row.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := store.RoomRequestByID(ctx, p, row.ID)
	if _, err := store.DecideRoomRequest(ctx, p, row.ID, true, "owner", nil); err != nil {
		t.Fatal(err)
	}
	after, _ := store.RoomRequestByID(ctx, p, row.ID)
	if !after.UpdatedAt.After(before.UpdatedAt) {
		t.Errorf("updated_at %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
}

func TestRoomRequest_CountIgnoresAccept(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	addRequest(t, p, store.NewRoomRequest{})
	addRequest(t, p, store.NewRoomRequest{Action: "invite", TargetKind: "matrix", Target: "@a:example.com", RoomID: "!r:example.com"})
	addRequest(t, p, store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!r:example.com"})
	old := addRequest(t, p, store.NewRoomRequest{})
	if _, err := p.Exec(ctx, "UPDATE room_requests SET created_at = now() - interval '2 hours' WHERE id = $1", old.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ago  time.Duration
		want int
	}{{time.Hour, 2}, {3 * time.Hour, 3}} {
		if n, err := store.CountRoomRequestsSince(ctx, p, time.Now().Add(-c.ago)); err != nil || n != c.want {
			t.Errorf("count since %v = %d %v, want %d", c.ago, n, err, c.want)
		}
	}
}

func TestRoomRequest_OpenAccept(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	if _, ok, err := store.OpenAcceptRequest(ctx, p, "!r:example.com"); ok || err != nil {
		t.Fatal(ok, err)
	}
	row := addRequest(t, p, store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!r:example.com"})
	for _, to := range []string{"confirmed", "working"} {
		if to == "working" {
			if _, err := store.ClaimRoomRequests(ctx, p, store.RequestConfirmed, store.RequestWorking); err != nil {
				t.Fatal(err)
			}
		}
		if id, ok, err := store.OpenAcceptRequest(ctx, p, "!r:example.com"); err != nil || !ok || id != row.ID {
			t.Errorf("in %s: %d %v %v", to, id, ok, err)
		}
	}
	if _, err := store.MoveRoomRequest(ctx, p, row.ID, "working", "done", store.RequestMove{}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := store.OpenAcceptRequest(ctx, p, "!r:example.com"); ok {
		t.Error("a finished accept is still open")
	}
}

func TestKnownUserName(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	if _, err := p.Exec(ctx, "INSERT INTO users (user_id, display_name, facebook_id) VALUES ('@facebook_111:example.com', 'Alice A', '111'), ('@carol:example.com', NULL, NULL)"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ kind, value, want string }{
		{"facebook", "111", "Alice A"}, {"matrix", "@facebook_111:example.com", "Alice A"},
		{"matrix", "@carol:example.com", ""}, {"facebook", "999", ""},
	} {
		if got, err := store.KnownUserName(ctx, p, c.kind, c.value); err != nil || got != c.want {
			t.Errorf("KnownUserName(%s, %s) = %q %v, want %q", c.kind, c.value, got, err, c.want)
		}
	}
}

func TestJoinableRoomIDs(t *testing.T) {
	p := storetest.New(t)
	ctx := t.Context()
	for _, c := range []struct{ action, status, room string }{
		{"open", "done", "!done:example.com"}, {"open", "working", "!work:example.com"},
		{"open", "failed", "!failed:example.com"}, {"open", "rejected", "!rej:example.com"},
		{"open", "confirmed", "!conf:example.com"}, {"invite", "done", "!inv:example.com"},
		{"accept", "done", "!acc:example.com"},
	} {
		addRequest(t, p, store.NewRoomRequest{Action: c.action, Status: c.status, RoomID: c.room, TargetKind: "matrix", Target: "@a:example.com"})
	}
	got, err := store.JoinableRoomIDs(ctx, p)
	if err != nil || len(got) != 2 || !got["!done:example.com"] || !got["!work:example.com"] {
		t.Errorf("got %v %v", got, err)
	}
}
