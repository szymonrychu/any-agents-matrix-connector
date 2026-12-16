package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MatrixAccessRuleSpec is one allow or deny rule. List, Kind and Value cannot change. The value
// has the format that policy.ValidateRule demands for the kind, already cleaned of surrounding white space.
//
// +kubebuilder:validation:XValidation:rule=`!(self.kind == 'DisplayName' && self.list == 'Allow')`,message="a display name cannot be an allow rule: people choose their own display name"
// +kubebuilder:validation:XValidation:rule=`self.kind != 'User' || self.value.matches(r'^@[^:\p{Z}\p{Cc}]+:[^\p{Z}\p{Cc}]+$')`,message="a User value is a Matrix user id like @local:server"
// +kubebuilder:validation:XValidation:rule=`self.kind != 'Facebook' || self.value.matches(r'^[0-9]{1,32}$')`,message="a Facebook value is 1 to 32 digits"
// +kubebuilder:validation:XValidation:rule=`self.kind != 'Room' || self.value.matches(r'^![^:\p{Z}\p{Cc}]+(:[^\p{Z}\p{Cc}]+)?$')`,message="a Room value is a Matrix room id like !id:server or, for room version 12, !id"
// +kubebuilder:validation:XValidation:rule=`self.kind != 'Alias' || self.value.matches(r'^#[^:\p{Z}\p{Cc}]+:[^\p{Z}\p{Cc}]+$')`,message="an Alias value is a Matrix room alias like #alias:server"
// +kubebuilder:validation:XValidation:rule=`self.kind != 'DisplayName' || (size(self.value) <= 128 && self.value.matches(r'(?s)^[^\p{Z}\t-\r\x{85}\x{1c}-\x{1f}](.*[^\p{Z}\t-\r\x{85}\x{1c}-\x{1f}])?$'))`,message="a DisplayName value is 1 to 128 characters without leading or trailing white space"
type MatrixAccessRuleSpec struct {
	// List is Allow or Deny.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="list cannot change"
	List Policy `json:"list"`
	// Kind says what Value is. DisplayName only with Deny: people choose their own display name.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="kind cannot change"
	Kind RuleKind `json:"kind"`
	// Value is a Matrix user id, a Facebook number (1 to 32 digits), a room id, a room alias or a
	// display name (at most 128 characters).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="value cannot change"
	Value string `json:"value"`
	// Note is the owner's text; also available to the preamble template.
	// +kubebuilder:validation:MaxLength=500
	Note string `json:"note,omitempty"`
	// Preamble replaces the connector's preamble for people this rule lets in.
	// +kubebuilder:validation:MaxLength=16384
	Preamble string `json:"preamble,omitempty"`
}

// MatrixAccessRuleStatus is written only by the connector.
type MatrixAccessRuleStatus struct {
	// ObservedGeneration is the generation of the spec the connector works with.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// RuleID is the number of the rule on the page and in the message history. It is given once
	// and never used again.
	RuleID int64 `json:"ruleID,omitempty"`
	// Conditions has Ready.
	//
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// MatrixAccessRule is one allow or deny rule.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:metadata:annotations="helm.sh/resource-policy=keep"
// +kubebuilder:resource:shortName=mxa
// +kubebuilder:printcolumn:name="List",type=string,JSONPath=`.spec.list`
// +kubebuilder:printcolumn:name="Kind",type=string,JSONPath=`.spec.kind`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type MatrixAccessRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MatrixAccessRuleSpec   `json:"spec"`
	Status MatrixAccessRuleStatus `json:"status,omitempty"`
}

// MatrixAccessRuleList is a list of MatrixAccessRule.
//
// +kubebuilder:object:root=true
type MatrixAccessRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MatrixAccessRule `json:"items"`
}
