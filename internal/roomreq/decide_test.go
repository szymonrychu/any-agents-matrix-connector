package roomreq

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func itoa(id int64) string { return strconv.FormatInt(id, 10) }

func parseID(t *testing.T, s string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(strings.TrimPrefix(s, "r"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ptr(i int) *int { return &i }

func TestDecide_ApproveAndReject(t *testing.T) {
	r := newRig(t)
	a := r.add(store.NewRoomRequest{Status: store.RequestPending, TargetKind: "facebook", Target: "100"})
	b := r.add(store.NewRoomRequest{Status: store.RequestPending, TargetKind: "facebook", Target: "101"})
	if err := Decide(t.Context(), r.p, a.ID, true, nil, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	got := r.wantRow(a.ID, "confirmed", "")
	if got.DecidedAt == nil || str(got.DecidedBy) != "owner@example.com" {
		t.Errorf("row = %+v", got)
	}
	if err := Decide(t.Context(), r.p, b.ID, false, nil, "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	r.wantRow(b.ID, "rejected", "owner_declined")
	for _, approve := range []bool{true, false} {
		if err := Decide(t.Context(), r.p, a.ID, approve, nil, "owner"); !errors.Is(err, ErrNotWaiting) {
			t.Errorf("a decided request was decided again: %v", err)
		}
	}
	r.wantRow(a.ID, "confirmed", "")
}

func TestDecide_OnlyWaitingRequests(t *testing.T) {
	r := newRig(t)
	for _, status := range []string{store.RequestResolving, store.RequestConfirmed, store.RequestCreating, store.RequestWorking, store.RequestDone, store.RequestFailed, store.RequestRejected} {
		row := r.add(store.NewRoomRequest{Status: status, TargetKind: "facebook", Target: "100"})
		if err := Decide(t.Context(), r.p, row.ID, true, nil, "owner"); !errors.Is(err, ErrNotWaiting) {
			t.Errorf("%s: err = %v", status, err)
		}
		r.wantRow(row.ID, status, "")
	}
	if err := Decide(t.Context(), r.p, 99999, true, nil, "owner"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: err = %v", err)
	}
}

func TestDecide_CandidatePick(t *testing.T) {
	r := newRig(t)
	cands := json.RawMessage(`[{"user_id":null,"display_name":"Jane A","facebook_id":"100"},{"user_id":"@jane:example.org","display_name":"Jane B","facebook_id":null},{"user_id":null,"display_name":"Nobody","facebook_id":null}]`)
	mk := func() store.RoomRequest {
		return r.add(store.NewRoomRequest{Status: store.RequestCandidates, TargetKind: "name", Target: "Jane", Candidates: cands})
	}
	row := mk()
	for _, c := range []*int{nil, ptr(-1), ptr(3), ptr(2)} {
		if err := Decide(t.Context(), r.p, row.ID, true, c, "owner"); !errors.Is(err, ErrBadCandidate) {
			t.Errorf("candidate %v: err = %v", c, err)
		}
	}
	r.wantRow(row.ID, "candidates", "")
	if err := Decide(t.Context(), r.p, row.ID, true, ptr(0), "owner"); err != nil {
		t.Fatal(err)
	}
	got := r.wantRow(row.ID, "confirmed", "")
	if str(got.TargetKind) != "facebook" || str(got.Target) != "100" || str(got.DisplayName) != "Jane A" {
		t.Errorf("row = %+v", got)
	}
	m := mk()
	if err := Decide(t.Context(), r.p, m.ID, true, ptr(1), "owner"); err != nil {
		t.Fatal(err)
	}
	got = r.wantRow(m.ID, "confirmed", "")
	if str(got.TargetKind) != "matrix" || str(got.Target) != "@jane:example.org" {
		t.Errorf("row = %+v", got)
	}
	rej := mk()
	if err := Decide(t.Context(), r.p, rej.ID, false, nil, "owner"); err != nil {
		t.Fatal(err)
	}
	r.wantRow(rej.ID, "rejected", "owner_declined")
}

func TestDecide_PickOnlyForCandidates(t *testing.T) {
	r := newRig(t)
	row := r.add(store.NewRoomRequest{Status: store.RequestPending, TargetKind: "facebook", Target: "100"})
	if err := Decide(t.Context(), r.p, row.ID, true, ptr(0), "owner"); !errors.Is(err, ErrBadCandidate) {
		t.Errorf("err = %v", err)
	}
	r.wantRow(row.ID, "pending_confirmation", "")
}
