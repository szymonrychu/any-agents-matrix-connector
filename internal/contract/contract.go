// Package contract holds the types and interfaces that the parts of the connector share. A part
// depends on this package, never on the package that implements the other side.
package contract

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

// Connector is an AgentMatrixConnector object with its token.
type Connector struct {
	Namespace, Name       string
	HomeserverURL, UserID string
	AccessToken           config.Secret
	BotIDs, SelfIDs       []string
	Owners                []string // user ids
}

// Room is an AgentMatrixRoom object.
type Room struct {
	Namespace, Name             string
	Connector                   string
	RoomID, PoolRef             string
	MentionOnly                 bool
	MentionWords                []string
	AllowedSenders              []string
	StartPrompt, FollowupPrompt string // the room's, else the connector's, else the default
	ReplyPrompt, FilePrompt     string
	Allowed                     Allowed
	Created                     time.Time
}

// Allowed is what a room lets a stranger's text do in Claude Code.
type Allowed struct {
	Slash bool // a leading "/" is a command
	At    bool // "@path" attaches the file
	Excl  bool // a "!" message is typed as it is
}

// Key names the room's session in the operator.
func (r Room) Key() string { return "matrix/" + r.Name }

// Allows says whether the sender may talk to the agent; everyone may without AllowedSenders.
func (r Room) Allows(sender string) bool {
	return len(r.AllowedSenders) == 0 || slices.Contains(r.AllowedSenders, sender)
}

// Directory is the room objects of the cluster.
type Directory interface {
	Room(namespace, name string) (Room, bool)
	Rooms(namespace string) []Room                                         // sorted by name, only usable ones
	PoolToken(ctx context.Context, namespace, pool string) (string, error) // reads the Secret each time; ErrOperatorNotFound without it
}

// Status writes the status of the objects.
type Status interface {
	SetRoom(ctx context.Context, namespace, name, reason, message string) error      // empty reason: accepted; returns after the write
	SetConnected(ctx context.Context, namespace, name, reason, message string) error // empty reason: connected
	RoomEvent(namespace, name string, at time.Time)                                  // written later
}

// The reasons of a condition that the parts set.
const (
	ReasonPoolNotFound = "PoolNotFound"
	ReasonEncrypted    = "Encrypted"
	ReasonNotJoined    = "NotJoined"
	ReasonTokenRefused = "TokenRefused"
	ReasonUnreachable  = "Unreachable"
)

// Trigger is what started a message, as the operator keeps it.
type Trigger struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	ID   string `json:"id"`
	From string `json:"from"`
}

// PoolMessage is the body of POST /v1/messages.
type PoolMessage struct {
	ID           string  `json:"id"`
	Namespace    string  `json:"namespace"`
	Pool         string  `json:"pool"`
	Key          string  `json:"key"`
	Text         string  `json:"text"`
	FollowupText string  `json:"followupText"`
	Trigger      Trigger `json:"trigger"`
}

// SessionInfo is what the operator says about a session.
type SessionInfo struct{ UID, Key string }

// Operator is the session operator. Its errors are ErrOperatorNotFound, *OperatorRefused and
// *Unavailable.
type Operator interface {
	Post(ctx context.Context, token string, m PoolMessage) error
	Session(ctx context.Context, token, namespace, name string) (SessionInfo, error)
	Pool(ctx context.Context, token, namespace, pool string) error // nil when token opens the pool
}

// RoomInfo is what a room is called and who is in it.
type RoomInfo struct {
	Name      string
	Encrypted bool
	Members   map[string]string // joined user id to display name
}

// Page is one page of a room's timeline, in the order the server gives it. End is the token for
// the next page in the same direction, empty when there are no more events.
type Page struct {
	Events []json.RawMessage
	End    string
}

// Message is a parsed m.room.message or m.sticker.
type Message struct {
	EventID, RoomID, Sender, Body, ReplyTo, FormattedBody string
	MentionIDs                                            []string
	Media                                                 *Media
	At                                                    time.Time
	Raw                                                   json.RawMessage
}

// Media is the file of a Message as its event describes it: nothing is checked, and a zero
// value means that the event does not say. Kind is image, video, audio, file or sticker.
type Media struct {
	Kind, URL, Mime, Name string
	Size                  int64
	W, H                  int
}

// Matrix is the homeserver as the bot sees it. Its errors are ErrMatrixAuth, ErrForbidden,
// ErrMatrixNotFound, ErrTooLarge and *Unavailable.
type Matrix interface {
	// Send puts one event; the same txnID gives the same event.
	Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (string, error)
	UploadStream(ctx context.Context, body io.Reader, size int64, mime, name string) (mxc string, err error)
	UploadLimit(ctx context.Context) (int64, error) // 0: the server names none
	// Download gives ErrTooLarge when the file has more than maxBytes.
	Download(ctx context.Context, mxc string, maxBytes int64) ([]byte, error)
	Messages(ctx context.Context, roomID, from string, limit int, types []string) (Page, error) // newest first; empty from: now
	// EventToken returns a token for Messages that starts at the event, empty when the server gives none.
	EventToken(ctx context.Context, roomID, eventID string) (string, error)
	Event(ctx context.Context, roomID, eventID string) (json.RawMessage, error)
	RoomInfo(ctx context.Context, roomID string) (RoomInfo, error)
}

// Clients finds the client of a connector object.
type Clients interface {
	Matrix(namespace, connector string) (Matrix, Connector, bool)
}

// Target is who calls a tool and what it may touch.
type Target struct {
	Namespace, Session, UID string
	Room                    Room
	Connector               Connector
	Matrix                  Matrix
}

type targetKey struct{}

// WithTarget returns a context that carries the target.
func WithTarget(ctx context.Context, t Target) context.Context {
	return context.WithValue(ctx, targetKey{}, t)
}

// TargetFrom returns the target set by WithTarget.
func TargetFrom(ctx context.Context) (Target, bool) {
	t, ok := ctx.Value(targetKey{}).(Target)
	return t, ok
}

// ToolModule adds its MCP tools to srv.
type ToolModule interface{ Register(srv *mcp.Server) }

// Metrics counts what the connector does.
type Metrics interface {
	Synced(connector string, at time.Time)
	Inbound(connector, result string) // posted, ignored, refused, unreadable
	Sent(tool, result string)
}
