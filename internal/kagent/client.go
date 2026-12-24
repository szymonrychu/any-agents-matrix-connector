// Package kagent is the client of the kagent controller: agent turns over A2A (JSON-RPC, version
// 1.0), sessions, agents and identity lookups over gRPC on the same port.
package kagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/errordetails"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	apiv1 "github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/gen/kagent/api/v1"
)

const (
	hitlURI = "https://kagent.dev/extensions/hitl/v1"

	// pollInterval is how often Follow asks for the task when it has no stream.
	pollInterval = 3 * time.Second
	// callTimeout bounds every call but Send, Answer, Decline (KAGENT_SEND_TIMEOUT) and Follow's stream.
	callTimeout = 30 * time.Second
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
	mu       sync.Mutex
	warned   sync.Map // task states already logged
	a2a      map[contract.AgentRef]*a2aclient.Client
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
	conn, err := grpc.NewClient(net.JoinHostPort(u.Hostname(), port), grpc.WithTransportCredentials(creds), grpc.WithNoProxy())
	if err != nil {
		return nil, fmt.Errorf("kagent: %w", err)
	}
	c := &Client{
		cfg:      cfg,
		base:     strings.TrimRight(u.Scheme+"://"+u.Host, "/"),
		hc:       newHTTPClient(),
		conn:     conn,
		sessions: apiv1.NewSessionServiceClient(conn),
		agents:   apiv1.NewAgentServiceClient(conn),
		identity: apiv1.NewAgentIdentityServiceClient(conn),
		clock:    realClock{},
		a2a:      map[contract.AgentRef]*a2aclient.Client{},
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// maxAnswer is the largest answer to a call that is not a stream; it fits the 10 MB events of the
// A2A SDK. A larger one is an error, not memory.
const maxAnswer = 10 << 20

var errTooLarge = errors.New("answer too large")

// newHTTPClient returns the client of the A2A calls. It has no total timeout (a stream can be
// silent for hours), follows no redirect (the owner login must not travel to another address)
// and reads at most maxAnswer bytes of an answer that is not a stream.
func newHTTPClient() *http.Client {
	// No proxy from the environment: the owner login goes over this connection.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Transport:     limitTransport{tr},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type limitTransport struct{ next http.RoundTripper }

func (t limitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil || strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return resp, err
	}
	note, _ := r.Context().Value(noteKey{}).(*sizeNote)
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: maxAnswer, note: note, length: resp.ContentLength}
	return resp, nil
}

// sizeNote lets a call learn that its answer was over the limit: the SDK hides the error.
type sizeNote struct {
	hit  atomic.Bool
	size atomic.Int64 // the length kagent announced, else the limit
}

type noteKey struct{}

// tooLarge is ErrTooLarge with the size, for the log; the size is never part of the text.
type tooLarge struct{ size int64 }

func (e *tooLarge) Error() string        { return contract.ErrAnswerTooLarge.Error() }
func (e *tooLarge) Is(target error) bool { return target == contract.ErrAnswerTooLarge }

type limitedBody struct {
	io.ReadCloser
	left   int64
	note   *sizeNote
	length int64
}

func (b *limitedBody) over() {
	if b.note == nil {
		return
	}
	size := b.length
	if size < maxAnswer {
		size = maxAnswer + 1
	}
	b.note.size.Store(size)
	b.note.hit.Store(true)
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		b.over()
		return 0, errTooLarge
	}
	if int64(len(p)) > b.left+1 {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		b.over()
		return n, errTooLarge
	}
	return n, err
}

// Close releases the connections.
func (c *Client) Close() error {
	c.mu.Lock()
	for _, cl := range c.a2a {
		_ = cl.Destroy()
	}
	c.mu.Unlock()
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

// ownerCtx adds the owner login to the outgoing gRPC metadata.
func (c *Client) ownerCtx(ctx context.Context) context.Context {
	token := OwnerToken(c.cfg.OwnerIssuer, c.cfg.OwnerSubject, c.clock.Now())
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// ---- A2A ----

var states = map[a2a.TaskState]contract.TaskState{
	a2a.TaskStateSubmitted:     contract.TaskSubmitted,
	a2a.TaskStateWorking:       contract.TaskWorking,
	a2a.TaskStateInputRequired: contract.TaskInputRequired,
	a2a.TaskStateCompleted:     contract.TaskCompleted,
	a2a.TaskStateFailed:        contract.TaskFailed,
	a2a.TaskStateCanceled:      contract.TaskCanceled,
	a2a.TaskStateRejected:      contract.TaskRejected,
	// The connector cannot log anyone in on behalf of a task; the turn ends here.
	a2a.TaskStateAuthRequired: contract.TaskFailed,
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

// toTask reads a task. A state this client does not know is an error and is logged once, by state
// only (the SDK reads every unknown name as TASK_STATE_UNSPECIFIED, a2a/core.go:322-335, so that is
// the name that can be logged); callers that poll go on polling.
func (c *Client) toTask(w *a2a.Task) (contract.Task, error) {
	state, ok := states[w.Status.State]
	if !ok {
		if _, seen := c.warned.LoadOrStore(w.Status.State, true); !seen {
			slog.Warn("kagent: unknown task state", "state", w.Status.State.String())
		}
		return contract.Task{}, fmt.Errorf("%w: unknown task state %q", contract.ErrUnavailable, w.Status.State)
	}
	sid, err := uuid.Parse(w.ContextID)
	if err != nil {
		return contract.Task{}, fmt.Errorf("%w: task %q has no session id", contract.ErrUnavailable, w.ID)
	}
	t := contract.Task{ID: string(w.ID), SessionID: sid, State: state}
	if state == contract.TaskInputRequired && w.Status.Message != nil {
		if raw, err := json.Marshal(w.Status.Message.Metadata[hitlURI]); err == nil {
			t.Ask = parseAsk(raw)
		}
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
		// The request has no id of its own; the ids of its tools say which request it is.
		a := &contract.Ask{Kind: contract.AskApproval}
		ids := make([]string, 0, len(p.Tools))
		for _, t := range p.Tools {
			a.Approvals = append(a.Approvals, contract.Approval{ID: t.ID, Name: t.Name})
			ids = append(ids, t.ID)
		}
		a.ID = "approval:" + strings.Join(ids, ",")
		return a
	}
	return nil
}

// a2aErr maps an error of the SDK to the errors of contract.Kagent. Text of an error that is not
// the server's own error is left out: the SDK can put the answer, which may hold a file, into it.
func (c *Client) a2aErr(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errTimeout) {
		return fmt.Errorf("%w: no answer in time", contract.ErrUnavailable)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ae *a2a.Error
	if errors.As(err, &ae) {
		var base error
		switch {
		case errors.Is(err, a2a.ErrTaskNotFound):
			base = contract.ErrNotFound
		case errors.Is(err, a2a.ErrUnsupportedOperation):
			base = contract.ErrBusy
			if errorInfoReason(ae) == reasonNotAccepted {
				base = contract.ErrNotAccepted
			}
		case errors.Is(err, a2a.ErrInternalError), errors.Is(err, a2a.ErrServerError):
			base = contract.ErrUnavailable
		default: // wrong agent, login refused, bad request, unsupported version
			base = contract.ErrRejected
		}
		return fmt.Errorf("%w: %s", base, ae.Message)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%w: %v", contract.ErrUnavailable, ue)
	}
	return fmt.Errorf("%w: unreadable answer", contract.ErrUnavailable)
}

// reasonNotAccepted is in error.data[0].metadata.reason; error.data[0].reason alone says
// UNSUPPORTED_OPERATION for both kinds of -32004.
const reasonNotAccepted = "KAGENT_SEND_NOT_ACCEPTED"

// errorInfoReason reads metadata.reason from any entry of error.data, with or without @type: an
// entry without it reaches us as Details.
func errorInfoReason(e *a2a.Error) string {
	for _, m := range append([]map[string]any{e.Details}, detailValues(e.TypedDetails)...) {
		switch meta := m["metadata"].(type) {
		case map[string]string:
			if r := meta["reason"]; r != "" {
				return r
			}
		case map[string]any:
			if r, _ := meta["reason"].(string); r != "" {
				return r
			}
		}
	}
	return ""
}

func detailValues(ds []*errordetails.Typed) []map[string]any {
	out := make([]map[string]any, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.Value)
	}
	return out
}

// client returns the SDK client of an agent: JSON-RPC at /agents/<ns>/<name>, protocol 1.0, over
// the http.Client without a total timeout.
func (c *Client) client(ctx context.Context, a contract.AgentRef) (*a2aclient.Client, error) {
	if err := validAgent(a); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cl := c.a2a[a]; cl != nil {
		return cl, nil
	}
	cl, err := a2aclient.NewFromEndpoints(ctx,
		[]*a2a.AgentInterface{a2a.NewAgentInterface(c.base+"/agents/"+a.Namespace+"/"+a.Name, a2a.TransportProtocolJSONRPC)},
		a2aclient.WithDefaultsDisabled(), a2aclient.WithJSONRPCTransport(c.hc))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", contract.ErrUnavailable, err)
	}
	c.a2a[a] = cl
	return cl, nil
}

var (
	dnsLabel     = regexp.MustCompile(`\A[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\z`)
	dnsSubdomain = regexp.MustCompile(`\A[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*\z`)
)

// validAgent checks that the agent is a DNS label and a DNS subdomain, as kagent requires; both
// become part of a URL path, so nothing else gets through.
func validAgent(a contract.AgentRef) error {
	if !dnsLabel.MatchString(a.Namespace) || len(a.Name) > 253 || !dnsSubdomain.MatchString(a.Name) {
		return fmt.Errorf("%w: invalid agent namespace or name", contract.ErrRejected)
	}
	return nil
}

// callCtx adds the owner login and the hitl extension to a call; the SDK adds A2A-Version.
func (c *Client) callCtx(ctx context.Context) context.Context {
	return a2aclient.AttachServiceParams(ctx, a2aclient.ServiceParams{
		"Authorization":        {"Bearer " + OwnerToken(c.cfg.OwnerIssuer, c.cfg.OwnerSubject, c.clock.Now())},
		a2a.SvcParamExtensions: {hitlURI},
	})
}

// call runs f against the SDK client of the agent, under the timeout.
func call[T any](c *Client, ctx context.Context, a contract.AgentRef, timeout time.Duration, f func(context.Context, *a2aclient.Client) (T, error)) (T, error) {
	var zero T
	ctx, done := c.withTimeout(ctx, timeout)
	defer done()
	cl, err := c.client(ctx, a)
	if err != nil {
		return zero, err
	}
	note := &sizeNote{}
	v, err := f(c.callCtx(context.WithValue(ctx, noteKey{}, note)), cl)
	if err != nil {
		if note.hit.Load() {
			return zero, &tooLarge{size: note.size.Load()}
		}
		return zero, c.a2aErr(ctx, err)
	}
	return v, nil
}

// sendMessage sends m. An answer over the size limit means kagent took the message (a turn is
// started or the answer taken), so it is not ErrUnavailable: the task is looked up in the list of
// the session's tasks, which has no artifacts. taskID names the task to find; empty is the newest.
func (c *Client) sendMessage(ctx context.Context, a contract.AgentRef, session uuid.UUID, taskID string, m *a2a.Message) (contract.Task, error) {
	// The send waits for a free worker for up to KAGENT_SEND_TIMEOUT; kagent answers after about 60 s.
	res, err := call(c, ctx, a, c.cfg.SendTimeout, func(ctx context.Context, cl *a2aclient.Client) (a2a.SendMessageResult, error) {
		return cl.SendMessage(ctx, &a2a.SendMessageRequest{Message: m, Config: &a2a.SendMessageConfig{ReturnImmediately: true}})
	})
	if errors.Is(err, contract.ErrAnswerTooLarge) {
		return c.findTask(ctx, a, session, taskID, err)
	}
	if err != nil {
		return contract.Task{}, err
	}
	task, ok := res.(*a2a.Task)
	if !ok {
		return contract.Task{}, fmt.Errorf("%w: answer holds no task", contract.ErrUnavailable)
	}
	return c.toTask(task)
}

// findTask finds a task of the session in the list, which carries no artifacts: the one with id
// taskID, or the newest when taskID is empty. big is the too-large error that led here. What is
// still too large is logged once, by size, and returned as ErrTooLarge.
func (c *Client) findTask(ctx context.Context, a contract.AgentRef, session uuid.UUID, taskID string, big error) (contract.Task, error) {
	var best *a2a.Task
	var bestAt time.Time
	err := c.eachTask(ctx, a, session, func(w *a2a.Task) {
		var at time.Time
		if w.Status.Timestamp != nil {
			at = *w.Status.Timestamp
		}
		switch {
		case taskID != "":
			if string(w.ID) == taskID {
				best = w
			}
		case best == nil || !at.Before(bestAt): // the list is oldest first
			best, bestAt = w, at
		}
	})
	if errors.Is(err, contract.ErrAnswerTooLarge) {
		big = err
	}
	if errors.Is(big, contract.ErrAnswerTooLarge) && (err != nil || best == nil) {
		c.logTooLarge(session, taskID, big)
		return contract.Task{}, contract.ErrAnswerTooLarge
	}
	if err != nil {
		return contract.Task{}, err
	}
	if best == nil {
		return contract.Task{}, fmt.Errorf("%w: task not in the session", contract.ErrNotFound)
	}
	return c.toTask(best)
}

// logTooLarge logs once per session and task that an answer is too large: the size, no content.
func (c *Client) logTooLarge(session uuid.UUID, taskID string, err error) {
	var tl *tooLarge
	if !errors.As(err, &tl) {
		return
	}
	if _, seen := c.warned.LoadOrStore(session.String()+"/"+taskID, true); !seen {
		slog.Warn("kagent: answer too large to read", "session", session.String(), "task", taskID, "bytes_at_least", tl.size, "limit", maxAnswer)
	}
}

// eachTask calls f for every task of the session, oldest first, without artifacts.
func (c *Client) eachTask(ctx context.Context, a contract.AgentRef, session uuid.UUID, f func(*a2a.Task)) error {
	token := ""
	zero := 0
	for page := 0; page < 50; page++ {
		res, err := call(c, ctx, a, callTimeout, func(ctx context.Context, cl *a2aclient.Client) (*a2a.ListTasksResponse, error) {
			return cl.ListTasks(ctx, &a2a.ListTasksRequest{ContextID: session.String(), PageSize: 100, PageToken: token, HistoryLength: &zero})
		})
		if err != nil {
			return err
		}
		for _, w := range res.Tasks {
			f(w)
		}
		if res.NextPageToken == "" {
			return nil
		}
		token = res.NextPageToken
	}
	return nil
}

// Send starts a turn. The same messageID never starts a second turn.
func (c *Client) Send(ctx context.Context, a contract.AgentRef, session uuid.UUID, messageID, text string) (contract.Task, error) {
	return c.sendMessage(ctx, a, session, "", &a2a.Message{
		ID: messageID, Role: a2a.MessageRoleUser, ContextID: session.String(), Parts: a2a.ContentParts{a2a.NewTextPart(text)},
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
	return c.sendMessage(ctx, a, t.SessionID, t.ID, hitlMessage(t, messageID, strings.Join(text, ", "), map[string]any{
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
	return c.sendMessage(ctx, a, t.SessionID, t.ID, hitlMessage(t, messageID, text, map[string]any{
		"type": "tool_approval_response", "approvals": decisions,
	}))
}

func hitlMessage(t contract.Task, messageID, text string, payload map[string]any) *a2a.Message {
	return &a2a.Message{
		ID: messageID, Role: a2a.MessageRoleUser, TaskID: a2a.TaskID(t.ID), ContextID: t.SessionID.String(),
		Parts: a2a.ContentParts{a2a.NewTextPart(text)}, Extensions: []string{hitlURI}, Metadata: map[string]any{hitlURI: payload},
	}
}

// GetTask returns the stored state of a task. When the task with its artifacts is over the size
// limit, the state comes from the list of the session's tasks, which has none.
func (c *Client) GetTask(ctx context.Context, a contract.AgentRef, session uuid.UUID, taskID string) (contract.Task, error) {
	zero := 0
	task, err := call(c, ctx, a, callTimeout, func(ctx context.Context, cl *a2aclient.Client) (*a2a.Task, error) {
		return cl.GetTask(ctx, &a2a.GetTaskRequest{ID: a2a.TaskID(taskID), HistoryLength: &zero})
	})
	if errors.Is(err, contract.ErrAnswerTooLarge) {
		return c.findTask(ctx, a, session, taskID, err)
	}
	if err != nil {
		return contract.Task{}, err
	}
	return c.toTask(task)
}

// ActiveTask returns the newest task of the session that still runs or waits.
func (c *Client) ActiveTask(ctx context.Context, a contract.AgentRef, session uuid.UUID) (contract.Task, bool, error) {
	var best *a2a.Task
	var bestAt time.Time
	err := c.eachTask(ctx, a, session, func(w *a2a.Task) {
		if !live(states[w.Status.State]) {
			return
		}
		var at time.Time
		if w.Status.Timestamp != nil {
			at = *w.Status.Timestamp
		}
		if best == nil || !at.Before(bestAt) { // the list is oldest first
			best, bestAt = w, at
		}
	})
	if errors.Is(err, contract.ErrAnswerTooLarge) {
		c.logTooLarge(session, "", err)
		return contract.Task{}, false, contract.ErrAnswerTooLarge
	}
	if err != nil {
		return contract.Task{}, false, err
	}
	if best == nil {
		return contract.Task{}, false, nil
	}
	t, err := c.toTask(best)
	return t, err == nil, err
}

// Cancel stops the turn of a task. A second cancel is harmless.
func (c *Client) Cancel(ctx context.Context, a contract.AgentRef, taskID string) error {
	_, err := call(c, ctx, a, callTimeout, func(ctx context.Context, cl *a2aclient.Client) (*a2a.Task, error) {
		return cl.CancelTask(ctx, &a2a.CancelTaskRequest{ID: a2a.TaskID(taskID)})
	})
	return err
}

// streamCheck is how often Follow asks for the task while its stream is open: a stream that stays
// open without its last event would otherwise hide the end of the turn.
const streamCheck = time.Minute

// Follow returns when the task is in a final state or waits for an answer. It reads the stream of
// the task, asks for the task every 3 s while it has none and every minute while it is open. It has
// no timeout of its own: a tool call can be silent for a long time; the context ends it.
//
// answeredAsk is the id of a question the caller has just answered. kagent can still show that
// question for a moment after the answer was taken; an input_required task with that Ask.ID counts
// as working. An empty answeredAsk switches this off.
//
// A task whose state cannot be read at any size ends Follow with ErrTooLarge.
func (c *Client) Follow(ctx context.Context, a contract.AgentRef, session uuid.UUID, taskID, answeredAsk string) (contract.Task, error) {
	stale := func(t contract.Task) bool {
		return answeredAsk != "" && t.State == contract.TaskInputRequired && t.Ask != nil && t.Ask.ID == answeredAsk
	}
	for {
		t, err := c.GetTask(ctx, a, session, taskID)
		switch {
		case err == nil && settled(t.State) && !stale(t):
			return t, nil
		case err != nil && !errors.Is(err, contract.ErrUnavailable):
			return contract.Task{}, err
		case ctx.Err() != nil:
			return contract.Task{}, ctx.Err()
		}
		if err == nil && !stale(t) {
			got, sawEnd := c.watch(ctx, a, session, taskID)
			if got != nil && !stale(*got) {
				return *got, nil
			}
			// The task can have ended between the two calls, and then kagent refuses the stream:
			// look once more before waiting.
			if t, err = c.GetTask(ctx, a, session, taskID); err == nil && settled(t.State) && !stale(t) {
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

// watch reads SubscribeToTask until it ends. It says whether it saw a task that ended or waits,
// and returns the stored task when its own check, every minute, found one that ended or waits.
// The events are looked at and dropped; their content is not kept or logged. It leaves no
// goroutine behind.
func (c *Client) watch(ctx context.Context, a contract.AgentRef, session uuid.UUID, taskID string) (*contract.Task, bool) {
	cl, err := c.client(ctx, a)
	if err != nil {
		return nil, false
	}
	sctx, cancel := context.WithCancel(ctx)
	events := make(chan a2a.TaskState)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer close(events)
		for ev, err := range cl.SubscribeToTask(c.callCtx(sctx), &a2a.SubscribeToTaskRequest{ID: a2a.TaskID(taskID)}) {
			if err != nil {
				return
			}
			var state a2a.TaskState
			switch e := ev.(type) {
			case *a2a.Task:
				state = e.Status.State
			case *a2a.TaskStatusUpdateEvent:
				state = e.Status.State
			}
			select {
			case events <- state:
			case <-sctx.Done():
				return
			}
		}
	}()
	defer func() {
		cancel()
		<-finished
	}()
	for {
		tm := c.clock.NewTimer(streamCheck)
		select {
		case state, ok := <-events:
			tm.Stop()
			if !ok {
				return nil, false
			}
			if settled(states[state]) {
				return nil, true
			}
		case <-tm.C():
			if t, err := c.GetTask(ctx, a, session, taskID); err == nil && settled(t.State) {
				return &t, true
			}
		case <-ctx.Done():
			tm.Stop()
			return nil, false
		}
	}
}

// ---- gRPC ----

// CreateSession returns the same session for the same requestID.
func (c *Client) CreateSession(ctx context.Context, a contract.AgentRef, requestID, name string) (uuid.UUID, error) {
	if err := validAgent(a); err != nil {
		return uuid.Nil, err
	}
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
