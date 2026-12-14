package admin

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/prompt"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

const settingsHome = prefix + "/settings"

type agentRow struct {
	Ref, Description, Status string
	MayRequestRooms          bool
}

type settingsPage struct {
	AgentsOK        bool
	DefaultAgent    string
	DefaultStatus   string
	Choices         []AgentChoice
	Preamble        string
	DefaultPreamble string
	Agents          []agentRow
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	global, err := store.GetSettings(ctx, s.p)
	if err != nil {
		s.failed(w, r, "settings", err)
		return
	}
	perms, err := s.permissions(ctx)
	if err != nil {
		s.failed(w, r, "permissions", err)
		return
	}
	agents := s.agents(ctx)
	page := settingsPage{
		AgentsOK: agents.OK, DefaultAgent: deref(global.DefaultAgent), Choices: agents.choices(deref(global.DefaultAgent)),
		Preamble: deref(global.Preamble), DefaultPreamble: prompt.DefaultPreamble,
	}
	if page.DefaultAgent != "" {
		page.DefaultStatus = agents.status(page.DefaultAgent)
	}
	listed := map[string]bool{}
	for _, a := range agents.Agents {
		ref := a.Ref.String()
		listed[ref] = true
		page.Agents = append(page.Agents, agentRow{Ref: ref, Description: safe(a.Description), Status: agents.status(ref), MayRequestRooms: perms[ref]})
	}
	// An agent that has the right but is not in kagent's list (or the list is away) is still shown,
	// so that the right can be taken away.
	for ref, may := range perms {
		if !listed[ref] {
			page.Agents = append(page.Agents, agentRow{Ref: ref, Status: agents.status(ref), MayRequestRooms: may})
		}
	}
	sortAgentRows(page.Agents)
	s.render(w, r, http.StatusOK, "settings", "settings", "Settings", page)
}

func (s *Server) permissions(ctx context.Context) (map[string]bool, error) {
	rows, err := s.p.Query(ctx, "SELECT agent, may_request_rooms FROM agent_permissions")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var agent string
	var may bool
	_, err = pgx.ForEachRow(rows, []any{&agent, &may}, func() error { out[agent] = may; return nil })
	return out, err
}

func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	ctx := r.Context()
	var patch store.SettingsPatch
	key := "saved"
	if !r.PostForm.Has("default_agent") && !r.PostForm.Has("preamble") {
		back(w, r, settingsHome, "nothing_to_save")
		return
	}
	if r.PostForm.Has("default_agent") {
		global, err := store.GetSettings(ctx, s.p)
		if err != nil {
			s.failed(w, r, "settings", err)
			return
		}
		agent, k, warn := s.checkAgent(ctx, r.PostForm.Get("default_agent"), deref(global.DefaultAgent), s.onceAgents(ctx))
		if k != "" {
			back(w, r, settingsHome, k)
			return
		}
		patch.DefaultAgent = store.Put(agent)
		if warn != "" {
			key = warn
		}
	}
	if r.PostForm.Has("preamble") {
		text := r.PostForm.Get("preamble")
		if strings.TrimSpace(text) == "" {
			text = ""
		} else if err := checkTemplate(text); err != nil {
			back(w, r, settingsHome, "rule_bad_template")
			return
		}
		patch.Preamble = store.Put(text)
		key = "preamble_saved"
	}
	if _, err := store.SetSettings(ctx, s.p, patch); err != nil {
		s.failed(w, r, "save settings", err)
		return
	}
	back(w, r, settingsHome, key)
}

func (s *Server) handlePermission(w http.ResponseWriter, r *http.Request) {
	if !s.form(w, r) {
		return
	}
	ctx := r.Context()
	ref, err := contract.ParseAgentRef(r.PathValue("ns") + "/" + r.PathValue("name"))
	on, known := onOff[r.PostForm.Get("allow")]
	if err != nil || !known {
		back(w, r, settingsHome, "permission_bad")
		return
	}
	// The right is given only to an agent that exists; it can always be taken away.
	if on {
		switch s.agents(ctx).status(ref.String()) {
		case agentUnknown:
			back(w, r, settingsHome, "agent_unavailable")
			return
		case agentMissing:
			back(w, r, settingsHome, "agent_missing")
			return
		}
	}
	if err := store.SetAgentPermission(ctx, s.p, ref.String(), on); err != nil {
		s.failed(w, r, "permission", err)
		return
	}
	s.log.Info("agent permission", "agent", ref.String(), "may_request_rooms", on, "by", subjectOf(r))
	if on {
		back(w, r, settingsHome, "permission_on")
	} else {
		back(w, r, settingsHome, "permission_off")
	}
}

func sortAgentRows(rows []agentRow) {
	slices.SortFunc(rows, func(a, b agentRow) int { return strings.Compare(a.Ref, b.Ref) })
}
