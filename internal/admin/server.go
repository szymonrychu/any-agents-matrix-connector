package admin

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/style.css
var staticFiles embed.FS

// prefix is where the gateway serves the page; it does not rewrite the path.
const prefix = "/matrix"

// policyHeader is the Content-Security-Policy of every response: nothing but our own style sheet
// and our own forms.
const policyHeader = "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

const (
	maxForm      = 64 << 10
	agentsWait   = 5 * time.Second
	timeFormat   = "2006-01-02 15:04 UTC"
	pageTimeouts = 30 * time.Second
)

// Server is the page.
type Server struct {
	p        *pgxpool.Pool
	st       settings.Store
	k        contract.Kagent
	cfg      config.Page
	verifier *Verifier
	actions  roomactions.Env
	pages    map[string]*template.Template
	log      *slog.Logger
	trusted  string // scheme://host of the public address, empty when it cannot be read
}

type subjectKey struct{}

// New returns the page, to be served under /matrix/. It checks the login of every request itself,
// also for the style sheet, and refuses everything when it cannot. k may be nil: the page then
// behaves as if kagent were away.
func New(p *pgxpool.Pool, st settings.Store, k contract.Kagent, cfg config.Page) (http.Handler, error) {
	s := &Server{p: p, st: st, k: k, cfg: cfg, verifier: NewVerifier(cfg), log: slog.Default().With("part", "page"),
		actions: roomactions.Env{Pool: p, Settings: st, Identity: cfg.Identity}}
	var err error
	if s.pages, err = loadPages(); err != nil {
		return nil, err
	}
	u, err := url.Parse(cfg.PublicURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("page: PAGE_PUBLIC_URL must be an http or https address")
	}
	s.trusted = strings.ToLower(u.Scheme + "://" + u.Host)
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+prefix+"/static/", http.StripPrefix(prefix+"/static/", http.FileServerFS(static)))
	s.routes(mux)

	cop := http.NewCrossOriginProtection()
	if err := cop.AddTrustedOrigin(s.trusted); err != nil {
		return nil, fmt.Errorf("page: PAGE_PUBLIC_URL: %w", err)
	}
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.refuse(w, http.StatusForbidden, "That request did not come from this page.")
	}))
	return s.guard(cop.Handler(s.sameOrigin(mux))), nil
}

func (s *Server) routes(mux *http.ServeMux) {
	get := func(path string, h http.HandlerFunc) { mux.HandleFunc("GET "+prefix+path, h) }
	post := func(path string, h http.HandlerFunc) { mux.HandleFunc("POST "+prefix+path, h) }
	get("/{$}", s.handleRooms)
	get("/rooms/{id}", s.handleRoom)
	get("/rules", s.handleRules)
	get("/settings", s.handleSettings)
	get("/messages", s.handleMessages)
	get("/people", s.handlePeople)
	get("/requests", s.handleRequests)
	post("/rooms/{id}/settings", s.handleRoomSettings)
	post("/rooms/{id}/allow", s.handleRoomAllow)
	post("/rooms/{id}/block", s.handleRoomBlock)
	post("/rooms/{id}/unblock", s.handleRoomUnblock)
	post("/rooms/{id}/new-conversation", s.handleNewConversation)
	post("/rules", s.handleRuleAdd)
	get("/rules/{id}/delete", s.handleRuleDeleteAsk)
	post("/rules/{id}/delete", s.handleRuleDelete)
	post("/rules/{id}/preamble", s.handleRulePreamble)
	post("/settings", s.handleSettingsSave)
	post("/agents/{ns}/{name}/permission", s.handlePermission)
	post("/preview", s.handlePreview)
	post("/requests/{id}/approve", s.handleRequestDecide(true))
	post("/requests/{id}/reject", s.handleRequestDecide(false))
}

// guard puts the headers on every response and lets nothing through before the login is checked.
// The page ends up in the browser of the owner next to kagent's own page, which is why nothing
// here ever trusts a header other than the token.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", policyHeader)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				s.log.Error("page panic", "kind", fmt.Sprintf("%T", p))
				s.refuse(w, http.StatusInternalServerError, "Something went wrong. Nothing was shown. Try again.")
			}
		}()
		subject, err := s.verifier.Verify(r)
		switch {
		case errors.Is(err, ErrKeysUnavailable):
			s.log.Warn("login refused: keys unavailable")
			s.refuse(w, http.StatusServiceUnavailable, "The login cannot be checked right now. Nothing is shown until it can. Try again in a minute.")
			return
		case err != nil:
			s.refuse(w, http.StatusUnauthorized, "You are not signed in, or your account may not use this page.")
			return
		}
		if r.URL.Path != prefix && !strings.HasPrefix(r.URL.Path, prefix+"/") {
			s.refuse(w, http.StatusNotFound, "There is nothing here.")
			return
		}
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), subjectKey{}, subject), pageTimeouts)
		ctx = settings.WithActor(ctx, settings.Actor{By: subject, From: "page"})
		defer cancel()
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// sameOrigin refuses a post whose Origin is not the public address of the page (scheme, host and
// port), whatever Sec-Fetch-Site says and whatever Host the request carries.
func (s *Server) sameOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			// The login comes with a cookie at the gateway, so a forged form would carry it. Browsers
			// send one of these two headers on a post; a post without both is not from a browser.
			if r.Header.Get("Origin") == "" && r.Header.Get("Sec-Fetch-Site") == "" {
				s.refuse(w, http.StatusForbidden, "That request did not come from this page.")
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" && strings.ToLower(origin) != s.trusted {
				s.refuse(w, http.StatusForbidden, "That request did not come from this page.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func subjectOf(r *http.Request) string {
	subject, _ := r.Context().Value(subjectKey{}).(string)
	return subject
}

// refuse answers with a bare page that names nothing of the data.
func (s *Server) refuse(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>Chat page</title><p>%s</p>\n", template.HTMLEscapeString(text))
}

// notice is the line at the top of a page after a change. Only a key from a closed list travels
// in the address, never text, so that a link cannot put words in the owner's mind.
type notice struct {
	Good bool
	Text string
}

var notices = map[string]notice{
	"saved":                     {true, "Saved."},
	"set_in_git":                {false, "This value is set in git. Change it there."},
	"stale":                     {false, "Not saved: the settings of this chat were changed by somebody else (or in another window) after you opened the page. The page now shows what is stored. Check it and save again."},
	"agent_missing":             {false, "Not saved: that agent does not exist in kagent. Pick one from the list."},
	"agent_bad":                 {false, "Not saved: an agent is written as namespace/name, for example agents/helper."},
	"agent_unavailable":         {false, "Not saved: the list of agents cannot be read from the agent system (kagent) right now, so a different agent cannot be checked. Try again in a minute."},
	"agent_not_ready":           {true, "Saved. That agent exists but is not ready yet, so it cannot answer until it is."},
	"trigger_bad":               {false, "Not saved: choose when the bot answers: every message, only when it is mentioned, or the usual."},
	"flag_bad":                  {false, "Not saved: a switch had a value that is not on or off."},
	"aliases_bad":               {false, "Not saved: the names must be 1 to 64 characters each, at most 10, one per line, and contain a letter or a digit."},
	"room_gone":                 {false, "That chat is not known."},
	"allowed":                   {true, "The chat is allowed. The next message in it goes to the agent."},
	"allowed_accept":            {true, "The chat is allowed. It is a message request, so it will be accepted in a moment and the next message goes to the agent."},
	"allow_blocked":             {false, "The rule was added, but the chat is still not let in: a blocking rule or the kind of chat keeps it out. See the rules."},
	"allowed_not_ready":         {true, "The chat is allowed, but its agent is not ready yet, so it cannot answer until it is."},
	"nothing_to_save":           {false, "Nothing was saved: the form had no field to save."},
	"room_never":                {false, "Nothing was changed: this chat is never answered, whatever a rule says."},
	"unblocked":                 {true, "The chat is not blocked by its own rule any more. Whether it is let in now depends on the other rules, as before the block."},
	"rule_changed":              {false, "Nothing changed: the rule is different from what you were shown. Look at it again, then decide."},
	"blocked":                   {true, "The chat is blocked. Nobody in it reaches an agent."},
	"allow_no_agent":            {false, "Not allowed yet: this chat has no agent. Pick an agent for it (or set a default agent under Settings) and allow it again."},
	"new_conversation_done":     {true, "Done. The next message in this chat starts a new conversation, and the agent starts with its current instructions."},
	"new_conversation_none":     {true, "This chat has no conversation at the moment. The next message starts a new one anyway."},
	"new_conversation_run_open": {false, "Not done: a message is being answered (or the agent is waiting for an answer) in this chat right now. Try again when it has finished."},
	"rule_added":                {true, "The rule was added."},
	"rule_exists":               {false, "That rule exists already."},
	"rule_deleted":              {true, "The rule was deleted."},
	"rule_gone":                 {false, "That rule does not exist (any more)."},
	"rule_bad_list":             {false, "Not added: choose whether the rule allows or blocks."},
	"rule_bad_kind":             {false, "Not added: choose what the rule is about (a person, a Facebook id, a chat, a chat address or a display name)."},
	"rule_bad_value":            {false, "Not added: the value does not fit the kind. A person is written @name:server, a Facebook id is digits only, a chat is !id:server, a chat address is #name:server."},
	"rule_bad_display_name":     {false, "Not added: a display name can only block. Anybody can choose any name, so a name must never let somebody in."},
	"rule_bad_template":         {false, "Not saved: the text does not work: a placeholder is wrong or a bracket is missing. Use the preview to see what is wrong."},
	"preamble_saved":            {true, "Saved."},
	"permission_on":             {true, "This agent may now ask the owner for chats."},
	"permission_off":            {true, "This agent may no longer ask for chats."},
	"permission_bad":            {false, "Not changed: that was not a valid agent or switch value."},
	"req_approved":              {true, "Approved. The request goes ahead now."},
	"req_rejected":              {true, "Rejected. Nothing will be opened."},
	"req_faster":                {false, "Nothing changed: this request was decided before you pressed the button (in another window, or it has gone ahead already). The page shows how it stands now."},
	"req_changed":               {false, "Nothing changed: what the request says is different from what you were shown, or you did not pick a person. Look at it again, then decide."},
	"req_gone":                  {false, "That request does not exist."},
}

func noticeFor(r *http.Request) *notice {
	if n, ok := notices[r.URL.Query().Get("n")]; ok {
		return &n
	}
	return nil
}

// back answers a post with 303 to its page, carrying the key of the notice.
func back(w http.ResponseWriter, r *http.Request, path, key string) {
	if _, ok := notices[key]; !ok {
		panic("admin: unknown notice " + key)
	}
	http.Redirect(w, r, path+"?n="+url.QueryEscape(key), http.StatusSeeOther)
}

// view is what every template gets.
type view struct {
	Title   string
	Nav     string
	Notice  *notice
	Subject string
	Data    any
}

var funcs = template.FuncMap{
	"pathseg": url.PathEscape,
	"when": func(t any) string {
		switch v := t.(type) {
		case time.Time:
			if v.IsZero() {
				return ""
			}
			return v.UTC().Format(timeFormat)
		case *time.Time:
			if v == nil || v.IsZero() {
				return ""
			}
			return v.UTC().Format(timeFormat)
		}
		return ""
	},
	"str": func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	},
}

func loadPages() (map[string]*template.Template, error) {
	entries, err := fs.Glob(templateFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{}
	for _, e := range entries {
		name := strings.TrimSuffix(strings.TrimPrefix(e, "templates/"), ".html")
		if name == "base" || name == "feed" {
			continue
		}
		t, err := template.New("base.html").Funcs(funcs).ParseFS(templateFiles, "templates/base.html", "templates/feed.html", e)
		if err != nil {
			return nil, fmt.Errorf("page template %s: %w", name, err)
		}
		pages[name] = t
	}
	return pages, nil
}

// render writes a page. The page is made whole before anything is sent, so an error never leaves
// half of one in the browser.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name, nav, title string, data any) {
	t, ok := s.pages[name]
	if !ok {
		panic("admin: no page " + name)
	}
	var buf bytes.Buffer
	v := view{Title: title, Nav: nav, Notice: noticeFor(r), Subject: subjectOf(r), Data: data}
	if err := t.ExecuteTemplate(&buf, "base.html", v); err != nil {
		s.log.Error("page failed", "page", name)
		s.refuse(w, http.StatusInternalServerError, "The page could not be made. Try again.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request, what string) {
	s.render(w, r, http.StatusNotFound, "message", "", "Not found", what)
}

// failed answers an error of the database or of a page. The log carries the operation and the
// SQLSTATE of a database error, never the text of the error, which can hold names and messages.
func (s *Server) failed(w http.ResponseWriter, r *http.Request, what string, err error) {
	state := ""
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		state = pg.Code
	}
	s.log.Error("page error", "operation", what, "sqlstate", state)
	s.render(w, r, http.StatusInternalServerError, "message", "", "Something went wrong", "The page could not read or write its data. Try again in a moment.")
}

// writeFailed answers an error of a change of the settings. A value that git sets is a notice on
// the page the form came from; a cluster that cannot be reached is a 503 that says nothing was
// saved; anything else is as failed has it.
func (s *Server) writeFailed(w http.ResponseWriter, r *http.Request, what, home string, err error) {
	switch {
	case errors.Is(err, settings.ErrManagedElsewhere):
		back(w, r, home, "set_in_git")
	case errors.Is(err, settings.ErrUnavailable):
		s.log.Warn("page write refused: cluster not reachable", "operation", what)
		s.render(w, r, http.StatusServiceUnavailable, "message", "", "Not saved",
			"Not saved: the cluster cannot be reached, so nothing was changed. Try again in a moment.")
	default:
		s.failed(w, r, what, err)
	}
}

// form reads the posted form; a form that cannot be read is a 400.
func (s *Server) form(w http.ResponseWriter, r *http.Request) bool {
	if err := r.ParseForm(); err != nil {
		s.render(w, r, http.StatusBadRequest, "message", "", "Not understood", "The form could not be read.")
		return false
	}
	return true
}

// agentList is the agents kagent knows, or the fact that it could not be asked.
type agentList struct {
	OK     bool
	Agents []contract.AgentInfo
}

func (s *Server) agents(ctx context.Context) agentList {
	if s.k == nil {
		return agentList{}
	}
	ctx, cancel := context.WithTimeout(ctx, agentsWait)
	defer cancel()
	list, err := s.k.ListAgents(ctx)
	if err != nil {
		s.log.Warn("agent list unavailable")
		return agentList{}
	}
	slices.SortFunc(list, func(a, b contract.AgentInfo) int { return strings.Compare(a.Ref.String(), b.Ref.String()) })
	return agentList{OK: true, Agents: list}
}

// Status of an agent as the page words it.
const (
	agentReady    = "ready"
	agentNotReady = "not ready"
	agentMissing  = "does not exist"
	agentUnknown  = "unknown"
)

func (a agentList) status(ref string) string {
	if !a.OK {
		return agentUnknown
	}
	for _, i := range a.Agents {
		if i.Ref.String() == ref {
			if i.Ready {
				return agentReady
			}
			return agentNotReady
		}
	}
	return agentMissing
}

// AgentChoice is one option of an agent select.
type AgentChoice struct {
	Ref, Label string
	Selected   bool
}

// choices lists the agents for a select; the stored agent is there even when it is gone, with
// its state, so that the owner sees it instead of a silently different choice.
func (a agentList) choices(current string) []AgentChoice {
	var out []AgentChoice
	seen := false
	for _, i := range a.Agents {
		ref := i.Ref.String()
		label := ref
		if !i.Ready {
			label += " (not ready)"
		}
		out = append(out, AgentChoice{Ref: ref, Label: label, Selected: ref == current})
		seen = seen || ref == current
	}
	if current != "" && !seen {
		out = append(out, AgentChoice{Ref: current, Label: current + " (" + a.status(current) + ")", Selected: true})
	}
	return out
}

// checkAgent judges the agent of a form. current is what is stored: keeping it needs no check, so
// a room whose agent is gone can still be saved. The key is "" when the agent is fine; warn is a
// key for a notice to show instead of "saved".
func (s *Server) checkAgent(ctx context.Context, raw, current string, list func() agentList) (agent, key, warn string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == current {
		return raw, "", ""
	}
	if _, err := contract.ParseAgentRef(raw); err != nil {
		return "", "agent_bad", ""
	}
	switch list().status(raw) {
	case agentUnknown:
		return "", "agent_unavailable", ""
	case agentMissing:
		return "", "agent_missing", ""
	case agentNotReady:
		return raw, "", "agent_not_ready"
	}
	return raw, "", ""
}

// onceAgents asks kagent at most once for a request.
func (s *Server) onceAgents(ctx context.Context) func() agentList {
	var got *agentList
	return func() agentList {
		if got == nil {
			l := s.agents(ctx)
			got = &l
		}
		return *got
	}
}
