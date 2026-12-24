// Package v1alpha1 holds the API types of the connector's settings: MatrixConnector, MatrixRoom and
// MatrixAccessRule. The contract is docs/plans/any-agents-matrix-connector-operator/crd-contract.md of
// the workbench; the generated CRDs are in charts/any-agents-matrix-connector-crds.
//
// +kubebuilder:object:generate=true
// +groupName=matrix.szymonrychu.github.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Group is the API group of all three kinds. The generator reads the marker above, which has to
// be a literal; TestGroupMarkerEqualsConstant keeps the two equal.
const Group = "matrix.szymonrychu.github.io"

var (
	// GroupVersion is the group and version of the kinds.
	GroupVersion = schema.GroupVersion{Group: Group, Version: "v1alpha1"}

	// SchemeBuilder registers the kinds.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds the kinds to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion,
		&MatrixConnector{}, &MatrixConnectorList{},
		&MatrixRoom{}, &MatrixRoomList{},
		&MatrixAccessRule{}, &MatrixAccessRuleList{},
	)
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}
