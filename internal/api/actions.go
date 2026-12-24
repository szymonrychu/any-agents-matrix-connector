package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

type allowBody struct {
	Seen     string             `json:"seen"`
	AgentRef *contract.AgentRef `json:"agentRef"`
	Trigger  string             `json:"trigger"`
}

func changed(item any) *apiError {
	e := fail(http.StatusConflict, "changed", "The chat or request looks different from what was shown. Nothing was done.")
	e.Item = item
	return e
}

// agentState asks kagent about one agent: known, and ready.
func (s *Server) agentState(rq *req, ref string) (known, ready bool, err error) {
	list, lerr := s.d.Kagent.ListAgents(rq.ctx)
	if lerr != nil {
		return false, false, fail(http.StatusServiceUnavailable, "kagent_unavailable", "kagent could not be asked. Nothing was done.")
	}
	for _, a := range list {
		if a.Ref.String() == ref {
			return true, a.Ready, nil
		}
	}
	return false, false, nil
}

// alreadyAllowed tells whether an allow would change nothing: the rule of the chat is there and
// the call names nothing that differs.
func alreadyAllowed(snap *settings.Snapshot, roomID, agent, trigger string) bool {
	has := slices.ContainsFunc(snap.Rules(), func(r store.AccessRule) bool { return r.List == "allow" && r.Kind == "room" && r.Value == roomID })
	rs := snap.Room(roomID)
	return has && (agent == "" || deref(rs.Agent) == agent) && (trigger == "" || deref(rs.Trigger) == trigger)
}

func (s *Server) allow(rq *req) error {
	var body allowBody
	if err := readJSON(rq.r, &body, false); err != nil {
		return err
	}
	if body.Seen == "" {
		return fail(http.StatusBadRequest, "bad_request", "seen is required.")
	}
	trigger := ""
	switch body.Trigger {
	case "":
	case "All":
		trigger = "all"
	case "Mention":
		trigger = "mention"
	default:
		return fail(http.StatusBadRequest, "bad_request", "trigger is All or Mention.")
	}
	agent := ""
	if body.AgentRef != nil {
		if _, err := contract.ParseAgentRef(body.AgentRef.String()); err != nil {
			return fail(http.StatusBadRequest, "bad_request", "agentRef is not a namespace and a name.")
		}
		agent = body.AgentRef.String()
	}
	it, room, err := s.chatItemOf(rq, rq.r.PathValue("id"))
	if err != nil {
		return err
	}
	if roomactions.Never(room) {
		return fail(http.StatusConflict, "chat_never", "This chat is never answered, whatever a rule says.")
	}
	snap, err := s.d.Settings.Current(rq.ctx)
	if err != nil {
		return writeFailure(err)
	}
	if err := s.sessionLimits(rq.ctx, rq.actor, snap, room.RoomID, nil); err != nil {
		return asError(err)
	}
	if body.Seen != it.Seen && !alreadyAllowed(snap, room.RoomID, agent, trigger) {
		return changed(it)
	}
	if agent != "" {
		known, _, err := s.agentState(rq, agent)
		if err != nil {
			return err
		}
		if !known {
			return fail(http.StatusUnprocessableEntity, "agent_missing", "That agent does not exist in kagent.")
		}
	}
	res, err := s.actions.Allow(rq.ctx, room, roomactions.AllowOpts{Agent: agent, Trigger: trigger, Note: "allowed over the API"})
	switch {
	case errors.Is(err, roomactions.ErrNever):
		return fail(http.StatusConflict, "chat_never", "This chat is never answered, whatever a rule says.")
	case errors.Is(err, roomactions.ErrBadRule):
		return fail(http.StatusBadRequest, "bad_request", "That chat id cannot be a rule.")
	case err != nil:
		return writeFailure(err)
	case res == roomactions.NoAgent:
		return fail(http.StatusUnprocessableEntity, "no_agent", "Neither the call, the chat nor the connector names an agent.")
	}
	result := "Allowed"
	switch res {
	case roomactions.StillBlocked:
		result = "StillBlocked"
	case roomactions.AllowedAccepting:
		result = "AllowedAccepting"
	}
	if res != roomactions.StillBlocked {
		if fresh, err := s.d.Settings.Current(rq.ctx); err == nil {
			if eff, ok := fresh.EffectiveAgent(room.RoomID); ok {
				if known, ready, err := s.agentState(rq, eff); err == nil && known && !ready {
					result = "AllowedAgentNotReady"
				}
			}
		}
	}
	return s.answer(rq, "allow", room.RoomID, result)
}

func (s *Server) answer(rq *req, action, id, result string) error {
	s.log.Info("api action", "action", action, "id", id, "result", result, "actor", rq.actor.by(), "client", rq.actor.client)
	out := map[string]any{"result": result}
	switch action {
	case "allow", "block":
		it, _, err := s.chatItemOf(rq, id)
		if err != nil {
			return err
		}
		out["item"] = it
	default:
		row, err := s.requestOf(rq)
		if err != nil {
			return err
		}
		titles, err := s.titles(rq)
		if err != nil {
			return writeFailure(err)
		}
		out["item"] = s.requestItem(rq, row, titles)
	}
	writeJSON(rq.w, http.StatusOK, out)
	return nil
}

func asError(err error) error {
	var e *apiError
	if errors.As(err, &e) {
		return e
	}
	return writeFailure(err)
}

func (s *Server) block(rq *req) error {
	var body struct {
		Seen string `json:"seen"`
	}
	if err := readJSON(rq.r, &body, true); err != nil {
		return err
	}
	it, room, err := s.chatItemOf(rq, rq.r.PathValue("id"))
	if err != nil {
		return err
	}
	snap, err := s.d.Settings.Current(rq.ctx)
	if err != nil {
		return writeFailure(err)
	}
	blocked := slices.ContainsFunc(snap.Rules(), func(r store.AccessRule) bool { return r.List == "deny" && r.Kind == "room" && r.Value == room.RoomID })
	if body.Seen != "" && body.Seen != it.Seen && !blocked {
		return changed(it)
	}
	switch err := s.actions.Block(rq.ctx, room, "blocked over the API"); {
	case errors.Is(err, roomactions.ErrNever):
		return fail(http.StatusConflict, "chat_never", "This chat is never answered, whatever a rule says.")
	case errors.Is(err, roomactions.ErrBadRule):
		return fail(http.StatusBadRequest, "bad_request", "That chat id cannot be a rule.")
	case err != nil:
		return writeFailure(err)
	}
	return s.answer(rq, "block", room.RoomID, "Blocked")
}

func (s *Server) decide(approve bool) func(*req) error {
	return func(rq *req) error {
		var body struct {
			Seen string `json:"seen"`
			Pick string `json:"pick"`
		}
		if err := readJSON(rq.r, &body, false); err != nil {
			return err
		}
		if body.Seen == "" || (!approve && body.Pick != "") {
			return fail(http.StatusBadRequest, "bad_request", "seen is required, and pick belongs to approve only.")
		}
		row, err := s.requestOf(rq)
		if err != nil {
			return err
		}
		titles, err := s.titles(rq)
		if err != nil {
			return writeFailure(err)
		}
		current := func() requestItem { return s.requestItem(rq, row, titles) }
		if row.Status != store.RequestPending && row.Status != store.RequestCandidates {
			e := fail(http.StatusConflict, "already_decided", "This request was decided already.")
			e.Item = current()
			return e
		}
		if approve {
			snap, err := s.d.Settings.Current(rq.ctx)
			if err != nil {
				return writeFailure(err)
			}
			if err := s.sessionLimits(rq.ctx, rq.actor, snap, "", &row); err != nil {
				return asError(err)
			}
		}
		if body.Seen != roomactions.RequestToken(row) {
			return changed(current())
		}
		if approve && row.Status == store.RequestCandidates &&
			!slices.ContainsFunc(roomactions.ParseCandidates(row.Candidates), func(c roomactions.Candidate) bool { return body.Pick != "" && c.Value() == body.Pick }) {
			return fail(http.StatusUnprocessableEntity, "bad_pick", "Pick one of the candidates.")
		}
		_, err = s.actions.Decide(rq.ctx, roomactions.Decision{ID: row.ID, Approve: approve, Seen: body.Seen, Pick: body.Pick, By: rq.actor.by()})
		switch {
		case errors.Is(err, roomactions.ErrDecided):
			e := fail(http.StatusConflict, "already_decided", "This request was decided already.")
			e.Item = current()
			return e
		case errors.Is(err, roomactions.ErrChanged):
			return changed(current())
		case errors.Is(err, roomactions.ErrGone):
			return fail(http.StatusNotFound, "request_unknown", "That request is not known.")
		case err != nil:
			return writeFailure(err)
		}
		result := "Rejected"
		if approve {
			result = "Approved"
		}
		return s.answer(rq, map[bool]string{true: "approve", false: "reject"}[approve], itoa(row.ID), result)
	}
}
