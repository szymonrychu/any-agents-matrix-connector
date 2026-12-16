// Package settings is the one place that knows where the configuration of the connector lives:
// the connector's own values and limits, the settings of each room, the access rules, and the
// rights of the agents. A component asks a Source for an immutable Snapshot and decides with it;
// the page and the room commands change the configuration through a Writer.
//
// The configuration lives in the cluster objects (settings/kube). Tables, the old tables of the
// database, stay for the migration and the way back; Memory is the same without either, for tests.
// Every implementation passes the suite of settingstest.
package settings

import (
	"context"
	"errors"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// Errors of a Writer. A caller tells them apart with errors.Is.
var (
	// ErrStale is the error of a patch that names the version of the room's settings that the
	// person saw, when the settings have changed since.
	ErrStale = errors.New("the settings changed since they were read")
	// ErrRuleExists is the error of AddRule for a rule that exists already.
	ErrRuleExists = errors.New("the access rule exists already")
	// ErrManagedElsewhere says that a value is set where this process may not change it, in git.
	ErrManagedElsewhere = errors.New("the value is managed elsewhere")
	// ErrUnavailable says that the place of the configuration cannot be reached; nothing was saved.
	ErrUnavailable = errors.New("the configuration is not reachable")
)

// Source gives the current configuration. A Snapshot never changes: a decision takes one and
// uses it to its end, and the next decision takes a new one.
type Source interface {
	Current(ctx context.Context) (*Snapshot, error)
}

// ConnectorPatch changes the settings of the connector that a person edits; a field that is not
// set keeps its value, and "" clears it.
type ConnectorPatch struct {
	DefaultAgent store.Opt[string] // namespace/name
	Preamble     store.Opt[string]
}

// Writer changes the configuration. Each operation stands alone: a caller that needs several
// writes orders them so that a crash between two never leaves a state that is worse than the one
// before, and so that each can be repeated.
type Writer interface {
	// PatchRoom changes the settings of a room, which need not have any yet. A field that the
	// patch does not set keeps its value. A seen that is not nil is the version of the room that
	// the person saw (Snapshot.RoomVersion); a room that has changed since gives ErrStale and
	// nothing is changed.
	PatchRoom(ctx context.Context, roomID string, patch store.RoomSettingsPatch, seen *string) error
	// AddRule stores the rule and returns it with its number. ErrRuleExists says that it exists.
	AddRule(ctx context.Context, r store.AccessRule) (store.AccessRule, error)
	// DeleteRule removes a rule and says whether there was one.
	DeleteRule(ctx context.Context, id int64) (bool, error)
	// SetRulePreamble sets the preamble of a rule, nil removes it, and says whether the rule exists.
	SetRulePreamble(ctx context.Context, id int64, preamble *string) (bool, error)
	// PatchConnector changes the default agent and the preamble.
	PatchConnector(ctx context.Context, patch ConnectorPatch) error
	// SetAgentRight allows or forbids the agent (namespace/name) to ask for rooms.
	SetAgentRight(ctx context.Context, agent string, mayRequestRooms bool) error
}

// Observer is a Source whose writes are read by a working process that confirms them: a pause
// that empties the queue waits for it.
type Observer interface {
	// WaitObserved waits at most d until the working process uses the room's current settings.
	WaitObserved(ctx context.Context, roomID string, d time.Duration) error
}

// Store reads and writes.
type Store interface {
	Source
	Writer
}

// Limits are the numbers that bound what people and agents may do. They count from the next
// decision after a change.
type Limits struct {
	Turns        TurnLimits
	Agent        AgentLimits
	InboundMedia InboundMediaLimits
	Notes        NotesLimits
	History      HistoryLimits
}

// TurnLimits bound the turns and the messages that start them.
type TurnLimits struct {
	// RunTimeout is the longest turn when neither the room nor the agent sets one.
	RunTimeout         time.Duration
	MaxNewSessions     int           // first turns at the same time
	MaxQueuedPerRoom   int           // waiting messages per room
	MaxInboundChars    int           // longest message kept
	ReplyChunkChars    int           // length of one posted part
	MediaMentionWindow time.Duration // media near a mention joins it
	MemoryRule         string        // instruction about room notes; empty means the built-in text
}

// AgentLimits bound what an agent may send.
type AgentLimits struct {
	SendsPerMinute                 int
	RoomChunksPerHour              int
	RoomRequestsPerHour            int
	AttachmentRequestsPer10Minutes int
	FilesPerSend                   int
	ImageMaxBytes                  int64
	FileMaxBytes                   int64
	RoomFileBytesPerHour           int64
}

// InboundMediaLimits bound the media that people send; larger media is refused.
type InboundMediaLimits struct {
	MaxBytes       int64
	AttachMaxBytes int64 // after conversion
	ImageMaxEdge   int   // images are scaled down to it
	ImageMaxPixels int
}

// NotesLimits bound the notes of a room.
type NotesLimits struct {
	MaxChars        int // all sections of a room together
	SectionMaxChars int // at most MaxChars
}

// HistoryLimits bound what is kept and read of old messages.
type HistoryLimits struct {
	RetentionDays  int
	CrawlMaxEvents int // per room; 0 switches reading old messages off
}

// DefaultLimits are the limits of a connector that sets none.
func DefaultLimits() Limits {
	return Limits{
		Turns: TurnLimits{
			RunTimeout: 30 * time.Minute, MaxNewSessions: 3, MaxQueuedPerRoom: 20, MaxInboundChars: 8000,
			ReplyChunkChars: 4000, MediaMentionWindow: 2 * time.Minute,
		},
		Agent: AgentLimits{
			SendsPerMinute: 20, RoomChunksPerHour: 60, RoomRequestsPerHour: 10, AttachmentRequestsPer10Minutes: 10,
			FilesPerSend: 4, ImageMaxBytes: 8_000_000, FileMaxBytes: 25_000_000, RoomFileBytesPerHour: 209_715_200,
		},
		InboundMedia: InboundMediaLimits{MaxBytes: 26_214_400, AttachMaxBytes: 6_291_456, ImageMaxEdge: 2576, ImageMaxPixels: 16_000_000},
		Notes:        NotesLimits{MaxChars: 20000, SectionMaxChars: 4000},
		History:      HistoryLimits{RetentionDays: 30, CrawlMaxEvents: 2000},
	}
}

// Values are the settings of the connector that no Writer operation changes: they are set where
// the connector is deployed.
type Values struct {
	DefaultPolicy string // deny or allow: for a sender that no rule matches
	GroupTrigger  string // mention or all
	OwnerRoom     string // the room that gets the owner's notices
	Limits        Limits
}

// DefaultValues are the values of a connector that sets none.
func DefaultValues() Values {
	return Values{DefaultPolicy: "deny", GroupTrigger: "mention", Limits: DefaultLimits()}
}

// Connector is everything that is set for the connector as a whole.
type Connector struct {
	DefaultAgent string // namespace/name; answers in rooms without an agent of their own
	Preamble     string // empty means the built-in text
	Values
}
