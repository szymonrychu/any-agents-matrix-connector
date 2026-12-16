package store

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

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

// The structs below are the tables of migrations/0001_init.sql, which also documents them. The
// field names are the column names, a pointer is a nullable column.

// SyncState is the only row of sync_state.
type SyncState struct {
	ID         int
	NextBatch  *string
	FilterID   *string
	UserID     *string
	DeviceID   *string
	LastSyncAt *time.Time
	UpdatedAt  time.Time
}

// Room is a row of rooms.
type Room struct {
	RoomID         string
	Kind           *string
	Name           *string
	Alias          *string
	Encrypted      bool
	MessageRequest bool
	Membership     string
	Inviter        *string
	MemberCount    int
	DiscoveredAt   time.Time
	JoinedAt       *time.Time
	LastEventAt    *time.Time
	UpdatedAt      time.Time
}

// User is a row of users.
type User struct {
	UserID      string
	DisplayName *string
	FacebookID  *string
	FirstSeenAt time.Time
	LastSeenAt  time.Time
}

// RoomMember is a row of room_members.
type RoomMember struct {
	RoomID      string
	UserID      string
	Membership  string
	DisplayName *string
	UpdatedAt   time.Time
}

// AccessRule is a row of access_rules.
type AccessRule struct {
	ID        int64
	List      string
	Kind      string
	Value     string
	Note      *string
	Preamble  *string
	CreatedAt time.Time
}

// AlertRow is a row of alerts.
type AlertRow struct {
	ID         int64
	IdemKey    string
	BodyDigest string
	Link       string
	OutboundID *int64
	CreatedAt  time.Time
}

// AccessRuleID is a row of access_rule_ids: the number of the rule that the cluster object ObjectUID holds.
type AccessRuleID struct {
	ID        int64
	ObjectUID string
	CreatedAt time.Time
}

// RoomSettings is a row of room_settings. A nil Agent means Settings.DefaultAgent.
type RoomSettings struct {
	RoomID             string
	Agent              *string
	Trigger            *string
	AgentsMayInitiate  bool
	AgentsMaySendFiles bool
	AnonymizeNames     bool
	AgentAliases       []string
	Paused             bool
	UpdatedAt          time.Time
}

// Settings is the only row of settings.
type Settings struct {
	ID           int
	DefaultAgent *string
	Preamble     *string
	UpdatedAt    time.Time
}

// AgentPermissions is a row of agent_permissions.
type AgentPermissions struct {
	Agent           string
	MayRequestRooms bool
}

// Inbound is a row of inbound: one received message.
type Inbound struct {
	ID             int64
	EventID        string
	RoomID         string
	Sender         string
	SenderName     *string
	Body           *string
	Mentioned      bool
	OriginTS       *time.Time
	ReceivedAt     time.Time
	Status         string
	Reason         *string
	RunID          *int64
	RuleID         *int64
	MediaKind      *string
	MediaURL       *string
	MediaMime      *string
	MediaSize      *int64
	MediaName      *string
	MediaW         *int
	MediaH         *int
	MediaStatus    *string
	MediaReason    *string
	ReplyToEventID *string
	Source         string
	EditedAt       *time.Time
	Redacted       bool
	Raw            json.RawMessage
}

// Run is a row of runs: one turn of an agent.
type Run struct {
	ID           int64
	RoomID       string
	Agent        string
	Kind         string
	Status       string
	Reason       *string
	SessionID    *uuid.UUID
	RequestID    uuid.UUID
	MessageID    uuid.UUID
	Prompt       *string
	TaskID       *string
	AcceptedAt   *time.Time
	ReceiptSent  bool
	DeadlineAt   *time.Time
	WaitingSince *time.Time
	StartedAt    time.Time
	FinishedAt   *time.Time
}

// Question is a row of questions: one ask of a task.
type Question struct {
	ID         int64
	RunID      int64
	AskID      string
	Kind       string
	Payload    json.RawMessage
	Answers    json.RawMessage
	NextIndex  int
	Status     string
	MessageID  uuid.UUID
	PostedAt   *time.Time
	AnsweredAt *time.Time
}

// Binding is a row of bindings. Without a SessionID it reserves the room for a first run.
type Binding struct {
	ID            int64
	RoomID        string
	SessionID     *uuid.UUID
	Agent         *string
	Origin        string
	RunID         *int64
	SendID        *int64
	CreatedAt     time.Time
	ReleasedAt    *time.Time
	ReleaseReason *string
}

// Outbound is a row of outbound: one event for a room.
type Outbound struct {
	ID           int64
	RoomID       string
	RunID        *int64
	SendID       *int64
	Kind         string
	EventType    string
	Body         string
	RelatesTo    json.RawMessage
	FilePosition *int
	TxnID        string
	EventID      *string
	Status       string
	Reason       *string
	CreatedAt    time.Time
	FirstTryAt   *time.Time
	SentAt       *time.Time
}

// Send is a row of sends: one message or reaction of an agent.
type Send struct {
	ID         int64
	SessionID  uuid.UUID
	Agent      *string
	Kind       string
	RoomID     string
	Text       *string
	Key        *string
	ReplyTo    *string
	RefEventID *string
	EventID    *string
	Status     string
	Reason     *string
	CreatedAt  time.Time
	ClaimedAt  *time.Time
	SentAt     *time.Time
}

// SendFile is a row of send_files.
type SendFile struct {
	SendID     int64
	Position   int
	UploadID   uuid.UUID
	Name       string
	Mime       string
	Msgtype    string
	Size       int64
	SHA256     string // hex
	W          *int
	H          *int
	Data       []byte
	ContentURI *string
}

// Upload is a row of uploads: a one-time address an agent puts a file to.
type Upload struct {
	ID          uuid.UUID
	TokenSHA256 []byte
	SessionID   uuid.UUID
	RoomID      string
	Name        string
	Status      string
	Mime        *string
	Size        *int64
	SHA256      *string // hex
	W           *int
	H           *int
	Data        []byte
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// Download is a row of downloads: a one-time address an agent gets a file from.
type Download struct {
	ID          uuid.UUID
	TokenSHA256 []byte
	SessionID   uuid.UUID
	RoomID      string
	Name        string
	Mime        string
	Size        int64
	SHA256      string // hex
	Data        []byte
	Status      string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// AttachmentFetch is a row of attachment_fetches.
type AttachmentFetch struct {
	ID        int64
	RoomID    string
	InboundID int64
	SessionID uuid.UUID
	CreatedAt time.Time
}

// HistoryCrawl is a row of history_crawls.
type HistoryCrawl struct {
	ID        int64
	RoomID    string
	Status    string
	Reason    *string
	Token     *string
	Events    int
	Inserted  int
	NotBefore *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
	DoneAt    *time.Time
}

// RoomRequest is a row of room_requests.
type RoomRequest struct {
	ID          int64
	Action      string
	TargetKind  *string
	Target      *string
	DisplayName *string
	RoomID      *string
	Candidates  json.RawMessage
	SessionID   *uuid.UUID
	Agent       *string
	Status      string
	Reason      *string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DecidedBy   *string
	DecidedAt   *time.Time
	DoneAt      *time.Time
}

// RoomNoteSection is a row of room_note_sections. UpdatedBy is the agent.
type RoomNoteSection struct {
	RoomID    string
	Section   string
	Body      string
	Version   int
	UpdatedAt time.Time
	UpdatedBy *string
}

// RoomInvite is a row of room_invites: what the inviter calls a room the bot is invited to.
type RoomInvite struct {
	RoomID string
	Name   string
}
