package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// MatrixBridge names the users of a bridge whose chats the bot sees as rooms.
type MatrixBridge struct {
	// BotIDs are the users of the bridge itself.
	BotIDs []string `json:"botIDs,omitempty"`
	// SelfIDs are the users that the bridge shows the bot as.
	SelfIDs []string `json:"selfIDs,omitempty"`
}

// AgentMatrixConnectorSpec is one Matrix account.
type AgentMatrixConnectorSpec struct {
	// +kubebuilder:validation:Pattern=`^https?://[^/?#@]+(/[^?#]*)?$`
	HomeserverURL string `json:"homeserverURL"`
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^@[^:]+:.+$`
	UserID               string        `json:"userID"`
	AccessTokenSecretRef SecretKeyRef  `json:"accessTokenSecretRef"`
	Bridge               *MatrixBridge `json:"bridge,omitempty"`
	// Owners are the exact Matrix user ids whose messages the prompts mark as from an owner.
	// +kubebuilder:validation:items:MaxLength=255
	// +kubebuilder:validation:items:Pattern=`^@[^:]+:.+$`
	Owners []string `json:"owners,omitempty"`
	// StartPrompt is a Go template for the message that starts a session.
	// +kubebuilder:validation:MaxLength=65536
	StartPrompt string `json:"startPrompt,omitempty"`
	// FollowupPrompt is a Go template for the messages after it.
	// +kubebuilder:validation:MaxLength=65536
	FollowupPrompt string `json:"followupPrompt,omitempty"`
	// ReplyPrompt is a Go template for a message that replies to another one.
	// +kubebuilder:validation:MaxLength=65536
	ReplyPrompt string `json:"replyPrompt,omitempty"`
	// FilePrompt is a Go template for a message with a file.
	// +kubebuilder:validation:MaxLength=65536
	FilePrompt string `json:"filePrompt,omitempty"`
}

// AgentMatrixConnectorStatus is written by the connector.
type AgentMatrixConnectorStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AgentMatrixConnector is a Matrix account that the rooms use.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:shortName=amc,categories=any-agents
// +kubebuilder:printcolumn:name="Accepted",type=string,JSONPath=`.status.conditions[?(@.type=="Accepted")].status`
// +kubebuilder:printcolumn:name="Connected",type=string,JSONPath=`.status.conditions[?(@.type=="Connected")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type AgentMatrixConnector struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentMatrixConnectorSpec   `json:"spec"`
	Status AgentMatrixConnectorStatus `json:"status,omitempty"`
}

// AgentMatrixConnectorList is a list of AgentMatrixConnector.
//
// +kubebuilder:object:root=true
type AgentMatrixConnectorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentMatrixConnector `json:"items"`
}
