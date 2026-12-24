package admin

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func (w *world) addRequest(n store.NewRoomRequest) int64 {
	w.t.Helper()
	r, err := store.AddRoomRequest(w.t.Context(), w.pool, n)
	if err != nil {
		w.t.Fatal(err)
	}
	return r.ID
}

func (w *world) request(id int64) store.RoomRequest {
	w.t.Helper()
	r, err := store.RoomRequestByID(w.t.Context(), w.pool, id)
	if err != nil || r == nil {
		w.t.Fatalf("request %d: %v", id, err)
	}
	return *r
}

var seenRe = regexp.MustCompile(`name="seen" value="([0-9a-f]+)"`)

func seenOf(t *testing.T, page string) string {
	t.Helper()
	m := seenRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no seen field on the page")
	}
	return m[1]
}

func reqPath(id int64, action string) string {
	return "/matrix/requests/" + strconv.FormatInt(id, 10) + "/" + action
}

func candidates(t *testing.T) json.RawMessage {
	t.Helper()
	b, err := json.Marshal([]map[string]any{
		{"user_id": "@facebook_100:example.com", "display_name": "Sam Same", "facebook_id": "100"},
		{"user_id": "@sam2:example.com", "display_name": "Sam Same", "facebook_id": nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRequests_ApprovePending(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "matrix", Target: alice, DisplayName: "Alice A", Agent: agent1})
	page := w.get("/matrix/requests").Body.String()
	contains(t, page, "Alice A", alice, agent1, "Waiting for you")

	rec := w.post(reqPath(id, "approve"), "seen", seenOf(t, page))
	if got := noticeKey(t, rec); got != "req_approved" {
		t.Fatalf("notice = %q", got)
	}
	r := w.request(id)
	if r.Status != store.RequestConfirmed || r.DecidedBy == nil || *r.DecidedBy != "owner-sub" {
		t.Errorf("request = %+v", r)
	}
}

func TestRequests_Reject(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestCandidates, Candidates: candidates(t), Agent: agent1})
	page := w.get("/matrix/requests").Body.String()
	if got := noticeKey(t, w.post(reqPath(id, "reject"), "seen", seenOf(t, page))); got != "req_rejected" {
		t.Fatalf("notice = %q", got)
	}
	if r := w.request(id); r.Status != store.RequestRejected || r.Reason == nil || *r.Reason != "owner_declined" {
		t.Errorf("request = %+v", r)
	}
}

func TestRequests_CandidatesShowNameAndID(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestCandidates, Candidates: candidates(t), Agent: agent1})
	page := w.get("/matrix/requests").Body.String()
	contains(t, page, "Sam Same", "100", "@sam2:example.com", "@facebook_100:example.com")

	// Approve the second one, by its id.
	rec := w.post(reqPath(id, "approve"), "seen", seenOf(t, page), "candidate", "@sam2:example.com")
	if got := noticeKey(t, rec); got != "req_approved" {
		t.Fatalf("notice = %q", got)
	}
	r := w.request(id)
	if r.Status != store.RequestConfirmed || *r.Target != "@sam2:example.com" || *r.TargetKind != "matrix" {
		t.Errorf("request = %+v", r)
	}
}

func TestRequests_CandidatePickedByFacebookID(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestCandidates, Candidates: candidates(t), Agent: agent1})
	page := w.get("/matrix/requests").Body.String()
	w.post(reqPath(id, "approve"), "seen", seenOf(t, page), "candidate", "100")
	if r := w.request(id); r.Status != store.RequestConfirmed || *r.TargetKind != "facebook" || *r.Target != "100" {
		t.Errorf("request = %+v", r)
	}
}

func TestRequests_NeedsAPickAndAKnownOne(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestCandidates, Candidates: candidates(t), Agent: agent1})
	seen := seenOf(t, w.get("/matrix/requests").Body.String())
	for name, kv := range map[string][]string{
		"none":      {"seen", seen},
		"unknown":   {"seen", seen, "candidate", "@stranger:example.com"},
		"index":     {"seen", seen, "candidate", "0"},
		"no seen":   {"candidate", "100"},
		"empty":     {"seen", seen, "candidate", ""},
		"bad token": {"seen", "deadbeef", "candidate", "100"},
	} {
		rec := w.post(reqPath(id, "approve"), kv...)
		if got := noticeKey(t, rec); got == "req_approved" {
			t.Errorf("%s: approved", name)
		}
		if r := w.request(id); r.Status != store.RequestCandidates {
			t.Fatalf("%s: status = %s", name, r.Status)
		}
	}
}

func TestRequests_ChangedSinceShownIsRefused(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "matrix", Target: alice, DisplayName: "Alice A", Agent: agent1})
	seen := seenOf(t, w.get("/matrix/requests").Body.String())
	// The bridge's answer changes the target while the owner looks at the old one.
	w.exec("UPDATE room_requests SET target = $2, display_name = 'Somebody Else' WHERE id = $1", id, bob)
	rec := w.post(reqPath(id, "approve"), "seen", seen)
	if got := noticeKey(t, rec); got != "req_changed" {
		t.Errorf("notice = %q, want req_changed", got)
	}
	if r := w.request(id); r.Status != store.RequestPending {
		t.Errorf("status = %s, want unchanged", r.Status)
	}
	// Rejecting what changed is refused as well: the owner never decides blind.
	if got := noticeKey(t, w.post(reqPath(id, "reject"), "seen", seen)); got != "req_changed" {
		t.Errorf("reject: notice = %q", got)
	}
	// After a look at the new page it goes.
	w.post(reqPath(id, "approve"), "seen", seenOf(t, w.get("/matrix/requests").Body.String()))
	if r := w.request(id); r.Status != store.RequestConfirmed || *r.Target != bob {
		t.Errorf("request = %+v", r)
	}
}

func TestRequests_SomebodyFaster(t *testing.T) {
	w := newWorld(t)
	id := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "matrix", Target: alice, DisplayName: "Alice A"})
	seen := seenOf(t, w.get("/matrix/requests").Body.String())
	if _, err := store.DecideRoomRequest(t.Context(), w.pool, id, false, "elsewhere", nil); err != nil {
		t.Fatal(err)
	}
	rec := w.post(reqPath(id, "approve"), "seen", seen)
	if got := noticeKey(t, rec); got != "req_faster" {
		t.Errorf("notice = %q, want req_faster", got)
	}
	contains(t, w.follow(rec), "was decided before")
	if r := w.request(id); r.Status != store.RequestRejected || *r.DecidedBy != "elsewhere" {
		t.Errorf("request = %+v", r)
	}
	// Moved on by the worker too.
	id2 := w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestConfirmed, TargetKind: "matrix", Target: alice})
	if got := noticeKey(t, w.post(reqPath(id2, "approve"), "seen", "x")); got != "req_faster" && got != "req_changed" {
		t.Errorf("confirmed request: %q", got)
	}
	if got := noticeKey(t, w.post(reqPath(9999, "approve"), "seen", "x")); got != "req_gone" {
		t.Errorf("unknown: %q", got)
	}
	if rec := w.post("/matrix/requests/abc/approve"); rec.Code != http.StatusNotFound && noticeKey(t, rec) != "req_gone" {
		t.Errorf("bad id: %d", rec.Code)
	}
}

func TestRequests_ShowsHowItEnded(t *testing.T) {
	w := newWorld(t)
	w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "facebook", Target: "123", DisplayName: "Unclear Una"})
	w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "facebook", Target: "124", DisplayName: "Pending Pat"})
	w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "facebook", Target: "125", DisplayName: "Joining Jo"})
	w.exec("UPDATE room_requests SET status = 'failed', reason = 'unclear' WHERE display_name = 'Unclear Una'")
	w.exec("UPDATE room_requests SET status = 'done', reason = 'join_pending', room_id = '!x:example.com' WHERE display_name = 'Joining Jo'")
	w.exec("UPDATE room_requests SET status = 'failed', reason = 'no_match' WHERE display_name = 'Pending Pat'")
	page := w.get("/matrix/requests").Body.String()
	contains(t, page, "Unclear Una", "check in Matrix", "Joining Jo", "invite", "Pending Pat", "No person")
}

func TestRequests_PageStates(t *testing.T) {
	w := newWorld(t)
	contains(t, w.get("/matrix/requests").Body.String(), "No requests")
	w.addRequest(store.NewRoomRequest{Action: "accept", Status: store.RequestPending, RoomID: group, Agent: agent1})
	w.addRequest(store.NewRoomRequest{Action: "invite", Status: store.RequestPending, TargetKind: "matrix", Target: bob, RoomID: group, Agent: agent1})
	contains(t, w.get("/matrix/requests").Body.String(), "message request", "invite")
}
