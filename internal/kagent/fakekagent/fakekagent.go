// Package fakekagent is a kagent controller for tests. It speaks what kagent 1.0.2 speaks, as
// measured live: A2A 1.0 over JSON-RPC at /agents/<ns>/<name>, and gRPC (h2c) on the same port.
// It keeps one turn per message id, refuses a send while the session runs a turn, can hold a send
// and then refuse it as not accepted, forgets deleted sessions, asks questions and cancels.
package fakekagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	apiv1 "github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/gen/kagent/api/v1"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
)

const hitlURI = "https://kagent.dev/extensions/hitl/v1"

// The wire names of task states.
const (
	stSubmitted = "TASK_STATE_SUBMITTED"
	stWorking   = "TASK_STATE_WORKING"
	stInput     = "TASK_STATE_INPUT_REQUIRED"
	stDone      = "TASK_STATE_COMPLETED"
	stFailed    = "TASK_STATE_FAILED"
	stCanceled  = "TASK_STATE_CANCELED"
)

var taskStates = map[string]contract.TaskState{
	stSubmitted: contract.TaskSubmitted, stWorking: contract.TaskWorking, stInput: contract.TaskInputRequired,
	stDone: contract.TaskCompleted, stFailed: contract.TaskFailed, stCanceled: contract.TaskCanceled,
}

func final(state string) bool { return state == stDone || state == stFailed || state == stCanceled }

// Call is one request the fake received: an A2A method or a gRPC method name.
type Call struct {
	Method        string
	Agent         string // "namespace/name" for A2A calls
	Authorization string
	Header        http.Header
}

// SessionInfo describes a session of the fake.
type SessionInfo struct {
	ID        uuid.UUID
	Agent     contract.AgentRef
	Name      string
	RequestID string
	Deleted   bool
}

type session struct {
	SessionInfo
	turns     []*turn
	byMessage map[string]*turn
}

// Server is the fake controller. All methods are safe to call from several goroutines.
type Server struct {
	// URL is the address for config.Kagent.URL.
	URL string
	// ToolsURL is the MCP endpoint that Turn.CallTool calls; set it before the turns start.
	ToolsURL string
	// PageSize is the page size of ListAgents; 0 means the client's limit.
	PageSize int

	t        testing.TB
	srv      *httptest.Server
	grpc     *grpc.Server
	shutdown chan struct{}
	wg       sync.WaitGroup

	mu       sync.Mutex
	clk      kagent.Clock
	agents   []contract.AgentInfo
	sessions map[uuid.UUID]*session
	requests map[string]uuid.UUID
	tasks    map[string]*turn
	onTurn   func(Turn)
	calls    []Call
	params   map[string][]json.RawMessage
	reverted []uuid.UUID
	drops    map[string]int
	swallow  int
	streams  int
	dropped  int
	holds    []time.Duration
	refuse   int
	seq      int
}

// New starts a fake controller that stops with the test.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		t: t, shutdown: make(chan struct{}), clk: realClock{},
		sessions: map[uuid.UUID]*session{}, requests: map[string]uuid.UUID{}, tasks: map[string]*turn{},
		params: map[string][]json.RawMessage{}, drops: map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /agents/{ns}/{name}", s.a2a)
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) {}) // kagent's catch-all: 200 and an empty body

	s.grpc = grpc.NewServer(grpc.ChainUnaryInterceptor(s.grpcIntercept))
	apiv1.RegisterSessionServiceServer(s.grpc, &sessionSvc{s: s})
	apiv1.RegisterAgentServiceServer(s.grpc, &agentSvc{s: s})
	apiv1.RegisterAgentIdentityServiceServer(s.grpc, &identitySvc{s: s})

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			s.grpc.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.srv = httptest.NewUnstartedServer(handler)
	s.srv.Config.Protocols = new(http.Protocols) // HTTP/1.1 for A2A, h2c for gRPC
	s.srv.Config.Protocols.SetHTTP1(true)
	s.srv.Config.Protocols.SetUnencryptedHTTP2(true)
	s.srv.Start()
	s.URL = s.srv.URL
	t.Cleanup(s.Close)
	return s
}

// Close stops the server and waits for its turns. It runs at the end of the test by itself.
func (s *Server) Close() {
	select {
	case <-s.shutdown:
		return
	default:
		close(s.shutdown)
	}
	s.srv.CloseClientConnections()
	s.srv.Close()
	s.grpc.Stop()
	s.wg.Wait()
}

// SetClock replaces the clock for holds, sleeps and timestamps; call it before any request.
func (s *Server) SetClock(c kagent.Clock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clk = c
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) kagent.Timer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }

func (r realTimer) Stop() bool { return r.t.Stop() }

func (s *Server) clock() kagent.Clock {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clk
}

// AddAgent makes ListAgents return the agent.
func (s *Server) AddAgent(ref contract.AgentRef, description string, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agents = append(s.agents, contract.AgentInfo{Ref: ref, Description: description, Ready: ready})
}

// OnTurn sets the script of the turns that start after the call. A turn without a script finishes
// at once; a script that returns finishes its turn unless it did so already.
func (s *Server) OnTurn(f func(Turn)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onTurn = f
}

// Calls returns every request received so far, oldest first.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// Params returns the params of the A2A calls of one method, as received.
func (s *Server) Params(method string) []json.RawMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]json.RawMessage(nil), s.params[method]...)
}

// Sessions returns the sessions that exist or existed.
func (s *Server) Sessions() []SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SessionInfo
	for _, ss := range s.sessions {
		out = append(out, ss.SessionInfo)
	}
	return out
}

// Reverted returns the sessions RevertSession was called for.
func (s *Server) Reverted() []uuid.UUID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uuid.UUID(nil), s.reverted...)
}

// Turns returns the turns of a session, oldest first.
func (s *Server) Turns(session uuid.UUID) []Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[session]
	if ss == nil {
		return nil
	}
	out := make([]Turn, len(ss.turns))
	for i, t := range ss.turns {
		out[i] = t.public()
	}
	return out
}

// DeleteSession removes a session as kagent does after 7 idle days: its turns end canceled and every later
// call about it gives not found.
func (s *Server) DeleteSession(session uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[session]
	if ss == nil {
		s.t.Errorf("fakekagent: DeleteSession: unknown session %s", session)
		return
	}
	ss.Deleted = true
	for _, t := range ss.turns {
		t.end(stCanceled, "")
	}
}

// StartForeignTurn starts a turn that the connector did not send. It runs until the test finishes,
// fails or cancels it, or the session is deleted.
func (s *Server) StartForeignTurn(session uuid.UUID) Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[session]
	if ss == nil || ss.Deleted {
		s.t.Errorf("fakekagent: StartForeignTurn: no session %s", session)
		return Turn{}
	}
	s.seq++
	return s.newTurn(ss, "foreign-"+strconv.Itoa(s.seq), "").public()
}

// DropNextResponse closes the connection of the next call of the method without an answer. A call
// is carried out before, so a dropped SendMessage has started its turn. Methods: the A2A names
// (SendMessage, GetTask, ListTasks, CancelTask, SubscribeToTask) and the gRPC names (CreateSession,
// RevertSession, ListAgents, ResolveAgentIdentity); a gRPC call answers Unavailable.
func (s *Server) DropNextResponse(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drops[method]++
}

// SwallowNextFinalEvent makes the next stream of SubscribeToTask stay open without sending the
// event that ends the task, as a stream that lost its last event does. The stream ends with the
// request.
func (s *Server) SwallowNextFinalEvent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.swallow++
}

// HoldNextSend makes the next SendMessage wait d on the fake's clock before it is looked at, as
// kagent does while it waits for a free worker. A caller that gives up meanwhile starts nothing.
func (s *Server) HoldNextSend(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holds = append(s.holds, d)
}

// RefuseNextSend makes the next SendMessage (after its hold) answer -32004 with
// metadata.reason KAGENT_SEND_NOT_ACCEPTED. Nothing is started.
func (s *Server) RefuseNextSend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse++
}

// ActorJWT returns a token for a tool call of the session, as kagent's actorJwt makes it: valid
// for 15 minutes on the fake's clock, with the audiences given. ResolveAgentIdentity accepts it
// until the session is deleted.
func (s *Server) ActorJWT(session uuid.UUID, audiences ...string) string {
	return s.actorJWT(session, 15*time.Minute, audiences)
}

// ExpiredActorJWT is an ActorJWT that ran out a minute ago.
func (s *Server) ExpiredActorJWT(session uuid.UUID, audiences ...string) string {
	return s.actorJWT(session, -time.Minute, audiences)
}

func (s *Server) actorJWT(session uuid.UUID, validFor time.Duration, audiences []string) string {
	now := s.clock().Now()
	claims, err := json.Marshal(map[string]any{
		"sid": session.String(), "aud": audiences, "iat": now.Unix(), "exp": now.Add(validFor).Unix(),
	})
	if err != nil {
		s.t.Fatalf("fakekagent: claims: %v", err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"ES256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims) + ".fake-signature"
}

func (s *Server) takeDrop(method string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drops[method] > 0 {
		s.drops[method]--
		return true
	}
	return false
}

func (s *Server) record(method, agent string, md http.Header, auth string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, Call{Method: method, Agent: agent, Authorization: auth, Header: md.Clone()})
}

// ---- A2A ----

func rpcResult(id json.RawMessage, result any) []byte {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	return b
}

type rpcFault struct {
	code    int
	message string
	data    []any
}

func rpcError(id json.RawMessage, f *rpcFault) []byte {
	e := map[string]any{"code": f.code, "message": f.message}
	if f.data != nil {
		e["data"] = f.data
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
	return b
}

var (
	errConflict = &rpcFault{code: -32004, message: "resource conflict", data: []any{
		map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "UNSUPPORTED_OPERATION"}}}
	errNotAccepted = &rpcFault{code: -32004, message: "input was not accepted; retry after the session becomes available", data: []any{
		map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "UNSUPPORTED_OPERATION",
			"metadata": map[string]string{"reason": "KAGENT_SEND_NOT_ACCEPTED", "retryAfterMs": "100"}}}}
	errGone = &rpcFault{code: -32001, message: "task or session not found"}
)

func (s *Server) a2a(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("ns") + "/" + r.PathValue("name")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.record(req.Method, agent, r.Header, r.Header.Get("Authorization"))
	s.mu.Lock()
	s.params[req.Method] = append(s.params[req.Method], req.Params)
	s.mu.Unlock()

	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	reply := func(b []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}
	if v := r.Header.Get("A2A-Version"); v != "1.0" {
		reply(rpcError(req.ID, &rpcFault{code: -32009, message: fmt.Sprintf("requested %q, served 1.0", v)}))
		return
	}
	withHitl := strings.Contains(r.Header.Get("A2A-Extensions"), hitlURI)
	ref, _ := contract.ParseAgentRef(agent)

	if req.Method == "SendMessage" {
		if fault := s.holdAndRefuse(r.Context()); fault != nil {
			if fault.code == 0 { // the caller left; nothing started
				return
			}
			reply(rpcError(req.ID, fault))
			return
		}
	}
	if req.Method == "SubscribeToTask" {
		if s.takeDrop(req.Method) {
			panic(http.ErrAbortHandler)
		}
		s.subscribe(w, r, req.ID, req.Params, withHitl)
		return
	}
	result, fault := s.dispatch(req.Method, ref, req.Params, withHitl)
	var out []byte
	if fault != nil {
		out = rpcError(req.ID, fault)
	} else {
		out = rpcResult(req.ID, result)
	}
	if s.takeDrop(req.Method) {
		panic(http.ErrAbortHandler)
	}
	reply(out)
}

// holdAndRefuse waits out a held send and then refuses it if asked to. A fault with code 0 says
// that the caller went away.
func (s *Server) holdAndRefuse(ctx context.Context) *rpcFault {
	s.mu.Lock()
	var hold time.Duration
	held := len(s.holds) > 0
	if held {
		hold, s.holds = s.holds[0], s.holds[1:]
	}
	refuse := s.refuse > 0
	if refuse {
		s.refuse--
	}
	clk := s.clk
	s.mu.Unlock()
	if held {
		tm := clk.NewTimer(hold)
		defer tm.Stop()
		select {
		case <-tm.C():
		case <-ctx.Done():
			return &rpcFault{}
		case <-s.shutdown:
			return &rpcFault{}
		}
	}
	if refuse {
		return errNotAccepted
	}
	return nil
}

type sendParams struct {
	Message struct {
		MessageID string                     `json:"messageId"`
		TaskID    string                     `json:"taskId"`
		ContextID string                     `json:"contextId"`
		Metadata  map[string]json.RawMessage `json:"metadata"`
	} `json:"message"`
}

func (s *Server) dispatch(method string, agent contract.AgentRef, params json.RawMessage, hitl bool) (any, *rpcFault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch method {
	case "SendMessage":
		var p sendParams
		if json.Unmarshal(params, &p) != nil {
			return nil, &rpcFault{code: -32602, message: "invalid params"}
		}
		t, fault := s.sendLocked(agent, p, text(params))
		if fault != nil {
			return nil, fault
		}
		if t.echo != nil {
			echo := t.echo
			t.echo = nil
			return map[string]any{"task": echo}, nil
		}
		return map[string]any{"task": s.taskJSON(t, hitl)}, nil
	case "GetTask", "CancelTask":
		var p struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(params, &p) != nil {
			return nil, &rpcFault{code: -32602, message: "invalid params"}
		}
		t := s.tasks[p.ID]
		if t == nil || t.sess.Deleted {
			return nil, errGone
		}
		if method == "CancelTask" {
			t.end(stCanceled, "")
		}
		return s.taskJSON(t, hitl), nil
	case "ListTasks":
		// session/interactions.go:105-142 of kagent: page size 0 means 50 and 1 to 100 is valid,
		// oldest task first (database/session_tasks.go:529), artifacts only on request.
		var p struct {
			ContextID        string `json:"contextId"`
			PageSize         int    `json:"pageSize"`
			PageToken        string `json:"pageToken"`
			IncludeArtifacts bool   `json:"includeArtifacts"`
		}
		if json.Unmarshal(params, &p) != nil {
			return nil, &rpcFault{code: -32602, message: "invalid params"}
		}
		id, err := uuid.Parse(p.ContextID)
		ss := s.sessions[id]
		if err != nil || ss == nil || ss.Deleted {
			return nil, errGone
		}
		if ss.Agent != agent {
			return nil, &rpcFault{code: -31403, message: "context does not belong to this Agent"}
		}
		size := p.PageSize
		if size == 0 {
			size = 50
		}
		from, perr := strconv.Atoi(p.PageToken)
		if size < 1 || size > 100 || (p.PageToken != "" && perr != nil) {
			return nil, &rpcFault{code: -32600, message: "invalid page size or page token"}
		}
		tasks := []any{}
		next := ""
		for i := from; i < len(ss.turns); i++ {
			if len(tasks) == size {
				next = strconv.Itoa(i)
				break
			}
			j := s.taskJSON(ss.turns[i], hitl)
			if !p.IncludeArtifacts {
				delete(j, "artifacts")
			}
			tasks = append(tasks, j)
		}
		return map[string]any{"tasks": tasks, "nextPageToken": next, "pageSize": size, "totalSize": len(ss.turns)}, nil
	}
	return nil, &rpcFault{code: -32601, message: "method not found"}
}

// text returns the text of the first part of the message.
func text(params json.RawMessage) string {
	var p struct {
		Message struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"message"`
	}
	if json.Unmarshal(params, &p) != nil || len(p.Message.Parts) == 0 {
		return ""
	}
	return p.Message.Parts[0].Text
}

// sendLocked handles SendMessage: a new turn, the same turn again for a known message id, or the
// answer to a waiting task.
func (s *Server) sendLocked(agent contract.AgentRef, p sendParams, msgText string) (*turn, *rpcFault) {
	m := p.Message
	if m.TaskID != "" {
		return s.answerLocked(m.TaskID, m.MessageID, m.Metadata)
	}
	var ss *session
	if m.ContextID == "" {
		ss = s.newSession(agent, "", "")
	} else {
		id, err := uuid.Parse(m.ContextID)
		if err != nil {
			return nil, &rpcFault{code: -32600, message: "invalid contextId"}
		}
		if ss = s.sessions[id]; ss == nil || ss.Deleted {
			return nil, errGone
		}
		if ss.Agent != agent {
			return nil, &rpcFault{code: -31403, message: "session belongs to another agent"}
		}
	}
	if t := ss.byMessage[m.MessageID]; t != nil {
		return t, nil
	}
	for _, t := range ss.turns {
		if !final(t.state) {
			return nil, errConflict
		}
	}
	t := s.newTurn(ss, m.MessageID, msgText)
	s.start(t)
	return t, nil
}

// answerLocked takes the answer to a waiting task. As in kagent (session/interactions.go:518-524,
// database/session_tasks.go:38-63) a message that continues a task is not remembered by its id: a
// second answer meets a task that works or ended and is refused as a conflict. The task it returns
// is the one the runtime had when it took the answer, which can still be the waiting one
// (a2asrv/handler.go:509-516 of a2a-go: the first task event answers a send that returns at once).
func (s *Server) answerLocked(taskID, messageID string, md map[string]json.RawMessage) (*turn, *rpcFault) {
	t := s.tasks[taskID]
	if t == nil || t.sess.Deleted {
		return nil, errGone
	}
	if t.state != stInput {
		return nil, errConflict
	}
	var payload struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Answers []struct {
			Answer []string `json:"answer"`
		} `json:"answers"`
		Approvals []struct {
			ID       string `json:"id"`
			Approved bool   `json:"approved"`
			Reason   string `json:"rejection_reason"`
		} `json:"approvals"`
	}
	_ = json.Unmarshal(md[hitlURI], &payload)
	t.echo = s.taskJSON(t, true) // what the runtime answers with
	if t.askType+"_response" != payload.Type || (t.askID != "" && payload.ID != t.askID) {
		t.end(stFailed, "answer does not match the question") // the kagent harness fails the whole task
		return t, nil
	}
	r := reply{}
	for _, a := range payload.Answers {
		r.answers = append(r.answers, a.Answer)
	}
	for _, a := range payload.Approvals {
		r.decisions = append(r.decisions, Decision{ID: a.ID, Approved: a.Approved, Reason: a.Reason})
	}
	t.setState(stWorking)
	t.replies <- r
	return t, nil
}

func (s *Server) newSession(agent contract.AgentRef, name, requestID string) *session {
	ss := &session{SessionInfo: SessionInfo{ID: uuid.New(), Agent: agent, Name: name, RequestID: requestID}, byMessage: map[string]*turn{}}
	s.sessions[ss.ID] = ss
	return ss
}

// taskJSON is the A2A task. Without the hitl extension in the request the payload of a question
// is left out, as the kagent harness does.
func (s *Server) taskJSON(t *turn, hitl bool) map[string]any {
	status := map[string]any{"state": t.state, "timestamp": s.clk.Now().UTC().Format(time.RFC3339Nano)}
	switch {
	case t.state == stInput:
		msg := map[string]any{"messageId": uuid.NewString(), "role": "ROLE_AGENT", "parts": []any{map[string]any{"text": "waiting for an answer"}}}
		if hitl {
			msg["metadata"] = map[string]any{hitlURI: t.ask}
		}
		status["message"] = msg
	case t.state == stFailed && t.failure != "":
		status["message"] = map[string]any{"messageId": uuid.NewString(), "role": "ROLE_AGENT", "parts": []any{map[string]any{"text": t.failure}}}
	}
	task := map[string]any{"id": t.id, "contextId": t.sess.ID.String(), "status": status}
	if t.out.Len() > 0 {
		task["artifacts"] = []any{map[string]any{"artifactId": "reply", "parts": []any{map[string]any{"text": t.out.String()}}}}
	}
	return task
}

// Streams returns how many SubscribeToTask streams are open and have sent their first event. A test
// that is about to change the state of a task waits for it, so that the stream sees the change as
// an event and not as its first answer.
func (s *Server) Streams() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streams
}

// DroppedStreams returns how many SubscribeToTask streams the client left while the task had not
// ended: a client that could not read an event gives up its stream.
func (s *Server) DroppedStreams() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// subscribe streams the task: its current state, then a status update on every change, until it
// ends or waits for an answer.
func (s *Server) subscribe(w http.ResponseWriter, r *http.Request, id, params json.RawMessage, hitl bool) {
	var p struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(params, &p)
	s.mu.Lock()
	t := s.tasks[p.ID]
	var fault *rpcFault
	if t == nil || t.sess.Deleted {
		fault = errGone
	}
	swallow := false
	if fault == nil && s.swallow > 0 {
		s.swallow--
		swallow = true
	}
	s.mu.Unlock()
	if fault != nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rpcError(id, fault))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	send := func(result any) {
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	// kagent (a2agateway/interactions.go:116-129) answers a task that ended or waits with that
	// task alone, and ends the stream; a live stream ends the same way, with the stored task.
	first := true
	for {
		s.mu.Lock()
		task, state, changed := s.taskJSON(t, hitl), t.state, t.changed
		s.mu.Unlock()
		quiet := final(state) || state == stInput
		switch {
		case quiet && swallow && !first:
			// the last event is lost; the stream stays open
		case quiet || first:
			send(map[string]any{"task": task})
		default:
			send(map[string]any{"statusUpdate": map[string]any{"taskId": t.id, "contextId": t.sess.ID.String(), "status": task["status"]}})
		}
		if first {
			s.mu.Lock()
			s.streams++
			s.mu.Unlock()
			defer func() {
				s.mu.Lock()
				s.streams--
				s.mu.Unlock()
			}()
		}
		first = false
		if quiet && !swallow {
			return
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			s.mu.Lock()
			s.dropped++
			s.mu.Unlock()
			return
		case <-s.shutdown:
			return
		}
	}
}

// ---- turns ----

type reply struct {
	answers   [][]string
	decisions []Decision
}

type turn struct {
	s         *Server
	sess      *session
	id        string
	messageID string
	text      string
	state     string
	out       strings.Builder
	failure   string
	ask       map[string]any
	askID     string
	askType   string
	echo      map[string]any // the task as it was when an answer was taken, for the answer
	replies   chan reply
	changed   chan struct{}
	stopped   chan struct{} // closed when the turn ends
}

// newTurn adds a turn in state working. The caller holds s.mu.
func (s *Server) newTurn(ss *session, messageID, text string) *turn {
	t := &turn{
		s: s, sess: ss, id: uuid.NewString(), messageID: messageID, text: text, state: stWorking,
		replies: make(chan reply, 1), changed: make(chan struct{}), stopped: make(chan struct{}),
	}
	ss.turns = append(ss.turns, t)
	ss.byMessage[messageID] = t
	s.tasks[t.id] = t
	return t
}

// start runs the script of the turn. The caller holds s.mu.
func (s *Server) start(t *turn) {
	script := s.onTurn
	pub := t.public()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		if script != nil {
			script(pub)
		}
		pub.Finish()
	}()
}

// setState and end are called with s.mu held.
func (t *turn) setState(state string) {
	t.state = state
	close(t.changed)
	t.changed = make(chan struct{})
}

func (t *turn) end(state, failure string) {
	if final(t.state) {
		return
	}
	t.failure = failure
	t.setState(state)
	close(t.stopped)
}

// Decision is the answer to one approval.
type Decision struct {
	ID       string
	Approved bool
	Reason   string
}

// Turn is one turn of a session as the fake sees it. A script gets it from OnTurn and drives it.
type Turn struct {
	ID        string // the A2A task id
	Session   uuid.UUID
	Agent     contract.AgentRef
	MessageID string // the id the sender gave the message
	Text      string // the text of the message, empty for a foreign turn
	t         *turn
}

func (t *turn) public() Turn {
	return Turn{ID: t.id, Session: t.sess.ID, Agent: t.sess.Agent, MessageID: t.messageID, Text: t.text, t: t}
}

func (tn Turn) lock() func() {
	tn.t.s.mu.Lock()
	return tn.t.s.mu.Unlock
}

// State returns the state of the turn now.
func (tn Turn) State() contract.TaskState {
	defer tn.lock()()
	return taskStates[tn.t.state]
}

// Output returns the text the turn said so far.
func (tn Turn) Output() string {
	defer tn.lock()()
	return tn.t.out.String()
}

// Say adds text to the reply of the turn.
func (tn Turn) Say(text string) {
	defer tn.lock()()
	tn.t.out.WriteString(text)
	if !final(tn.t.state) {
		tn.t.setState(tn.t.state)
	}
}

// Finish ends the turn as completed.
func (tn Turn) Finish() {
	defer tn.lock()()
	tn.t.end(stDone, "")
}

// Fail ends the turn as failed, with the message kagent puts in the status.
func (tn Turn) Fail(message string) {
	defer tn.lock()()
	tn.t.end(stFailed, message)
}

// Stopped is closed when the turn ended (also by cancel or by DeleteSession) or the server closes.
func (tn Turn) Stopped() <-chan struct{} { return tn.t.stopped }

// Hang blocks until the turn is canceled or the server closes.
func (tn Turn) Hang() {
	select {
	case <-tn.t.stopped:
	case <-tn.t.s.shutdown:
	}
}

// Sleep waits d on the fake's clock; it returns false when the turn ended meanwhile.
func (tn Turn) Sleep(d time.Duration) bool {
	tm := tn.t.s.clock().NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return true
	case <-tn.t.stopped:
	case <-tn.t.s.shutdown:
	}
	return false
}

// ErrStopped says that the turn ended while a script waited.
var ErrStopped = fmt.Errorf("fakekagent: the turn ended")

func (tn Turn) ask(kind string, payload map[string]any) (reply, error) {
	unlock := tn.lock()
	tn.t.s.seq++
	id := "ask-" + strconv.Itoa(tn.t.s.seq)
	payload["type"], payload["id"] = kind+"_request", id
	tn.t.ask, tn.t.askID, tn.t.askType = payload, id, kind
	if kind == "tool_approval" {
		tn.t.askID = "" // the request has no id
		delete(payload, "id")
	}
	tn.t.setState(stInput)
	unlock()
	select {
	case r := <-tn.t.replies:
		return r, nil
	case <-tn.t.stopped:
		return reply{}, ErrStopped
	case <-tn.t.s.shutdown:
		return reply{}, ErrStopped
	}
}

// Ask puts the turn in input_required with the questions and returns the answers, one list per question.
func (tn Turn) Ask(questions ...contract.Question) ([][]string, error) {
	qs := make([]any, len(questions))
	for i, q := range questions {
		qs[i] = map[string]any{"question": q.Text, "choices": q.Choices, "multiple": q.Multiple}
	}
	r, err := tn.ask("ask_user", map[string]any{"questions": qs})
	return r.answers, err
}

// AskApproval puts the turn in input_required with one tool approval per name.
func (tn Turn) AskApproval(names ...string) ([]Decision, error) {
	tools := make([]any, len(names))
	for i, n := range names {
		tools[i] = map[string]any{"id": "approval-" + strconv.Itoa(i+1), "call_id": "call-" + strconv.Itoa(i+1), "name": n, "args": map[string]any{}}
	}
	r, err := tn.ask("tool_approval", map[string]any{"hint": "approve?", "tools": tools})
	return r.decisions, err
}

// CallTool calls a tool of the connector over MCP, as the agent of this session would: with an
// actor token for the session and the given audiences (default any-agents-matrix-connector). The
// endpoint is Server.ToolsURL.
func (tn Turn) CallTool(ctx context.Context, name string, args map[string]any, audiences ...string) (*mcp.CallToolResult, error) {
	s := tn.t.s
	if len(audiences) == 0 {
		audiences = []string{"any-agents-matrix-connector"}
	}
	hc := &http.Client{Transport: bearer{token: s.ActorJWT(tn.Session, audiences...), next: http.DefaultTransport}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "fakekagent", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: s.ToolsURL, HTTPClient: hc, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cs.Close() }()
	return cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// ---- gRPC ----

func bearerOf(ctx context.Context) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get("authorization"); len(v) > 0 {
		return v[0]
	}
	return ""
}

func (s *Server) grpcIntercept(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	method := info.FullMethod[strings.LastIndex(info.FullMethod, "/")+1:]
	md, _ := metadata.FromIncomingContext(ctx)
	hdr := http.Header{}
	for k, v := range md {
		hdr[http.CanonicalHeaderKey(k)] = v
	}
	auth := bearerOf(ctx)
	s.record(method, "", hdr, auth)
	if !strings.HasPrefix(auth, "Bearer ") {
		return nil, status.Error(codes.Unauthenticated, "no bearer token")
	}
	res, err := h(ctx, req)
	if s.takeDrop(method) {
		return nil, status.Error(codes.Unavailable, "connection lost")
	}
	return res, err
}

type sessionSvc struct {
	apiv1.UnimplementedSessionServiceServer
	s *Server
}

func (g *sessionSvc) proto(ss *session) *apiv1.Session {
	return &apiv1.Session{Id: ss.ID.String(), ContextId: ss.ID.String(), Name: ss.Name, State: apiv1.RuntimeState_RUNTIME_STATE_READY}
}

// CreateSession follows session/service.go:436-447 and database/sessions.go:51-72 of kagent: a
// repeated request id returns the session when the agent is the same, AlreadyExists when it is
// another, FailedPrecondition when the session was deleted (the id stays reserved).
func (g *sessionSvc) CreateSession(_ context.Context, r *apiv1.CreateSessionRequest) (*apiv1.CreateSessionResponse, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	id := r.GetRequestId()
	if id == "" || strings.TrimSpace(id) != id || len(id) > 128 || len(r.GetName()) > 200 {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	agent := contract.AgentRef{Namespace: r.GetAgent().GetNamespace(), Name: r.GetAgent().GetName()}
	if sid, ok := g.s.requests[id]; ok {
		ss := g.s.sessions[sid]
		switch {
		case ss.Agent != agent:
			return nil, status.Error(codes.AlreadyExists, "request_id was already used for a different Session")
		case ss.Deleted:
			return nil, status.Error(codes.FailedPrecondition, "request_id belongs to a deleted Session")
		}
		return &apiv1.CreateSessionResponse{Session: g.proto(ss)}, nil
	}
	ss := g.s.newSession(agent, r.GetName(), id)
	g.s.requests[id] = ss.ID
	return &apiv1.CreateSessionResponse{Session: g.proto(ss)}, nil
}

func (g *sessionSvc) RevertSession(_ context.Context, r *apiv1.RevertSessionRequest) (*apiv1.RevertSessionResponse, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	id, err := uuid.Parse(r.GetSessionId())
	ss := g.s.sessions[id]
	if err != nil || ss == nil || ss.Deleted {
		return nil, status.Error(codes.NotFound, "session not found")
	}
	g.s.reverted = append(g.s.reverted, id)
	return &apiv1.RevertSessionResponse{Session: g.proto(ss)}, nil
}

type agentSvc struct {
	apiv1.UnimplementedAgentServiceServer
	s *Server
}

func (g *agentSvc) ListAgents(_ context.Context, r *apiv1.ListAgentsRequest) (*apiv1.ListAgentsResponse, error) {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	size := int(r.GetPage().GetLimit())
	if g.s.PageSize > 0 {
		size = g.s.PageSize
	}
	if size <= 0 {
		size = 100
	}
	from, _ := strconv.Atoi(r.GetPage().GetPageToken())
	res := &apiv1.ListAgentsResponse{Page: &apiv1.PageResponse{}}
	for i := from; i < len(g.s.agents) && i < from+size; i++ {
		a := g.s.agents[i]
		ready := "False"
		if a.Ready {
			ready = "True"
		}
		val, err := structpb.NewStruct(map[string]any{
			"spec":   map[string]any{"template": map[string]any{"inline": map[string]any{"description": a.Description}}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
		})
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		res.Agents = append(res.Agents, &apiv1.Agent{
			Ref:      &apiv1.ResourceReference{Namespace: a.Ref.Namespace, Name: a.Ref.Name},
			Resource: &apiv1.StructuredObject{ApiVersion: "kagent.dev/v1alpha3", Kind: "Agent", Value: val},
		})
	}
	if from+size < len(g.s.agents) {
		res.Page.NextPageToken = strconv.Itoa(from + size)
	}
	return res, nil
}

type identitySvc struct {
	apiv1.UnimplementedAgentIdentityServiceServer
	s *Server
}

func (g *identitySvc) ResolveAgentIdentity(ctx context.Context, _ *apiv1.ResolveAgentIdentityRequest) (*apiv1.ResolveAgentIdentityResponse, error) {
	denied := status.Error(codes.Unauthenticated, "token refused") // agentidentity/service.go:52-56
	token, _ := strings.CutPrefix(bearerOf(ctx), "Bearer ")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, denied
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, denied
	}
	var claims struct {
		SID string `json:"sid"`
		Exp int64  `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return nil, denied
	}
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	id, err := uuid.Parse(claims.SID)
	ss := g.s.sessions[id]
	if claims.Exp <= g.s.clk.Now().Unix() {
		return nil, denied // an expired token does not verify
	}
	if err != nil || ss == nil || ss.Deleted {
		// agentidentity/service.go:75: no active session for the actor
		return nil, status.Error(codes.PermissionDenied, "actor does not belong to an active session")
	}
	return &apiv1.ResolveAgentIdentityResponse{
		Agent:           &apiv1.AgentIdentity{Namespace: ss.Agent.Namespace, Name: ss.Agent.Name, Uid: "uid-" + ss.Agent.Name},
		SessionId:       ss.ID.String(),
		RuntimeRevision: "rev-1",
	}, nil
}
