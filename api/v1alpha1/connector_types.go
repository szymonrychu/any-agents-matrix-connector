package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MatrixConnectorSpec holds the defaults, limits and rights of agents. Unset means the default
// named at each field; the CRD writes no default into the object.
type MatrixConnectorSpec struct {
	// DefaultAgent answers in rooms without an agent of their own.
	DefaultAgent *AgentRef `json:"defaultAgent,omitempty"`
	// Preamble is the template that opens the first prompt of a session (built-in text when unset).
	// +kubebuilder:validation:MaxLength=16384
	Preamble string `json:"preamble,omitempty"`
	// DefaultPolicy is the answer for a sender that no rule matches (Deny when unset).
	DefaultPolicy Policy `json:"defaultPolicy,omitempty"`
	// GroupTrigger is when the bot answers in a group (Mention when unset).
	GroupTrigger Trigger `json:"groupTrigger,omitempty"`
	// OwnerRoomID is the room that gets the owner's notices.
	// +kubebuilder:validation:MaxLength=255
	OwnerRoomID string `json:"ownerRoomID,omitempty"`
	// Agents holds settings per agent.
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Agents []AgentSpec `json:"agents,omitempty"`
	// Turns limits turns and queues.
	Turns *TurnsSpec `json:"turns,omitempty"`
	// AgentLimits limits what agents may send.
	AgentLimits *AgentLimitsSpec `json:"agentLimits,omitempty"`
	// InboundMedia limits the media taken from a chat.
	InboundMedia *InboundMediaSpec `json:"inboundMedia,omitempty"`
	// Notes limits the notes of a room.
	Notes *NotesSpec `json:"notes,omitempty"`
	// History limits the stored and the crawled history.
	History *HistorySpec `json:"history,omitempty"`
}

// AgentSpec is the setting of one agent.
type AgentSpec struct {
	AgentRef `json:",inline"`
	// MayRequestRooms lets the agent ask for rooms (false when unset).
	MayRequestRooms bool `json:"mayRequestRooms,omitempty"`
	// RunTimeout is the time limit of a turn of this agent, when the room sets none.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h)([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))*$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="must be from 1m to 24h"
	RunTimeout *metav1.Duration `json:"runTimeout,omitempty"`
}

// TurnsSpec limits turns and queues.
type TurnsSpec struct {
	// RunTimeout is the longest turn when neither the room nor the agent sets one (30m).
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h)([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))*$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="must be from 1m to 24h"
	RunTimeout *metav1.Duration `json:"runTimeout,omitempty"`
	// MaxNewSessions is the number of first turns at the same time (3).
	// +kubebuilder:validation:Minimum=1
	MaxNewSessions *int32 `json:"maxNewSessions,omitempty"`
	// MaxQueuedPerRoom is the number of waiting messages per room (20).
	// +kubebuilder:validation:Minimum=1
	MaxQueuedPerRoom *int32 `json:"maxQueuedPerRoom,omitempty"`
	// MaxInboundChars is the longest message kept (8000).
	// +kubebuilder:validation:Minimum=100
	MaxInboundChars *int32 `json:"maxInboundChars,omitempty"`
	// ReplyChunkChars is the length of one posted part (4000).
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=20000
	ReplyChunkChars *int32 `json:"replyChunkChars,omitempty"`
	// MediaMentionWindow is how near to a mention media joins it (2m).
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h)([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))*$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="must be at least 1s"
	MediaMentionWindow *metav1.Duration `json:"mediaMentionWindow,omitempty"`
	// MemoryRule is the instruction about room notes (built-in text when unset).
	// +kubebuilder:validation:MaxLength=16384
	MemoryRule string `json:"memoryRule,omitempty"`
}

// AgentLimitsSpec limits what agents may send.
type AgentLimitsSpec struct {
	// SendsPerMinute defaults to 20.
	// +kubebuilder:validation:Minimum=1
	SendsPerMinute *int32 `json:"sendsPerMinute,omitempty"`
	// RoomChunksPerHour defaults to 60.
	// +kubebuilder:validation:Minimum=1
	RoomChunksPerHour *int32 `json:"roomChunksPerHour,omitempty"`
	// RoomRequestsPerHour defaults to 10.
	// +kubebuilder:validation:Minimum=1
	RoomRequestsPerHour *int32 `json:"roomRequestsPerHour,omitempty"`
	// AttachmentRequestsPer10Minutes defaults to 10.
	// +kubebuilder:validation:Minimum=1
	AttachmentRequestsPer10Minutes *int32 `json:"attachmentRequestsPer10Minutes,omitempty"`
	// FilesPerSend defaults to 4.
	// +kubebuilder:validation:Minimum=1
	FilesPerSend *int32 `json:"filesPerSend,omitempty"`
	// ImageMaxBytes defaults to 8000000.
	// +kubebuilder:validation:Minimum=1
	ImageMaxBytes *int64 `json:"imageMaxBytes,omitempty"`
	// FileMaxBytes defaults to 25000000.
	// +kubebuilder:validation:Minimum=1
	FileMaxBytes *int64 `json:"fileMaxBytes,omitempty"`
	// RoomFileBytesPerHour defaults to 209715200.
	// +kubebuilder:validation:Minimum=1
	RoomFileBytesPerHour *int64 `json:"roomFileBytesPerHour,omitempty"`
}

// InboundMediaSpec limits the media taken from a chat.
type InboundMediaSpec struct {
	// MaxBytes defaults to 26214400.
	// +kubebuilder:validation:Minimum=1
	MaxBytes *int64 `json:"maxBytes,omitempty"`
	// AttachMaxBytes is the size after conversion (6291456).
	// +kubebuilder:validation:Minimum=1
	AttachMaxBytes *int64 `json:"attachMaxBytes,omitempty"`
	// ImageMaxEdge defaults to 2576.
	// +kubebuilder:validation:Minimum=1
	ImageMaxEdge *int32 `json:"imageMaxEdge,omitempty"`
	// ImageMaxPixels defaults to 16000000.
	// +kubebuilder:validation:Minimum=1
	ImageMaxPixels *int32 `json:"imageMaxPixels,omitempty"`
}

// NotesSpec limits the notes of a room. A limit that is not set counts with its default (20000 and
// 4000) in the rule that keeps the section within the whole.
//
// +kubebuilder:validation:XValidation:rule="(has(self.sectionMaxChars) ? self.sectionMaxChars : 4000) <= (has(self.maxChars) ? self.maxChars : 20000)",message="sectionMaxChars must not be more than maxChars (defaults 4000 and 20000)"
type NotesSpec struct {
	// MaxChars is the size of all sections of a room together (20000).
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=32000
	MaxChars *int32 `json:"maxChars,omitempty"`
	// SectionMaxChars is the size of one section, at most MaxChars (4000).
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=32000
	SectionMaxChars *int32 `json:"sectionMaxChars,omitempty"`
}

// HistorySpec limits the stored and the crawled history.
type HistorySpec struct {
	// RetentionDays defaults to 30.
	// +kubebuilder:validation:Minimum=1
	RetentionDays *int32 `json:"retentionDays,omitempty"`
	// CrawlMaxEvents defaults to 2000; 0 switches reading old messages off.
	// +kubebuilder:validation:Minimum=0
	CrawlMaxEvents *int32 `json:"crawlMaxEvents,omitempty"`
}

// RoomCounts are the counts of the chats the connector knows.
type RoomCounts struct {
	Known      int32 `json:"known,omitempty"`
	Configured int32 `json:"configured,omitempty"`
	Paused     int32 `json:"paused,omitempty"`
	// NeedYou counts chats that wait for the owner.
	NeedYou int32 `json:"needYou,omitempty"`
}

// MatrixConnectorStatus is written only by the connector.
type MatrixConnectorStatus struct {
	// ObservedGeneration is the generation of the spec the connector works with.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Version is the running version of the connector.
	Version string `json:"version,omitempty"`
	// PageURL is the address of the connector's page.
	PageURL string `json:"pageURL,omitempty"`
	// Rooms counts the chats.
	Rooms *RoomCounts `json:"rooms,omitempty"`
	// PendingRequests counts room requests of agents that wait for a decision.
	PendingRequests int32 `json:"pendingRequests,omitempty"`
	// AccessRules counts the rules.
	AccessRules int32 `json:"accessRules,omitempty"`
	// Conditions are Ready, ConfigValid, MatrixConnected, KagentReachable and BridgeConnected.
	//
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// MatrixConnector holds the defaults, limits and rights of agents. Only the object named like the
// release is used.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:shortName=mxc
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MatrixConnector struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MatrixConnectorSpec   `json:"spec,omitempty"`
	Status MatrixConnectorStatus `json:"status,omitempty"`
}

// MatrixConnectorList is a list of MatrixConnector.
//
// +kubebuilder:object:root=true
type MatrixConnectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MatrixConnector `json:"items"`
}
