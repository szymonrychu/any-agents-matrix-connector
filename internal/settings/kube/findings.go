package kube

import "k8s.io/apimachinery/pkg/types"

// Kind is the kind of a cluster object of the settings.
type Kind string

// The kinds of api/v1alpha1.
const (
	KindConnector Kind = "MatrixConnector"
	KindRoom      Kind = "MatrixRoom"
	KindRule      Kind = "MatrixAccessRule"
)

// ObjectRef names one cluster object. The UID tells an object from a later one of the same name.
type ObjectRef struct {
	Kind Kind
	Name string
	UID  types.UID
}

// Finding is something a build found wrong with one object. The next chunk turns the list into
// conditions. A finding holds a reason code and never any text of the object (a note, a preamble,
// an alias).
type Finding struct {
	Object ObjectRef
	// Reason is one of the reason constants of api/v1alpha1: ReasonDuplicate for a room or a rule
	// that an older object overrides, ReasonPreambleInvalid, ReasonLimitsInvalid, ReasonNotUsed
	// for a MatrixConnector that is not the instance's.
	Reason string
	// Group names the limits that were replaced by the built-in values (ReasonLimitsInvalid):
	// turns, agentLimits, inboundMedia, notes, history, agents or room.
	Group string
}
