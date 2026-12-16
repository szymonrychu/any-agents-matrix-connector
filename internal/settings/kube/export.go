package kube

import (
	"errors"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// This file gives the conversions between the rows of the old tables and the objects to the code
// that moves the configuration from one to the other (internal/settings/configmove), so that it uses the
// same rules as the store. The errors name a field and never hold its value.

// FieldManager is the manager of the writes of this store, and of the configuration move.
const FieldManager = fieldManager

// BuildData makes the data of a snapshot from the objects, as the store does. number gives the
// number of a rule object; it may be nil when there are no rules.
func BuildData(instance string, base settings.Values, connectors []v1alpha1.MatrixConnector, rooms []v1alpha1.MatrixRoom,
	rules []v1alpha1.MatrixAccessRule, number func(uid string) (int64, error)) (settings.Data, []Finding, error) {
	out := build(input{instance: instance, base: base, connectors: connectors, rooms: rooms, rules: rules, number: number})
	return out.data, out.findings, nil
}

// AgentRefOf converts namespace/name; text that is not one is an error.
func AgentRefOf(agent string) (*v1alpha1.AgentRef, error) {
	ref, err := contract.ParseAgentRef(agent)
	if err != nil {
		return nil, errors.New("not namespace/name")
	}
	return &v1alpha1.AgentRef{Namespace: ref.Namespace, Name: ref.Name}, nil
}

// RoomSpecOf converts a row of room_settings to the spec of a MatrixRoom.
func RoomSpecOf(rs store.RoomSettings) (v1alpha1.MatrixRoomSpec, error) {
	spec := v1alpha1.MatrixRoomSpec{RoomID: rs.RoomID, AgentsMayInitiate: rs.AgentsMayInitiate, AgentsMaySendFiles: rs.AgentsMaySendFiles,
		AnonymizeNames: rs.AnonymizeNames, Paused: rs.Paused, AgentAliases: slices.Clone(rs.AgentAliases)}
	if len(spec.AgentAliases) == 0 {
		spec.AgentAliases = nil
	}
	if rs.Agent != nil {
		ref, err := AgentRefOf(*rs.Agent)
		if err != nil {
			return spec, errors.New("agent: " + err.Error())
		}
		spec.AgentRef = ref
	}
	if rs.Trigger != nil {
		t, ok := triggerFromStore(*rs.Trigger)
		if !ok {
			return spec, errors.New("trigger: not all or mention")
		}
		spec.Trigger = t
	}
	return spec, nil
}

// RuleSpecOf converts a row of access_rules to the spec of a MatrixAccessRule.
func RuleSpecOf(r store.AccessRule) (v1alpha1.MatrixAccessRuleSpec, error) {
	list, ok := policyFromStore(r.List)
	if !ok {
		return v1alpha1.MatrixAccessRuleSpec{}, errors.New("list: not allow or deny")
	}
	kind, ok := kindFromStore(r.Kind)
	if !ok {
		return v1alpha1.MatrixAccessRuleSpec{}, errors.New("kind: not a kind of rule")
	}
	return v1alpha1.MatrixAccessRuleSpec{List: list, Kind: kind, Value: r.Value, Note: deref(r.Note), Preamble: deref(r.Preamble)}, nil
}

// ChangedPaths and OwnedElsewhere tell whether a change of a spec touches a field that git owns.
func ChangedPaths(oldSpec, newSpec any) []fieldpath.Path { return changedPaths(oldSpec, newSpec) }

func OwnedElsewhere(managed []metav1.ManagedFieldsEntry, changed []fieldpath.Path) bool {
	return ownedElsewhere(managed, changed)
}
