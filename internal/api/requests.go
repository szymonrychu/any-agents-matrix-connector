package api

import (
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

var requestStates = map[string]string{
	store.RequestPending: "PendingConfirmation", store.RequestCandidates: "Candidates", store.RequestResolving: "Resolving",
	store.RequestConfirmed: "Confirmed", store.RequestCreating: "Creating", store.RequestWorking: "Working",
	store.RequestDone: "Done", store.RequestFailed: "Failed", store.RequestRejected: "Rejected",
}

var requestGroups = map[string][]string{
	"waiting":  {store.RequestPending, store.RequestCandidates},
	"running":  {store.RequestResolving, store.RequestConfirmed, store.RequestCreating, store.RequestWorking},
	"finished": {store.RequestDone, store.RequestFailed, store.RequestRejected},
}

type candidateJSON struct {
	Pick       string  `json:"pick"`
	Name       string  `json:"name"`
	UserID     *string `json:"userID"`
	FacebookID *string `json:"facebookID"`
}

type requestNames struct {
	Target     *string         `json:"target"`
	TargetKind *string         `json:"targetKind"`
	ChatTitle  *string         `json:"chatTitle"`
	Candidates []candidateJSON `json:"candidates"`
}

type requestItem struct {
	ID        int64              `json:"id"`
	Action    string             `json:"action"`
	State     string             `json:"state"`
	Reason    *string            `json:"reason"`
	AgentRef  *map[string]string `json:"agentRef"`
	RoomID    *string            `json:"roomID"`
	CreatedAt time.Time          `json:"createdAt"`
	DecidedAt *time.Time         `json:"decidedAt"`
	DecidedBy *string            `json:"decidedBy"`
	Names     requestNames       `json:"names"`
	Seen      string             `json:"seen"`
}

func (s *Server) requestItem(rq *req, r store.RoomRequest, titles map[string]string) requestItem {
	it := requestItem{ID: r.ID, Action: capital(r.Action), State: requestStates[r.Status], Reason: namePtr(deref(r.Reason)), RoomID: r.RoomID,
		CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt, DecidedBy: r.DecidedBy, Seen: roomactions.RequestToken(r),
		Names: requestNames{Candidates: []candidateJSON{}}}
	if it.State == "" {
		it.State = "Unknown"
	}
	if r.Agent != nil {
		it.AgentRef = agentRef(*r.Agent)
	}
	target := deref(r.DisplayName)
	if target == "" {
		target = deref(r.Target)
	}
	it.Names.Target = namePtr(target)
	if r.TargetKind != nil {
		k := capital(*r.TargetKind)
		it.Names.TargetKind = &k
	}
	if r.RoomID != nil {
		if t, ok := titles[*r.RoomID]; ok {
			it.Names.ChatTitle = namePtr(t)
		}
	}
	for _, c := range roomactions.ParseCandidates(r.Candidates) {
		if c.Value() != "" {
			it.Names.Candidates = append(it.Names.Candidates, candidateJSON{Pick: c.Value(), Name: name(c.DisplayName), UserID: namePtr(deref(c.UserID)), FacebookID: namePtr(deref(c.FacebookID))})
		}
	}
	return it
}

func (s *Server) titles(rq *req) (map[string]string, error) {
	rooms, err := store.ListRooms(rq.ctx, s.d.Pool)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rooms))
	for _, r := range rooms {
		t := r.RoomID
		for _, c := range []*string{r.Name, r.Alias} {
			if c != nil && *c != "" {
				t = *c
				break
			}
		}
		out[r.RoomID] = t
	}
	return out, nil
}

func (s *Server) listRequests(rq *req) error {
	state := rq.r.URL.Query().Get("state")
	if state == "" {
		state = "waiting"
	}
	limit, err := limitOf(rq.r)
	if err != nil {
		return err
	}
	var before int64
	if c := rq.r.URL.Query().Get("cursor"); c != "" {
		if before, err = strconv.ParseInt(c, 10, 64); err != nil || before < 1 {
			return fail(http.StatusBadRequest, "bad_request", "The cursor is not one this API gave.")
		}
	}
	group, ok := requestGroups[state]
	if !ok && state != "all" {
		return fail(http.StatusBadRequest, "bad_request", "state is waiting, running, finished or all.")
	}
	all, err := store.RoomRequests(rq.ctx, s.d.Pool, "")
	if err != nil {
		return writeFailure(err)
	}
	titles, err := s.titles(rq)
	if err != nil {
		return writeFailure(err)
	}
	slices.Reverse(all)
	items := []requestItem{}
	var next *string
	for _, r := range all {
		if (before > 0 && r.ID >= before) || (state != "all" && !slices.Contains(group, r.Status)) {
			continue
		}
		if len(items) == limit {
			c := strconv.FormatInt(items[limit-1].ID, 10)
			next = &c
			break
		}
		items = append(items, s.requestItem(rq, r, titles))
	}
	writeJSON(rq.w, http.StatusOK, map[string]any{"items": items, "nextCursor": next})
	return nil
}

func (s *Server) requestOf(rq *req) (store.RoomRequest, error) {
	id, err := strconv.ParseInt(rq.r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return store.RoomRequest{}, fail(http.StatusNotFound, "request_unknown", "That request is not known.")
	}
	row, err := store.RoomRequestByID(rq.ctx, s.d.Pool, id)
	if err != nil {
		return store.RoomRequest{}, writeFailure(err)
	}
	if row == nil {
		return store.RoomRequest{}, fail(http.StatusNotFound, "request_unknown", "That request is not known.")
	}
	return *row, nil
}

func (s *Server) getRequest(rq *req) error {
	row, err := s.requestOf(rq)
	if err != nil {
		return err
	}
	titles, err := s.titles(rq)
	if err != nil {
		return writeFailure(err)
	}
	writeJSON(rq.w, http.StatusOK, s.requestItem(rq, row, titles))
	return nil
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
