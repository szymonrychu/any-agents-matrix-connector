package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MatrixRoomSpec holds the settings of one chat.
type MatrixRoomSpec struct {
	// RoomID is `!id:server`, or `!id` for room version 12. It cannot change.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^![^:\p{Z}\p{Cc}]+(:[^\p{Z}\p{Cc}]+)?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="roomID cannot change"
	RoomID string `json:"roomID"`
	// Description is the owner's own label; the only name a reader of the object sees.
	// +kubebuilder:validation:MaxLength=200
	Description string `json:"description,omitempty"`
	// AgentRef answers in the room (the connector's default agent when unset).
	AgentRef *AgentRef `json:"agentRef,omitempty"`
	// Trigger is when the bot answers (the connector's group trigger in groups, All in direct chats).
	Trigger Trigger `json:"trigger,omitempty"`
	// RunTimeout is the longest turn in this room (the agent's, then the connector's).
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h)([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))*$`
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('24h')",message="must be from 1m to 24h"
	RunTimeout *metav1.Duration `json:"runTimeout,omitempty"`
	// Paused stops all answers; messages are kept.
	Paused bool `json:"paused,omitempty"`
	// AgentsMayInitiate lets agents write without being asked.
	AgentsMayInitiate bool `json:"agentsMayInitiate,omitempty"`
	// AgentsMaySendFiles lets agents send files.
	AgentsMaySendFiles bool `json:"agentsMaySendFiles,omitempty"`
	// AnonymizeNames shows the agent pseudonyms.
	AnonymizeNames bool `json:"anonymizeNames,omitempty"`
	// AgentAliases are extra names that count as a mention.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MaxLength=64
	AgentAliases []string `json:"agentAliases,omitempty"`
}

// ChatStatus is what the connector knows of the chat.
type ChatStatus struct {
	Kind           ChatKind   `json:"kind,omitempty"`
	Membership     Membership `json:"membership,omitempty"`
	Encrypted      bool       `json:"encrypted,omitempty"`
	MessageRequest bool       `json:"messageRequest,omitempty"`
}

// EffectiveStatus is what the connector uses after all defaults.
type EffectiveStatus struct {
	AgentRef         *AgentRef        `json:"agentRef,omitempty"`
	AgentSource      AgentSource      `json:"agentSource,omitempty"`
	Trigger          Trigger          `json:"trigger,omitempty"`
	RunTimeout       *metav1.Duration `json:"runTimeout,omitempty"`
	RunTimeoutSource RunTimeoutSource `json:"runTimeoutSource,omitempty"`
}

// LastTurnStatus is how the last turn ended. It never holds any text of the chat.
type LastTurnStatus struct {
	Outcome    TurnOutcome  `json:"outcome,omitempty"`
	Reason     string       `json:"reason,omitempty"`
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	AgentRef   *AgentRef    `json:"agentRef,omitempty"`
}

// MatrixRoomStatus is written only by the connector.
type MatrixRoomStatus struct {
	// ObservedGeneration is the generation of the spec the connector works with.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// PageURL is the chat on the connector's page.
	PageURL string `json:"pageURL,omitempty"`
	// Chat is what the connector knows of the chat.
	Chat *ChatStatus `json:"chat,omitempty"`
	// Effective is what the connector uses after all defaults.
	Effective *EffectiveStatus `json:"effective,omitempty"`
	// LastTurn is how the last turn ended.
	LastTurn *LastTurnStatus `json:"lastTurn,omitempty"`
	// Conditions are Ready, AccessAllowed, AgentReady and LastTurnSucceeded.
	//
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// MatrixRoom holds the settings of one chat that has settings of its own.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:shortName=mxr
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.status.effective.agentRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Paused",type=boolean,JSONPath=`.spec.paused`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MatrixRoom struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MatrixRoomSpec   `json:"spec"`
	Status MatrixRoomStatus `json:"status,omitempty"`
}

// MatrixRoomList is a list of MatrixRoom.
//
// +kubebuilder:object:root=true
type MatrixRoomList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MatrixRoom `json:"items"`
}
