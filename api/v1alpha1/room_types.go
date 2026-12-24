package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MatrixTrigger is which messages of a room reach the agent.
//
// +kubebuilder:validation:Enum=All;Mention
type MatrixTrigger string

// The values of MatrixTrigger.
const (
	TriggerAll     MatrixTrigger = "All"
	TriggerMention MatrixTrigger = "Mention"
)

// AgentMatrixRoomSpec ties one Matrix room to a SessionPool.
type AgentMatrixRoomSpec struct {
	ConnectorRef ObjectName `json:"connectorRef"`
	// PoolRef is a SessionPool of this namespace.
	PoolRef ObjectName `json:"poolRef"`
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^!.+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="roomID cannot change"
	RoomID string `json:"roomID"`
	// +kubebuilder:default=All
	Trigger MatrixTrigger `json:"trigger,omitempty"`
	// AllowedSenders are the only users heard; everyone in the room when unset.
	// +kubebuilder:validation:MinItems=1
	AllowedSenders []string `json:"allowedSenders,omitempty"`
	// StartPrompt wins over that of the connector.
	// +kubebuilder:validation:MaxLength=65536
	StartPrompt string `json:"startPrompt,omitempty"`
	// FollowupPrompt wins over that of the connector.
	// +kubebuilder:validation:MaxLength=65536
	FollowupPrompt string `json:"followupPrompt,omitempty"`
}

// AgentMatrixRoomStatus is written by the connector.
type AgentMatrixRoomStatus struct {
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	LastEventTime      *metav1.Time `json:"lastEventTime,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AgentMatrixRoom is a room whose messages go to a SessionPool.
//
// The name is limited because the key of a session, matrix/<name>, has at most 256 characters.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:shortName=amr,categories=any-agents
// +kubebuilder:printcolumn:name="Accepted",type=string,JSONPath=`.status.conditions[?(@.type=="Accepted")].status`
// +kubebuilder:printcolumn:name="Pool",type=string,JSONPath=`.spec.poolRef`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 249",message="metadata.name must be at most 249 characters"
type AgentMatrixRoom struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentMatrixRoomSpec   `json:"spec"`
	Status AgentMatrixRoomStatus `json:"status,omitempty"`
}

// AgentMatrixRoomList is a list of AgentMatrixRoom.
//
// +kubebuilder:object:root=true
type AgentMatrixRoomList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentMatrixRoom `json:"items"`
}
