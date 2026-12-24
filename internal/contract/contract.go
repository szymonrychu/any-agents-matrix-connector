// Package contract holds the types and interfaces that the parts of the connector share. A part
// depends on this package and on store, never on the package that implements the other side.
package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// AgentRef names a kagent agent. The database and the settings store it as String writes it.
type AgentRef struct{ Namespace, Name string }

func (a AgentRef) String() string { return a.Namespace + "/" + a.Name }

// kubeName is the form of a namespace and of an agent name. Both become part of a URL path.
var kubeName = regexp.MustCompile(`\A[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\z`)

// ParseAgentRef reads "namespace/name".
func ParseAgentRef(s string) (AgentRef, error) {
	namespace, name, _ := strings.Cut(s, "/")
	if !kubeName.MatchString(namespace) || !kubeName.MatchString(name) {
		return AgentRef{}, fmt.Errorf("agent %q: must be namespace/name", s)
	}
	return AgentRef{Namespace: namespace, Name: name}, nil
}

// Caller is the agent session behind a tool call, proven by kagent.
type Caller struct {
	Agent     AgentRef
	SessionID uuid.UUID
}

// Authenticator finds the caller of a request; ErrUnauthenticated refuses it.
type Authenticator interface {
	Authenticate(r *http.Request) (Caller, error)
}

type callerKey struct{}

// WithCaller returns a context that carries the caller.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerFrom returns the caller set by WithCaller.
func CallerFrom(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(Caller)
	return c, ok
}

// ToolModule adds its MCP tools to srv and its own paths to mux, which serves port 8080 beside /mcp.
type ToolModule interface {
	Register(srv *mcp.Server, mux *http.ServeMux)
}

// TaskState is the state of a kagent task.
type TaskState string

// The states of a task.
const (
	TaskSubmitted     TaskState = "submitted"
	TaskWorking       TaskState = "working"
	TaskInputRequired TaskState = "input_required"
	TaskCompleted     TaskState = "completed"
	TaskFailed        TaskState = "failed"
	TaskCanceled      TaskState = "canceled"
	TaskRejected      TaskState = "rejected"
)

// Task is one turn of a session. Ask is set in state input_required.
type Task struct {
	ID        string
	SessionID uuid.UUID
	State     TaskState
	Ask       *Ask
}

// The kinds of an Ask.
const (
	AskQuestion = "question"
	AskApproval = "approval"
)

// Ask is what a task waits for: answers to Questions or a decision on Approvals, by Kind.
type Ask struct {
	ID        string
	Kind      string
	Questions []Question
	Approvals []Approval
}

// Question is one question; Multiple allows more than one of the Choices.
type Question struct {
	Text     string
	Choices  []string
	Multiple bool
}

// Approval is one tool call that waits for a decision.
type Approval struct{ ID, Name string }

// AgentInfo describes an agent for the page.
type AgentInfo struct {
	Ref         AgentRef
	Description string
	Ready       bool
}

// Kagent is the kagent controller. Its errors are ErrBusy, ErrNotFound, ErrNotAccepted,
// ErrUnavailable, ErrRejected and ErrAnswerTooLarge.
type Kagent interface {
	// CreateSession returns the same session for the same requestID.
	CreateSession(ctx context.Context, a AgentRef, requestID, name string) (uuid.UUID, error)
	RevertSession(ctx context.Context, session uuid.UUID) error
	// Send starts a turn and returns its task. It waits up to KAGENT_SEND_TIMEOUT for a free
	// worker. The same messageID never starts a second turn; after ErrNotAccepted send again with it.
	// With ErrAnswerTooLarge the message was taken: do not send again, find the task with ActiveTask.
	Send(ctx context.Context, a AgentRef, session uuid.UUID, messageID, text string) (Task, error)
	// Answer gives one list of answers per question of t.Ask. After ErrUnavailable from Answer or
	// Decline the answer may or may not have been taken: the caller asks GetTask first and sends
	// again, with the same message id, only when the same ask (Ask.ID) is still open. The task
	// that Answer and Decline return can still show the old ask; see Follow.
	// With ErrAnswerTooLarge the answer was taken: do not send again, find the task with ActiveTask.
	Answer(ctx context.Context, a AgentRef, t Task, messageID string, answers [][]string) (Task, error)
	// Decline refuses every approval of t.Ask. With ErrAnswerTooLarge the decision was taken: do
	// not send again, find the task with ActiveTask.
	Decline(ctx context.Context, a AgentRef, t Task, messageID, reason string) (Task, error)
	// GetTask returns the stored state of a task of the session. kagent returns the artifacts of a
	// task with it, and the files of an agent can make that more than the client reads; the session
	// is there so that the state can then be found through the list of the session's tasks, which
	// carries no artifacts. Send, Answer and Decline do the same, with the session they know. What
	// is still too large is ErrAnswerTooLarge, never ErrUnavailable.
	GetTask(ctx context.Context, a AgentRef, session uuid.UUID, taskID string) (Task, error)
	// ActiveTask returns the task the session works on or waits with, if any.
	ActiveTask(ctx context.Context, a AgentRef, session uuid.UUID) (Task, bool, error)
	// Follow returns when the task is in a final state or input_required. answeredAsk is the
	// Ask.ID of a question the caller has just answered: kagent can show that question for a
	// moment after it took the answer, and an input_required task with that Ask.ID counts as still
	// working. An empty answeredAsk switches this off. Ask.ID is never empty for a question or an
	// approval; an approval's is derived from the ids of its tools. Follow returns ErrAnswerTooLarge
	// when the state of the task cannot be read at any size (see GetTask).
	Follow(ctx context.Context, a AgentRef, session uuid.UUID, taskID, answeredAsk string) (Task, error)
	Cancel(ctx context.Context, a AgentRef, taskID string) error
	ListAgents(ctx context.Context) ([]AgentInfo, error)
	// ResolveIdentity takes the Authorization header value as received, unchanged.
	ResolveIdentity(ctx context.Context, authorization string) (Caller, error)
}

// Page is one page of a room's timeline, in the order the server gives it. End is the token for
// the next page in the same direction, empty when there are no more events.
type Page struct {
	Events     []json.RawMessage
	Start, End string
}

// Matrix is the homeserver as the bot sees it. Its errors are ErrMatrixAuth, ErrForbidden,
// ErrMatrixNotFound, ErrTooLarge and *Unavailable.
type Matrix interface {
	// Send puts one event. Only the outbox calls it; the same txnID gives the same event.
	Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (eventID string, err error)
	// Typing shows or hides the typing notice, which expires after 30 s.
	Typing(ctx context.Context, roomID string, on bool) error
	MarkRead(ctx context.Context, roomID, eventID string) error
	Upload(ctx context.Context, data []byte, mime, name string) (mxc string, err error)
	// Download gives ErrTooLarge when the file has more than maxBytes.
	Download(ctx context.Context, mxc string, maxBytes int64) ([]byte, error)
	// Messages pages from a token in direction "b" or "f"; an empty from starts at the edge of the timeline.
	Messages(ctx context.Context, roomID, from, dir string, limit int, types []string) (Page, error)
	// EventToken returns a token for Messages that starts at the event, empty when the server gives none.
	EventToken(ctx context.Context, roomID, eventID string) (token string, err error)
	Join(ctx context.Context, roomID string) error
	Invite(ctx context.Context, roomID, userID string) error
	CreateDM(ctx context.Context, userID string) (roomID string, err error)
	FindDM(ctx context.Context, userID string) (roomID string, ok bool, err error)
}

// Message and Media are defined in store, which this package imports.
type (
	Message = store.Message
	Media   = store.Media
)

// Verdict says how a message is stored. Status is new or ignored, Reason says why it is ignored,
// RuleID is the access rule that decided.
type Verdict struct {
	Status, Reason string
	RuleID         *int64
	Mentioned      bool
}

// Intake decides about incoming messages and invites. The caller takes the snapshot of the
// configuration once and uses it for the whole decision.
type Intake interface {
	// Decide judges m. It also lets media that the sender sent around a mention join that mention.
	Decide(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, room store.Room, m Message) (Verdict, error)
	MayJoin(ctx context.Context, db store.DB, snap *settings.Snapshot, room store.Room) (bool, error)
}

// SendPolicy decides whether an agent may post to a room at all. The reason is the refusal code,
// empty when it may.
type SendPolicy interface {
	AgentMaySend(ctx context.Context, db store.DB, snap *settings.Snapshot, roomID string) (reason string, err error)
}

// FileClaims turns uploads of the caller into the files of a send. A refusal is a *ToolError.
type FileClaims interface {
	Claim(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, c Caller, roomID string, sendID int64, ids []uuid.UUID) ([]store.SendFile, error)
}

// SyncMetrics counts what the sync loop sees.
type SyncMetrics interface {
	Synced(at time.Time)
	ForeignPost()
	Inbound(status, reason string)
}

// TurnMetrics counts finished turns.
type TurnMetrics interface {
	Turn(result string, d time.Duration)
}

// SendMetrics counts posted and failed events.
type SendMetrics interface {
	Sent(result string)
}

// OwnRoom returns the caller of the context and the room its session is bound to. Without a
// binding the error is the ToolError room_unbound.
func OwnRoom(ctx context.Context, db store.DB) (Caller, string, error) {
	c, ok := CallerFrom(ctx)
	if !ok {
		return Caller{}, "", ErrUnauthenticated
	}
	b, err := store.ActiveBindingForSession(ctx, db, c.SessionID)
	if err != nil {
		return Caller{}, "", err
	}
	if b == nil {
		return Caller{}, "", &ToolError{Code: "room_unbound", Message: "this session is not bound to a chat room"}
	}
	return c, b.RoomID, nil
}

// Wake tells a loop that there is work. Loops also run every 3 s without it.
type Wake chan struct{}

// NewWake returns a Wake that remembers one ring while its loop is busy.
func NewWake() Wake { return make(Wake, 1) }

// Ring never blocks. Rings before the loop looks count as one.
func (w Wake) Ring() {
	select {
	case w <- struct{}{}:
	default:
	}
}
