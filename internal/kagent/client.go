// Package kagent is the client of the kagent controller: agent turns over A2A (JSON-RPC, version
// 1.0), sessions, agents and identity lookups over gRPC on the same port.
package kagent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	apiv1 "github.com/szymonrychu/kagent-matrix-connector/internal/kagent/gen/kagent/api/v1"
)

const (
	a2aVersion = "1.0"
	hitlURI    = "https://kagent.dev/extensions/hitl/v1"

	// pollInterval is how often Follow asks for the task when it has no stream.
	pollInterval = 3 * time.Second
	// callTimeout bounds every call but Send, Answer, Decline (KAGENT_SEND_TIMEOUT) and Follow's stream.
	callTimeout = 30 * time.Second
	// maxBody caps one answer; a task can hold a file as base64.
	maxBody = 64 << 20
	// maxEvent caps one SSE line (the A2A SDK allows 10 MB).
	maxEvent = 16 << 20
)

var _ contract.Kagent = (*Client)(nil)

// Clock is the time of the client. Tests give it a fake one.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
}

// Timer is a stoppable timer of a Clock.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) NewTimer(d time.Duration) Timer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }

func (r realTimer) Stop() bool { return r.t.Stop() }

// Option changes a Client.
type Option func(*Client)

// WithClock replaces the system clock.
func WithClock(c Clock) Option { return func(cl *Client) { cl.clock = c } }

// Client talks to kagent. It implements contract.Kagent.
type Client struct {
	cfg      config.Kagent
	base     string // http(s)://host:port, no trailing slash
	hc       *http.Client
	conn     *grpc.ClientConn
	sessions apiv1.SessionServiceClient
	agents   apiv1.AgentServiceClient
	identity apiv1.AgentIdentityServiceClient
	clock    Clock
}

// New returns a client for cfg.URL. It does not connect yet.
func New(cfg config.Kagent, opts ...Option) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("kagent: KAGENT_URL must be an http or https address")
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	creds := credentials.TransportCredentials(insecure.NewCredentials()) // h2c
	if u.Scheme == "https" {
		creds = credentials.NewTLS(nil)
	}
	conn, err := grpc.NewClient(net.JoinHostPort(u.Hostname(), port), grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("kagent: %w", err)
	}
	c := &Client{
		cfg:      cfg,
		base:     strings.TrimRight(u.Scheme+"://"+u.Host, "/"),
		hc:       &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}, // no total timeout: a stream can be silent for hours
		conn:     conn,
		sessions: apiv1.NewSessionServiceClient(conn),
		agents:   apiv1.NewAgentServiceClient(conn),
		identity: apiv1.NewAgentIdentityServiceClient(conn),
		clock:    realClock{},
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Close releases the connections.
func (c *Client) Close() error {
	c.hc.CloseIdleConnections()
	return c.conn.Close()
}

var errTimeout = errors.New("timed out")

// withTimeout returns a context that ends with cause errTimeout after d on the client's clock.
func (c *Client) withTimeout(ctx context.Context, d time.Duration) (context.Context, func()) {
	ctx2, cancel := context.WithCancelCause(ctx)
	tm := c.clock.NewTimer(d)
	stop := make(chan struct{})
	go func() {
		select {
		case <-tm.C():
			cancel(errTimeout)
		case <-stop:
		case <-ctx2.Done():
		}
	}()
	return ctx2, func() {
		tm.Stop()
		close(stop)
		cancel(nil)
	}
}

// transportErr turns an error of the transport into ErrUnavailable, unless the caller ended it.
func transportErr(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errTimeout) {
		return fmt.Errorf("%w: no answer in time", contract.ErrUnavailable)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %v", contract.ErrUnavailable, err)
}

// ownerCtx adds the owner login to the outgoing gRPC metadata.
func (c *Client) ownerCtx(ctx context.Context) context.Context {
	token := OwnerToken(c.cfg.OwnerIssuer, c.cfg.OwnerSubject, c.clock.Now())
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// ---- A2A ----

type wirePart struct {
	Text string `json:"text"`
}

type wireMessage struct {
	MessageID  string         `json:"messageId"`
	Role       string         `json:"role"`
	TaskID     string         `json:"taskId,omitempty"`
	ContextID  string         `json:"contextId,omitempty"`
	Parts      []wirePart     `json:"parts"`
	Extensions []string       `json:"extensions,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type wireTask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State     string `json:"state"`
		Timestamp string `json:"timestamp"`
		Message   *struct {
			Metadata map[string]json.RawMessage `json:"metadata"`
		} `json:"message"`
	} `json:"status"`
}

var states = map[string]contract.TaskState{
	"TASK_STATE_SUBMITTED":      contract.TaskSubmitted,
	"TASK_STATE_WORKING":        contract.TaskWorking,
	"TASK_STATE_INPUT_REQUIRED": contract.TaskInputRequired,
	"TASK_STATE_COMPLETED":      contract.TaskCompleted,
	"TASK_STATE_FAILED":         contract.TaskFailed,
	"TASK_STATE_CANCELED":       contract.TaskCanceled,
	"TASK_STATE_REJECTED":       contract.TaskRejected,
	// The connector cannot log anyone in on behalf of a task; the turn ends here.
	"TASK_STATE_AUTH_REQUIRED": contract.TaskFailed,
}

// settled says that Follow can stop: the task ended or waits for an answer.
func settled(s contract.TaskState) bool {
	switch s {
	case contract.TaskCompleted, contract.TaskFailed, contract.TaskCanceled, contract.TaskRejected, contract.TaskInputRequired:
		return true
	}
	return false
}

// live says that the task still runs or waits.
func live(s contract.TaskState) bool {
	return s == contract.TaskSubmitted || s == contract.TaskWorking || s == contract.TaskInputRequired
}

func (w *wireTask) task() (contract.Task, error) {
	state, ok := states[w.Status.State]
	if !ok {
		return contract.Task{}, fmt.Errorf("%w: unknown task state %q", contract.ErrUnavailable, w.Status.State)
	}
	sid, err := uuid.Parse(w.ContextID)
	if err != nil {
		return contract.Task{}, fmt.Errorf("%w: task %q has no session id", contract.ErrUnavailable, w.ID)
	}
	t := contract.Task{ID: w.ID, SessionID: sid, State: state}
	if state == contract.TaskInputRequired && w.Status.Message != nil {
		t.Ask = parseAsk(w.Status.Message.Metadata[hitlURI])
	}
	return t, nil
}

func parseAsk(raw json.RawMessage) *contract.Ask {
	var p struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Questions []struct {
			Question string   `json:"question"`
			Choices  []string `json:"choices"`
			Multiple bool     `json:"multiple"`
		} `json:"questions"`
		Tools []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"tools"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
		return nil
	}
	switch p.Type {
	case "ask_user_request":
		a := &contract.Ask{ID: p.ID, Kind: contract.AskQuestion}
		for _, q := range p.Questions {
			a.Questions = append(a.Questions, contract.Question{Text: q.Question, Choices: q.Choices, Multiple: q.Multiple})
		}
		return a
	case "tool_approval_request":
		a := &contract.Ask{ID: p.ID, Kind: contract.AskApproval}
		for _, t := range p.Tools {
			a.Approvals = append(a.Approvals, contract.Approval{ID: t.ID, Name: t.Name})
		}
		return a
	}
	return nil
}

type rpcEnvelope struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

func (c *Client) newRequest(ctx context.Context, a contract.AgentRef, method string, params any) (*http.Request, error) {
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": uuid.NewString(), "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/agents/"+a.Namespace+"/"+a.Name, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+OwnerToken(c.cfg.OwnerIssuer, c.cfg.OwnerSubject, c.clock.Now()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", a2aVersion)
	req.Header.Set("A2A-Extensions", hitlURI)
	return req, nil
}

// decode reads the answer of a call. Anything that is not a JSON-RPC answer, including the empty
// 200 of kagent's catch-all, is ErrUnavailable.
func decode(status int, data []byte, out any) error {
	switch {
	case status >= 500:
		return fmt.Errorf("%w: HTTP %d", contract.ErrUnavailable, status)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("%w: HTTP %d, login refused", contract.ErrRejected, status)
	case status != http.StatusOK:
		return fmt.Errorf("%w: HTTP %d", contract.ErrRejected, status)
	case len(bytes.TrimSpace(data)) == 0:
		return fmt.Errorf("%w: empty answer", contract.ErrUnavailable)
	}
	var env rpcEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("%w: answer is not JSON-RPC", contract.ErrUnavailable)
	}
	if env.Error != nil {
		return env.Error.err()
	}
	if len(env.Result) == 0 {
		return fmt.Errorf("%w: answer has no result", contract.ErrUnavailable)
	}
	if err := json.Unmarshal(env.Result, out); err != nil {
		return fmt.Errorf("%w: unreadable result", contract.ErrUnavailable)
	}
	return nil
}

func (c *Client) rpc(ctx context.Context, a contract.AgentRef, method string, params, out any, timeout time.Duration) error {
	ctx, done := c.withTimeout(ctx, timeout)
	defer done()
	req, err := c.newRequest(ctx, a, method, params)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return transportErr(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return transportErr(ctx, err)
	}
	return decode(resp.StatusCode, data, out)
}

func (c *Client) taskCall(ctx context.Context, a contract.AgentRef, method string, params any, wrapped bool, timeout time.Duration) (contract.Task, error) {
	var w wireTask
	if wrapped { // SendMessage wraps the task in result.task
		var res struct {
			Task *wireTask `json:"task"`
		}
		if err := c.rpc(ctx, a, method, params, &res, timeout); err != nil {
			return contract.Task{}, err
		}
		if res.Task == nil {
			return contract.Task{}, fmt.Errorf("%w: answer holds no task", contract.ErrUnavailable)
		}
		w = *res.Task
	} else if err := c.rpc(ctx, a, method, params, &w, timeout); err != nil {
		return contract.Task{}, err
	}
	return w.task()
}

func (c *Client) sendMessage(ctx context.Context, a contract.AgentRef, m wireMessage) (contract.Task, error) {
	params := map[string]any{"message": m, "configuration": map[string]any{"returnImmediately": true}}
	// The send waits for a free worker for up to KAGENT_SEND_TIMEOUT; kagent answers after about 60 s.
	return c.taskCall(ctx, a, "SendMessage", params, true, c.cfg.SendTimeout)
}

// Send starts a turn. The same messageID never starts a second turn.
func (c *Client) Send(ctx context.Context, a contract.AgentRef, session uuid.UUID, messageID, text string) (contract.Task, error) {
	return c.sendMessage(ctx, a, wireMessage{
		MessageID: messageID, Role: "ROLE_USER", ContextID: session.String(), Parts: []wirePart{{Text: text}},
	})
}

// Answer gives the answers to the questions of t.Ask, one list per question.
func (c *Client) Answer(ctx context.Context, a contract.AgentRef, t contract.Task, messageID string, answers [][]string) (contract.Task, error) {
	if t.Ask == nil || t.Ask.Kind != contract.AskQuestion || len(answers) != len(t.Ask.Questions) {
		return contract.Task{}, errors.New("kagent: answers do not match the questions of the task")
	}
	wire := make([]map[string][]string, len(answers))
	var text []string
	for i, ans := range answers {
		wire[i] = map[string][]string{"answer": ans}
		text = append(text, ans...)
	}
	return c.sendMessage(ctx, a, c.hitlMessage(t, messageID, strings.Join(text, ", "), map[string]any{
		"type": "ask_user_response", "id": t.Ask.ID, "answers": wire,
	}))
}

// Decline refuses every approval of t.Ask.
func (c *Client) Decline(ctx context.Context, a contract.AgentRef, t contract.Task, messageID, reason string) (contract.Task, error) {
	if t.Ask == nil || t.Ask.Kind != contract.AskApproval {
		return contract.Task{}, errors.New("kagent: the task waits for no approval")
	}
	decisions := make([]map[string]any, len(t.Ask.Approvals))
	for i, ap := range t.Ask.Approvals {
		d := map[string]any{"id": ap.ID, "approved": false}
		if reason != "" {
			d["rejection_reason"] = reason
		}
		decisions[i] = d
	}
	text := reason
	if text == "" {
		text = "declined"
	}
	return c.sendMessage(ctx, a, c.hitlMessage(t, messageID, text, map[string]any{
		"type": "tool_approval_response", "approvals": decisions,
	}))
}

func (c *Client) hitlMessage(t contract.Task, messageID, text string, payload map[string]any) wireMessage {
	return wireMessage{
		MessageID: messageID, Role: "ROLE_USER", TaskID: t.ID, ContextID: t.SessionID.String(),
		Parts: []wirePart{{Text: text}}, Extensions: []string{hitlURI}, Metadata: map[string]any{hitlURI: payload},
	}
}

// GetTask returns the stored state of a task.
func (c *Client) GetTask(ctx context.Context, a contract.AgentRef, taskID string) (contract.Task, error) {
	return c.taskCall(ctx, a, "GetTask", map[string]any{"id": taskID, "historyLength": 0}, false, callTimeout)
}

// ActiveTask returns the newest task of the session that still runs or waits.
func (c *Client) ActiveTask(ctx context.Context, a contract.AgentRef, session uuid.UUID) (contract.Task, bool, error) {
	var best *wireTask
	var bestAt time.Time
	token := ""
	for page := 0; page < 50; page++ {
		params := map[string]any{"contextId": session.String(), "pageSize": 100, "historyLength": 0}
		if token != "" {
			params["pageToken"] = token
		}
		var res struct {
			Tasks         []wireTask `json:"tasks"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := c.rpc(ctx, a, "ListTasks", params, &res, callTimeout); err != nil {
			return contract.Task{}, false, err
		}
		for i := range res.Tasks {
			w := &res.Tasks[i]
			if !live(states[w.Status.State]) {
				continue
			}
			at, _ := time.Parse(time.RFC3339Nano, w.Status.Timestamp)
			if best == nil || at.After(bestAt) {
				best, bestAt = w, at
			}
		}
		if res.NextPageToken == "" {
			break
		}
		token = res.NextPageToken
	}
	if best == nil {
		return contract.Task{}, false, nil
	}
	t, err := best.task()
	return t, err == nil, err
}

// Cancel stops the turn of a task. A second cancel is harmless.
func (c *Client) Cancel(ctx context.Context, a contract.AgentRef, taskID string) error {
	var w wireTask
	return c.rpc(ctx, a, "CancelTask", map[string]any{"id": taskID}, &w, callTimeout)
}

// Follow returns when the task is in a final state or waits for an answer. It reads the stream of
// the task and asks for the task every 3 s while it has none. It has no timeout of its own: a tool
// call can be silent for a long time; the context ends it.
func (c *Client) Follow(ctx context.Context, a contract.AgentRef, taskID string) (contract.Task, error) {
	for {
		t, err := c.GetTask(ctx, a, taskID)
		switch {
		case err == nil && settled(t.State):
			return t, nil
		case err != nil && !errors.Is(err, contract.ErrUnavailable):
			return contract.Task{}, err
		case ctx.Err() != nil:
			return contract.Task{}, ctx.Err()
		}
		if err == nil {
			sawEnd := c.stream(ctx, a, taskID)
			// The task can have ended between the two calls, and then kagent refuses the stream:
			// look once more before waiting.
			if t, err = c.GetTask(ctx, a, taskID); err == nil && settled(t.State) {
				return t, nil
			}
			if sawEnd {
				continue
			}
		}
		if err := c.sleep(ctx, pollInterval); err != nil {
			return contract.Task{}, err
		}
	}
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	tm := c.clock.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// stream reads SubscribeToTask until it ends. It says whether it saw a task that ended or waits.
func (c *Client) stream(ctx context.Context, a contract.AgentRef, taskID string) bool {
	req, err := c.newRequest(ctx, a, "SubscribeToTask", map[string]any{"id": taskID})
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.hc.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return false
	}
	r := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		line, err := readLine(r)
		if err != nil {
			return false
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		var ev struct {
			Result struct {
				Task         *wireTask `json:"task"`
				StatusUpdate *wireTask `json:"statusUpdate"`
			} `json:"result"`
			Error *rpcError `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(data)), &ev) != nil || ev.Error != nil {
			return false
		}
		for _, w := range []*wireTask{ev.Result.Task, ev.Result.StatusUpdate} {
			if w != nil && settled(states[w.Status.State]) {
				return true
			}
		}
	}
}

// readLine reads one line of at most maxEvent bytes.
func readLine(r *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		chunk, isPrefix, err := r.ReadLine()
		if err != nil {
			return "", err
		}
		sb.Write(chunk)
		if sb.Len() > maxEvent {
			return "", errors.New("event too large")
		}
		if !isPrefix {
			return sb.String(), nil
		}
	}
}

// ---- gRPC ----

// CreateSession returns the same session for the same requestID.
func (c *Client) CreateSession(ctx context.Context, a contract.AgentRef, requestID, name string) (uuid.UUID, error) {
	ctx, done := c.withTimeout(c.ownerCtx(ctx), callTimeout)
	defer done()
	res, err := c.sessions.CreateSession(ctx, &apiv1.CreateSessionRequest{
		Agent:     &apiv1.ResourceReference{Namespace: a.Namespace, Name: a.Name},
		RequestId: requestID,
		Name:      name,
	})
	if err != nil {
		return uuid.Nil, c.grpcErr(ctx, err, false)
	}
	id, err := uuid.Parse(res.GetSession().GetId())
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: session without id", contract.ErrUnavailable)
	}
	return id, nil
}

// RevertSession puts a crashed runtime back to its last snapshot.
func (c *Client) RevertSession(ctx context.Context, session uuid.UUID) error {
	ctx, done := c.withTimeout(c.ownerCtx(ctx), callTimeout)
	defer done()
	_, err := c.sessions.RevertSession(ctx, &apiv1.RevertSessionRequest{SessionId: session.String()})
	return c.grpcErr(ctx, err, false)
}

func (c *Client) grpcErr(ctx context.Context, err error, unauth bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(context.Cause(ctx), errTimeout) {
		return fmt.Errorf("%w: no answer in time", contract.ErrUnavailable)
	}
	return grpcErr(err, unauth)
}

// ListAgents returns every agent the owner can see.
func (c *Client) ListAgents(ctx context.Context) ([]contract.AgentInfo, error) {
	var out []contract.AgentInfo
	token := ""
	for page := 0; page < 100; page++ {
		res, err := func() (*apiv1.ListAgentsResponse, error) {
			ctx, done := c.withTimeout(c.ownerCtx(ctx), callTimeout)
			defer done()
			res, err := c.agents.ListAgents(ctx, &apiv1.ListAgentsRequest{Page: &apiv1.PageRequest{Limit: 100, PageToken: token}})
			return res, c.grpcErr(ctx, err, false)
		}()
		if err != nil {
			return nil, err
		}
		for _, ag := range res.GetAgents() {
			out = append(out, agentInfo(ag))
		}
		if token = res.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	return out, nil
}

// agentInfo reads the description and the Ready condition from the agent resource.
func agentInfo(ag *apiv1.Agent) contract.AgentInfo {
	info := contract.AgentInfo{Ref: contract.AgentRef{Namespace: ag.GetRef().GetNamespace(), Name: ag.GetRef().GetName()}}
	res := ag.GetResource().GetValue().AsMap()
	if spec, ok := res["spec"].(map[string]any); ok {
		if tpl, ok := spec["template"].(map[string]any); ok {
			if inline, ok := tpl["inline"].(map[string]any); ok {
				info.Description, _ = inline["description"].(string)
			}
		}
	}
	if st, ok := res["status"].(map[string]any); ok {
		conds, _ := st["conditions"].([]any)
		for _, cd := range conds {
			m, _ := cd.(map[string]any)
			if m["type"] == "Ready" && m["status"] == "True" {
				info.Ready = true
			}
		}
	}
	return info
}
