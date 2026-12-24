// Package v1alpha1 holds the any-agents.io kinds of the connector: AgentMatrixConnector and
// AgentMatrixRoom.
//
// +kubebuilder:object:generate=true
// +groupName=any-agents.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion of this API.
var GroupVersion = schema.GroupVersion{Group: "any-agents.io", Version: "v1alpha1"}

// AddToScheme registers the kinds of this group.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&AgentMatrixConnector{}, &AgentMatrixConnectorList{},
		&AgentMatrixRoom{}, &AgentMatrixRoomList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
