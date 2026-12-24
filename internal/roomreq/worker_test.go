package roomreq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge/fakebridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func (r *rig) wantRow(id int64, status, reason string) store.RoomRequest {
	r.t.Helper()
	row := r.get(id)
	got := ""
	if row.Reason != nil {
		got = *row.Reason
	}
	if row.Status != status || got != reason {
		r.t.Errorf("request %d = %s %q, want %s %q", id, row.Status, got, status, reason)
	}
	return row
}

func facebook(target string) store.NewRoomRequest {
	return store.NewRoomRequest{Status: store.RequestConfirmed, TargetKind: "facebook", Target: target}
}

func matrixOpen(target string) store.NewRoomRequest {
	return store.NewRoomRequest{Status: store.RequestConfirmed, TargetKind: "matrix", Target: target}
}

func resolving(name string) store.NewRoomRequest {
	return store.NewRoomRequest{Status: store.RequestResolving, TargetKind: "name", Target: name}
}

func TestResolve_UniqueMatchAsksTheOwner(t *testing.T) {
	r := newRig(t)
	r.br.Search["jane doe"] = []map[string]any{
		{"id": "100", "name": "Jane Doe", "mxid": ghost},
		{"id": "101", "name": "Jane Doer"},
	}
	row := r.add(resolving("jane doe"))
	r.tick()
	got := r.wantRow(row.ID, "pending_confirmation", "")
	if str(got.TargetKind) != "facebook" || str(got.Target) != "100" || str(got.DisplayName) != "Jane Doe" || got.DecidedAt != nil {
		t.Errorf("row = %+v", got)
	}
	if rows := r.outbound(); len(rows) != 1 || rows[0].Body != "A chat request is waiting: "+pageURL+"requests" || rows[0].RoomID != ownerRoom {
		t.Errorf("notice = %+v", rows)
	}
}

func TestResolve_SingleFuzzyResult(t *testing.T) {
	r := newRig(t)
	r.br.Search["Jan"] = []map[string]any{{"id": "100", "name": "Jane Doe"}}
	row := r.add(resolving("Jan"))
	r.tick()
	r.wantRow(row.ID, "pending_confirmation", "")
}

func TestResolve_ManyCandidates(t *testing.T) {
	r := newRig(t)
	r.br.Search["Jane"] = []map[string]any{
		{"id": "100", "name": "Jane A", "mxid": ghost}, {"id": "101", "name": "Jane B"}, {"id": "102", "name": "Jane C"},
	}
	row := r.add(resolving("Jane"))
	r.tick()
	got := r.wantRow(row.ID, "candidates", "")
	want := `[{"user_id":"` + ghost + `","display_name":"Jane A","facebook_id":"100"},{"user_id":null,"display_name":"Jane B","facebook_id":"101"},{"user_id":null,"display_name":"Jane C","facebook_id":"102"}]`
	var a, b any
	_ = json.Unmarshal(got.Candidates, &a)
	_ = json.Unmarshal([]byte(want), &b)
	if !jsonEqual(a, b) {
		t.Errorf("candidates = %s", got.Candidates)
	}
	if len(r.outbound()) != 1 {
		t.Errorf("the owner got %d notices", len(r.outbound()))
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestResolve_NoMatchFails(t *testing.T) {
	r := newRig(t)
	row := r.add(resolving("Nobody"))
	r.tick()
	r.wantRow(row.ID, "failed", "no_match")
	if len(r.outbound()) != 0 {
		t.Error("the owner was told about a request that failed")
	}
}

func TestResolve_BridgeDownStays(t *testing.T) {
	r := newRig(t)
	r.br.Down = true
	row := r.add(resolving("Jane"))
	r.tick()
	r.wantRow(row.ID, "resolving", "")
	r.br.Down = false
	r.br.Search["Jane"] = []map[string]any{{"id": "100", "name": "Jane"}}
	r.tick()
	r.wantRow(row.ID, "pending_confirmation", "")
}

func TestResolve_BridgeRefusalFails(t *testing.T) {
	r := newRig(t)
	r.br.Fail = &fakebridge.Failure{Status: 400, Code: "M_BAD_JSON", Message: "no"}
	row := r.add(resolving("Jane"))
	r.tick()
	r.wantRow(row.ID, "failed", "bridge_error: M_BAD_JSON")
}

func TestWithoutBridge_Fails(t *testing.T) {
	r := newRig(t)
	off := NewWorker(r.p, bridge.New(config.Bridge{UserID: bot, AccessToken: "x"}), r.m, r.cfg, r.sets)
	a := r.add(resolving("Jane"))
	b := r.add(facebook("100"))
	if err := off.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.wantRow(a.ID, "failed", "bridge_unconfigured")
	r.wantRow(b.ID, "failed", "bridge_unconfigured")
	if len(r.br.Calls()) != 0 {
		t.Errorf("calls = %v", r.br.Calls())
	}
}

func TestOpenFacebook_CreatesDMAndJoins(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!portal:example.com", nil, map[string]string{ghost: "Jane"})
	r.syn.Invite("!portal:example.com", botBridge)
	r.br.DMs["100"] = map[string]any{"id": "100", "name": "Jane", "mxid": ghost, "dm_room_mxid": "!portal:example.com"}
	row := r.add(facebook("100"))
	r.tick()
	got := r.wantRow(row.ID, "done", "")
	if str(got.RoomID) != "!portal:example.com" || got.DoneAt == nil {
		t.Errorf("row = %+v", got)
	}
	if m := r.syn.Membership("!portal:example.com", bot); m != "join" {
		t.Errorf("membership = %q", m)
	}
	if !slices.Contains(r.br.Calls(), "POST /v3/create_dm/100") {
		t.Errorf("calls = %v", r.br.Calls())
	}
}

func TestOpenFacebook_JoinPending(t *testing.T) {
	r := newRig(t)
	r.br.DMs["100"] = map[string]any{"id": "100", "dm_room_mxid": "!notyet:example.com"}
	row := r.add(facebook("100"))
	r.tick()
	got := r.wantRow(row.ID, "done", "join_pending")
	if str(got.RoomID) != "!notyet:example.com" {
		t.Errorf("room = %v", got.RoomID)
	}
}

func TestOpenFacebook_BridgeDownRetries(t *testing.T) {
	r := newRig(t)
	r.br.Down = true
	row := r.add(facebook("100"))
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	r.br.Down = false
	r.syn.AddRoom("!portal:example.com", nil, map[string]string{ghost: "Jane"})
	r.syn.Invite("!portal:example.com", botBridge)
	r.br.DMs["100"] = map[string]any{"id": "100", "dm_room_mxid": "!portal:example.com"}
	r.tick()
	r.wantRow(row.ID, "done", "")
}

func TestOpenFacebook_UnknownFails(t *testing.T) {
	r := newRig(t)
	row := r.add(facebook("404"))
	r.tick()
	r.wantRow(row.ID, "failed", "bridge_error: M_NOT_FOUND")
}

func TestOpenFacebook_NoRoomInAnswerFails(t *testing.T) {
	r := newRig(t)
	r.br.DMs["100"] = map[string]any{"id": "100"}
	row := r.add(facebook("100"))
	r.tick()
	r.wantRow(row.ID, "failed", "bridge_error: no_dm_room")
}

func TestOpenMatrix_CreatesRoomAndMDirect(t *testing.T) {
	r := newRig(t)
	r.syn.SetAccountData("m.direct", map[string]any{"@carol:example.org": []any{"!old:example.com"}})
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	got := r.wantRow(row.ID, "done", "")
	created := r.syn.Created()
	if len(created) != 1 || created[0]["room_id"] != str(got.RoomID) || created[0]["is_direct"] != true {
		t.Fatalf("created = %+v", created)
	}
	if inv, _ := created[0]["invite"].([]any); len(inv) != 1 || inv[0] != "@carol:example.org" {
		t.Errorf("invite = %v", created[0]["invite"])
	}
	direct := fmt.Sprint(r.syn.AccountData("m.direct")["@carol:example.org"])
	if direct != fmt.Sprint([]string{"!old:example.com", str(got.RoomID)}) {
		t.Errorf("m.direct = %v", direct)
	}
}

func TestOpenMatrix_ExistingDMIsReused(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!dm:example.com", nil, map[string]string{bot: "Bot", "@carol:example.org": "Carol"})
	r.syn.SetAccountData("m.direct", map[string]any{"@carol:example.org": []any{"!dm:example.com"}})
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	got := r.wantRow(row.ID, "done", "")
	if str(got.RoomID) != "!dm:example.com" || len(r.syn.Created()) != 0 {
		t.Errorf("room %v, %d created", got.RoomID, len(r.syn.Created()))
	}
}

func TestOpenMatrix_RefusedCreateFails(t *testing.T) {
	r := newRig(t)
	r.syn.FailNext("createRoom", 403, 0)
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "failed", "matrix_error: forbidden")
	r.tick()
	if len(r.syn.Created()) != 0 {
		t.Error("a refused request was repeated")
	}
}

// A createRoom that fails with a 5xx may have made the room: it is looked for, never repeated.
func TestOpenMatrix_ServerErrorIsNotRepeated(t *testing.T) {
	r := newRig(t)
	r.syn.FailNext("createRoom", 500, 0)
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "failed", "unclear")
	r.tick()
	r.tick()
	if len(r.syn.Created()) != 0 || r.m.creates.Load() != 1 {
		t.Errorf("createRoom called %d times", r.m.creates.Load())
	}
}

// The answer of createRoom is lost after the room exists. The m.direct entry is made after the
// answer, so the room cannot be found: the request ends as unclear and is not repeated.
func TestOpenMatrix_LostAnswerIsNotRepeated(t *testing.T) {
	r := newRig(t)
	r.syn.DropNextResponse("createRoom")
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "failed", "unclear")
	r.tick()
	if len(r.syn.Created()) != 1 || r.m.creates.Load() != 1 {
		t.Errorf("%d rooms created, %d calls", len(r.syn.Created()), r.m.creates.Load())
	}
}

type crashed struct{}

// runUntilCrash runs one tick of a worker in a goroutine; the crash point panics, and the
// goroutine ends without running a deferred cleanup of the worker.
func runUntilCrash(t *testing.T, w *Worker, at string) {
	t.Helper()
	restore := crash.Set(func(name string) {
		if name == at {
			panic(crashed{})
		}
	})
	defer restore()
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_ = w.tick(t.Context())
	}()
	select {
	case v := <-done:
		if _, ok := v.(crashed); !ok {
			t.Fatalf("no crash at %s: %v", at, v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("tick did not end")
	}
}

func TestCrash_WhileCreatingRoom(t *testing.T) {
	r := newRig(t)
	row := r.add(matrixOpen("@carol:example.org"))
	runUntilCrash(t, r.worker, "after-create-room")
	r.wantRow(row.ID, "creating", "")
	if len(r.syn.Created()) != 1 {
		t.Fatalf("%d rooms before the restart", len(r.syn.Created()))
	}
	restarted := r.newWorker()
	if err := restarted.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := r.wantRow(row.ID, "done", "")
	if len(r.syn.Created()) != 1 || r.m.creates.Load() != 1 || str(got.RoomID) != r.syn.Created()[0]["room_id"] {
		t.Errorf("%d rooms, %d createRoom calls, room %v", len(r.syn.Created()), r.m.creates.Load(), got.RoomID)
	}
}

func TestCrash_WhileCreatingRoomNothingFound(t *testing.T) {
	r := newRig(t)
	row := r.add(matrixOpen("@carol:example.org"))
	r.exec("UPDATE room_requests SET status = 'creating' WHERE id = $1", row.ID)
	if err := r.newWorker().tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.wantRow(row.ID, "failed", "unclear")
	if r.m.creates.Load() != 0 {
		t.Error("the room was made again")
	}
}

func TestCreating_LookupUnavailableStaysCreating(t *testing.T) {
	r := newRig(t)
	row := r.add(matrixOpen("@carol:example.org"))
	r.exec("UPDATE room_requests SET status = 'creating' WHERE id = $1", row.ID)
	r.syn.FailNext("account_data", 500, 0)
	r.tick()
	r.wantRow(row.ID, "creating", "")
	r.tick()
	r.wantRow(row.ID, "failed", "unclear")
}

func TestRestart_RequeuesWorkingRows(t *testing.T) {
	r := newRig(t)
	a := r.add(store.NewRoomRequest{Status: store.RequestWorking, TargetKind: "facebook", Target: "100"})
	b := r.add(store.NewRoomRequest{Status: store.RequestWorking, TargetKind: "matrix", Target: "@carol:example.org"})
	r.br.Down = true
	r.tick()
	r.wantRow(a.ID, "confirmed", "") // it ran again and the bridge is down
	r.wantRow(b.ID, "done", "")      // it ran again: nothing had been changed before its row was claimed
	if len(r.syn.Created()) != 1 {
		t.Errorf("%d rooms", len(r.syn.Created()))
	}
}

func TestInvite(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!mx:example.com", nil, map[string]string{bot: "Bot", "@a:example.org": "A"})
	row := r.add(store.NewRoomRequest{Action: "invite", Status: store.RequestConfirmed, TargetKind: "matrix", Target: "@carol:example.org", RoomID: "!mx:example.com"})
	r.tick()
	got := r.wantRow(row.ID, "done", "")
	if str(got.RoomID) != "!mx:example.com" || len(r.syn.Invites()) != 1 || r.syn.Invites()[0].UserID != "@carol:example.org" {
		t.Errorf("row %+v invites %+v", got, r.syn.Invites())
	}
}

func TestInvite_RefusalsFail(t *testing.T) {
	r := newRig(t)
	gone := r.add(store.NewRoomRequest{Action: "invite", Status: store.RequestConfirmed, TargetKind: "matrix", Target: "@carol:example.org", RoomID: "!gone:example.com"})
	r.tick()
	r.wantRow(gone.ID, "failed", "matrix_error: not_found")
}

func TestInvite_ServerErrorRetriesAndAlreadyThereIsDone(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!mx:example.com", nil, map[string]string{bot: "Bot"})
	row := r.add(store.NewRoomRequest{Action: "invite", Status: store.RequestConfirmed, TargetKind: "matrix", Target: "@carol:example.org", RoomID: "!mx:example.com"})
	r.syn.FailNext("invite", 500, 0)
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	r.tick()
	r.wantRow(row.ID, "done", "")
	if len(r.syn.Invites()) != 1 {
		t.Errorf("invites = %+v", r.syn.Invites())
	}
}

func TestAccept_GoesThroughOutbox(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!req:example.com", nil, map[string]string{bot: "Bot", ghost: "Jane"})
	r.room("!req:example.com", "dm", "join", true)
	row := r.add(store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!req:example.com"})
	r.tick()
	got := r.wantRow(row.ID, "done", "")
	if str(got.RoomID) != "!req:example.com" {
		t.Errorf("room = %v", got.RoomID)
	}
	rows := r.outbound()
	if len(rows) != 1 {
		t.Fatalf("outbound = %+v", rows)
	}
	o := rows[0]
	if o.RoomID != "!req:example.com" || o.Kind != "notice" || o.EventType != "com.beeper.accept_message_request" || o.Body != "" ||
		o.Status != "pending" || o.TxnID != "kmc-d"+itoa(row.ID)+"-1" {
		t.Errorf("row = %+v", o)
	}
	if r.m.sends.Load() != 0 || len(r.syn.Sent("!req:example.com")) != 0 {
		t.Error("roomreq posted itself")
	}
	// The same request run again queues nothing twice.
	r.exec("UPDATE room_requests SET status = 'confirmed' WHERE id = $1", row.ID)
	r.tick()
	r.wantRow(row.ID, "done", "")
	if n := len(r.outbound()); n != 1 {
		t.Errorf("%d outbound rows after the second run", n)
	}
}

func TestAccept_JoinsAnInviteAndWaitsForTheSync(t *testing.T) {
	r := newRig(t)
	r.syn.AddRoom("!req:example.com", nil, map[string]string{ghost: "Jane"})
	r.syn.Invite("!req:example.com", ghost)
	r.room("!req:example.com", "dm", "invite", true)
	row := r.add(store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!req:example.com"})
	r.exec("UPDATE room_requests SET decided_at = now() WHERE id = $1", row.ID)
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	if r.syn.Membership("!req:example.com", bot) != "join" || len(r.outbound()) != 0 {
		t.Errorf("membership %q, %d outbound rows", r.syn.Membership("!req:example.com", bot), len(r.outbound()))
	}
	r.exec("UPDATE rooms SET membership = 'join' WHERE room_id = '!req:example.com'")
	r.tick()
	r.wantRow(row.ID, "done", "")
	if len(r.outbound()) != 1 {
		t.Errorf("outbound = %+v", r.outbound())
	}
}

func TestAccept_NeverJoinedGivesUp(t *testing.T) {
	r := newRig(t)
	r.room("!req:example.com", "dm", "invite", true)
	row := r.add(store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!req:example.com"})
	r.exec("UPDATE room_requests SET decided_at = now() - interval '11 minutes' WHERE id = $1", row.ID)
	r.tick()
	r.wantRow(row.ID, "failed", "join_timeout")
}

func TestAccept_NotAMessageRequestIsDone(t *testing.T) {
	r := newRig(t)
	r.room("!plain:example.com", "dm", "join", false)
	row := r.add(store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!plain:example.com"})
	r.tick()
	r.wantRow(row.ID, "done", "not_a_message_request")
	if len(r.outbound()) != 0 {
		t.Error("an accept was queued for a room that is no message request")
	}
}

func TestAccept_RoomLeftFails(t *testing.T) {
	r := newRig(t)
	r.room("!left:example.com", "dm", "leave", true)
	row := r.add(store.NewRoomRequest{Action: "accept", Status: store.RequestConfirmed, RoomID: "!left:example.com"})
	r.tick()
	r.wantRow(row.ID, "failed", "room_left")
}

// TestNothingHappensBeforeApproval: every state before the owner's decision, and the rejected
// one, make no changing call on the bridge or the homeserver.
func TestNothingHappensBeforeApproval(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	r.room("!mx:example.com", "matrix", "join", false)
	r.room("!req:example.com", "dm", "invite", true)
	r.syn.AddRoom("!mx:example.com", nil, map[string]string{bot: "Bot"})
	r.syn.AddRoom("!req:example.com", nil, map[string]string{ghost: "Jane"})
	r.syn.Invite("!req:example.com", ghost)
	r.br.Search["Jane"] = []map[string]any{{"id": "100", "name": "Jane"}, {"id": "101", "name": "Jane"}}
	r.br.DMs["100"] = map[string]any{"id": "100", "dm_room_mxid": "!portal:example.com"}
	r.mustAsk(Input{Action: "open", Target: "100"})
	r.mustAsk(Input{Action: "open", Target: "@carol:example.org"})
	r.mustAsk(Input{Action: "open", Target: "Jane"}) // resolves to candidates
	r.mustAsk(Input{Action: "invite", Target: "@carol:example.org", RoomID: "!mx:example.com"})
	r.mustAsk(Input{Action: "accept", RoomID: "!req:example.com"})
	rejected := r.mustAsk(Input{Action: "open", Target: "200"})
	if err := Decide(t.Context(), r.p, parseID(t, rejected.ID), false, nil, "owner"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.tick()
	}
	if n := r.m.changed(); n != 0 {
		t.Errorf("%d changing calls on Matrix", n)
	}
	if len(r.syn.Created()) != 0 || len(r.syn.Invites()) != 0 || r.syn.Membership("!req:example.com", bot) != "invite" {
		t.Error("Synapse saw a change")
	}
	for _, call := range r.br.Calls() {
		if call != "POST /v3/search_users" {
			t.Errorf("bridge call %q", call)
		}
	}
	rows, _ := store.RoomRequests(t.Context(), r.p, "")
	for _, row := range rows {
		if row.Status == "working" || row.Status == "creating" || row.Status == "done" || row.Status == "confirmed" {
			t.Errorf("request %d is %s without a decision", row.ID, row.Status)
		}
	}
}

func TestExecute_OnlyAfterDecision(t *testing.T) {
	r := newRig(t)
	r.permit(agentName)
	out := r.mustAsk(Input{Action: "open", Target: "@carol:example.org"})
	r.tick()
	r.wantRow(parseID(t, out.ID), "pending_confirmation", "")
	if err := Decide(t.Context(), r.p, parseID(t, out.ID), true, nil, "owner"); err != nil {
		t.Fatal(err)
	}
	r.tick()
	r.wantRow(parseID(t, out.ID), "done", "")
	if len(r.syn.Created()) != 1 {
		t.Errorf("%d rooms", len(r.syn.Created()))
	}
}

func TestAuthError_StopsAndKeepsTheRequest(t *testing.T) {
	r := newRig(t)
	r.syn.RevokeToken()
	row := r.add(store.NewRoomRequest{Action: "invite", Status: store.RequestConfirmed, TargetKind: "matrix", Target: "@carol:example.org", RoomID: "!mx:example.com"})
	open := r.add(matrixOpen("@carol:example.org"))
	err := r.worker.tick(t.Context())
	if !errors.Is(err, contract.ErrMatrixAuth) {
		t.Fatalf("err = %v", err)
	}
	r.wantRow(row.ID, "confirmed", "")
	if got := r.get(open.ID).Status; got != "confirmed" {
		t.Errorf("the open request is %s", got)
	}
}

func TestRun_StopsWithTheContext(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.worker.Run(ctx) }()
	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

// A 429 with Retry-After made no room: the request waits and is made once, later.
func TestOpenMatrix_RetryAfterWaitsAndRetries(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	r.worker.now = func() time.Time { return now }
	r.syn.FailNext("createRoom", 429, 2*time.Second)
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	now = now.Add(time.Second)
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	if r.m.creates.Load() != 1 {
		t.Errorf("createRoom called %d times before Retry-After", r.m.creates.Load())
	}
	now = now.Add(2 * time.Second)
	r.tick()
	r.wantRow(row.ID, "done", "")
	if len(r.syn.Created()) != 1 || r.m.creates.Load() != 2 {
		t.Errorf("%d rooms, %d calls", len(r.syn.Created()), r.m.creates.Load())
	}
}

func TestOpenMatrix_429WithoutRetryAfterWaitsAndRetries(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	r.worker.now = func() time.Time { return now }
	r.syn.FailNext("createRoom", 429, 0)
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "confirmed", "")
	r.tick()
	if r.m.creates.Load() != 1 {
		t.Errorf("tried again at once: %d calls", r.m.creates.Load())
	}
	now = now.Add(rateLimitWait + time.Second)
	r.tick()
	r.wantRow(row.ID, "done", "")
	if len(r.syn.Created()) != 1 {
		t.Errorf("%d rooms", len(r.syn.Created()))
	}
}

// A 503 with Retry-After may come from a proxy after the room was made: no second room.
func TestOpenMatrix_503WithRetryAfterIsNotRepeated(t *testing.T) {
	r := newRig(t)
	r.syn.DropNextResponse("createRoom") // the room exists, the caller sees no answer
	row := r.add(matrixOpen("@carol:example.org"))
	r.tick()
	r.wantRow(row.ID, "failed", "unclear")
	r.syn.FailNext("createRoom", 503, 3*time.Second)
	again := r.add(matrixOpen("@dave:example.org"))
	r.tick()
	r.wantRow(again.ID, "failed", "unclear")
	r.tick()
	if r.m.creates.Load() != 2 || len(r.syn.Created()) != 1 {
		t.Errorf("%d calls, %d rooms", r.m.creates.Load(), len(r.syn.Created()))
	}
}
