package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/roomreq"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

const requestsHome = prefix + "/requests"

// candidate is a person the bridge found for a name, as the worker stored it.
type candidate struct {
	UserID      *string `json:"user_id"`
	DisplayName string  `json:"display_name"`
	FacebookID  *string `json:"facebook_id"`
}

// value is what the form carries for the person: the Facebook id when there is one, else the
// Matrix id, in the order roomreq.Decide uses to pick the person.
func (c candidate) value() string {
	if id := deref(c.FacebookID); id != "" {
		return id
	}
	return deref(c.UserID)
}

type candidateView struct{ Value, Name, UserID, FacebookID string }

type requestRow struct {
	ID         int64
	What       string
	Agent      string
	State      string
	Class      string // wait, run, ok or no
	Note       string
	Seen       string
	Candidates []candidateView
	Waiting    bool
	Created    time.Time
	Room       string
	RoomTitle  string
	Who        string
}

type requestsPage struct {
	Waiting, Running, Finished []requestRow
}

// requestToken says what the owner was shown of a request. The decision carries it, and a request
// that looks different by then is not decided.
func requestToken(r store.RoomRequest) string {
	return requestHash(r.Status, r.Action, deref(r.TargetKind), deref(r.Target), deref(r.DisplayName), deref(r.RoomID), deref(r.Agent), string(r.Candidates))
}

// requestHash is a short fingerprint of what a form showed.
func requestHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func personOf(r store.RoomRequest) string {
	if n := deref(r.DisplayName); n != "" {
		return safe(n)
	}
	return safe(deref(r.Target))
}

func (s *Server) describe(r store.RoomRequest, titles map[string]string) requestRow {
	room := deref(r.RoomID)
	title := titles[room]
	if title == "" {
		title = room
	}
	row := requestRow{ID: r.ID, Agent: safe(deref(r.Agent)), Created: r.CreatedAt, Room: room, RoomTitle: title, Seen: requestToken(r)}
	person := personOf(r)
	switch deref(r.TargetKind) {
	case "facebook":
		row.Who = "Facebook id " + safe(deref(r.Target))
	default:
		row.Who = safe(deref(r.Target))
	}
	if person == "" {
		person = "somebody (several people match the name)"
	}
	switch r.Action {
	case "open":
		row.What = "Start a chat with " + person
	case "invite":
		row.What = "Invite " + person + " into the chat " + title
	case "accept":
		row.What = "Accept the message request of the chat " + title
	default:
		row.What = r.Action
	}
	switch r.Status {
	case store.RequestPending:
		row.State, row.Class, row.Waiting = "Waiting for you", "wait", true
	case store.RequestCandidates:
		row.State, row.Class, row.Waiting = "Waiting for you: several people match, pick the right one", "wait", true
		var cands []candidate
		if json.Unmarshal(r.Candidates, &cands) == nil {
			for _, c := range cands {
				if c.value() != "" {
					row.Candidates = append(row.Candidates, candidateView{Value: c.value(), Name: safe(c.DisplayName), UserID: safe(deref(c.UserID)), FacebookID: safe(deref(c.FacebookID))})
				}
			}
		}
	case store.RequestResolving:
		row.State, row.Class = "Looking the person up", "run"
	case store.RequestConfirmed, store.RequestCreating, store.RequestWorking:
		row.State, row.Class = "Approved, being carried out", "run"
	case store.RequestDone:
		row.State, row.Class = "Done", "ok"
	case store.RequestFailed:
		row.State, row.Class = "Failed", "no"
	case store.RequestRejected:
		row.State, row.Class = "Rejected", "no"
	default:
		row.State, row.Class = "In a state this page does not know (code: "+safe(r.Status)+")", "run"
	}
	row.Note = reasonNote(r, person)
	return row
}

// reasonNote explains how a request ended in words for somebody who does not know the code.
func reasonNote(r store.RoomRequest, person string) string {
	reason := deref(r.Reason)
	switch {
	case r.Status == store.RequestFailed && reason == "unclear":
		return "It could not be confirmed whether the chat with " + person + " was made. There may be an empty chat in Matrix: please check in Matrix, and remove it if it is there."
	case r.Status == store.RequestDone && reason == "join_pending":
		return "The chat exists, but the bridge has not invited the bot into it yet. The bot joins by itself when the invite arrives."
	case r.Status == store.RequestDone && reason == "not_a_message_request":
		return "The chat is not a message request (any more), so there was nothing to accept."
	case r.Status == store.RequestFailed && reason == "no_match":
		return "No person with that name was found."
	case r.Status == store.RequestFailed && reason == "bridge_unconfigured":
		return "The Messenger bridge is not set up, so people cannot be looked up."
	case r.Status == store.RequestFailed && reason == "join_timeout":
		return "The bot could not join the chat within 10 minutes."
	case r.Status == store.RequestFailed && reason == "room_left":
		return "The bot is not in that chat any more."
	case r.Status == store.RequestFailed && reason == "room_unknown":
		return "That chat is not known."
	case r.Status == store.RequestRejected && reason == "owner_declined":
		return "You said no."
	case r.Status == store.RequestRejected, r.Status == store.RequestFailed, r.Status == store.RequestDone:
		if code, ok := strings.CutPrefix(reason, "bridge_error: "); ok {
			return "The Messenger bridge answered with an error (code: " + safe(code) + ")."
		}
		if reason != "" {
			return "It ended for a reason this page has no words for (code: " + safe(reason) + ")."
		}
	}
	return ""
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	all, err := store.RoomRequests(ctx, s.p, "")
	if err != nil {
		s.failed(w, r, "requests", err)
		return
	}
	titles, err := s.roomTitles(ctx)
	if err != nil {
		s.failed(w, r, "rooms", err)
		return
	}
	var page requestsPage
	for _, rq := range all {
		row := s.describe(rq, titles)
		switch row.Class {
		case "wait":
			page.Waiting = append(page.Waiting, row)
		case "run":
			page.Running = append(page.Running, row)
		default:
			page.Finished = append(page.Finished, row)
		}
	}
	slices.Reverse(page.Finished)
	if len(page.Finished) > 50 {
		page.Finished = page.Finished[:50]
	}
	s.render(w, r, http.StatusOK, "requests", "requests", "Requests", page)
}

func (s *Server) handleRequestDecide(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.form(w, r) {
			return
		}
		ctx := r.Context()
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id < 1 {
			back(w, r, requestsHome, "req_gone")
			return
		}
		row, err := store.RoomRequestByID(ctx, s.p, id)
		switch {
		case err != nil:
			s.failed(w, r, "request", err)
			return
		case row == nil:
			back(w, r, requestsHome, "req_gone")
			return
		case row.Status != store.RequestPending && row.Status != store.RequestCandidates:
			back(w, r, requestsHome, "req_faster")
			return
		case r.PostForm.Get("seen") != requestToken(*row):
			back(w, r, requestsHome, "req_changed")
			return
		}
		var pick *int
		if approve && row.Status == store.RequestCandidates {
			var cands []candidate
			want := r.PostForm.Get("candidate")
			_ = json.Unmarshal(row.Candidates, &cands)
			i := slices.IndexFunc(cands, func(c candidate) bool { return want != "" && c.value() == want })
			if i < 0 {
				back(w, r, requestsHome, "req_changed")
				return
			}
			pick = &i
		}
		switch err := roomreq.Decide(ctx, s.p, id, approve, pick, subjectOf(r)); {
		case errors.Is(err, roomreq.ErrNotWaiting):
			back(w, r, requestsHome, "req_faster")
		case errors.Is(err, roomreq.ErrNotFound):
			back(w, r, requestsHome, "req_gone")
		case errors.Is(err, roomreq.ErrBadCandidate):
			back(w, r, requestsHome, "req_changed")
		case err != nil:
			s.failed(w, r, "decide", err)
		case approve:
			s.log.Info("room request decided", "request", id, "approved", true, "by", subjectOf(r))
			back(w, r, requestsHome, "req_approved")
		default:
			s.log.Info("room request decided", "request", id, "approved", false, "by", subjectOf(r))
			back(w, r, requestsHome, "req_rejected")
		}
	}
}
