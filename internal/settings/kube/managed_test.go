package kube

import (
	"cmp"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
)

func applied(manager, fields string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1",
		FieldsV1: metav1.NewFieldsV1(fields)}
}

func updated(manager, fields string) metav1.ManagedFieldsEntry {
	e := applied(manager, fields)
	e.Operation = metav1.ManagedFieldsOperationUpdate
	return e
}

func TestChangedPaths_RoomFields(t *testing.T) {
	old := v1alpha1.MatrixRoomSpec{RoomID: "!a:example.com", Paused: false, AgentRef: &v1alpha1.AgentRef{Namespace: "ns", Name: "one"}}
	tests := []struct {
		name string
		edit func(*v1alpha1.MatrixRoomSpec)
		want []string
	}{
		{"nothing", func(*v1alpha1.MatrixRoomSpec) {}, nil},
		{"a flag", func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, []string{".spec.paused"}},
		{"a part of a reference", func(s *v1alpha1.MatrixRoomSpec) { s.AgentRef = &v1alpha1.AgentRef{Namespace: "ns", Name: "two"} }, []string{".spec.agentRef.name"}},
		{"a reference removed", func(s *v1alpha1.MatrixRoomSpec) { s.AgentRef = nil }, []string{".spec.agentRef", ".spec.agentRef.name", ".spec.agentRef.namespace"}},
		{"a list as a whole", func(s *v1alpha1.MatrixRoomSpec) { s.AgentAliases = []string{"x"} }, []string{".spec.agentAliases"}},
		{"a trigger set", func(s *v1alpha1.MatrixRoomSpec) { s.Trigger = v1alpha1.TriggerAll }, []string{".spec.trigger"}},
	}
	for _, tc := range tests {
		spec := old
		tc.edit(&spec)
		got := pathStrings(changedPaths(old, spec))
		if !sameSet(got, tc.want) {
			t.Errorf("%s: changed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestChangedPaths_AgentsAreKeyedByNamespaceAndName(t *testing.T) {
	a := v1alpha1.AgentSpec{AgentRef: v1alpha1.AgentRef{Namespace: "ns", Name: "a"}}
	b := v1alpha1.AgentSpec{AgentRef: v1alpha1.AgentRef{Namespace: "ns", Name: "b"}, MayRequestRooms: true}
	old := v1alpha1.MatrixConnectorSpec{Agents: []v1alpha1.AgentSpec{a, b}}
	reordered := v1alpha1.MatrixConnectorSpec{Agents: []v1alpha1.AgentSpec{b, a}}
	if got := changedPaths(old, reordered); len(got) != 0 {
		t.Errorf("a reordered list changed %v", pathStrings(got))
	}
	flipped := b
	flipped.MayRequestRooms = false
	changed := v1alpha1.MatrixConnectorSpec{Agents: []v1alpha1.AgentSpec{a, flipped}}
	if got := pathStrings(changedPaths(old, changed)); !sameSet(got, []string{`.spec.agents[name="b",namespace="ns"].mayRequestRooms`}) {
		t.Errorf("changed = %v", got)
	}
	added := v1alpha1.MatrixConnectorSpec{Agents: []v1alpha1.AgentSpec{a, b, {AgentRef: v1alpha1.AgentRef{Namespace: "ns", Name: "c"}}}}
	if got := pathStrings(changedPaths(old, added)); !sameSet(got, []string{`.spec.agents[name="c",namespace="ns"]`, `.spec.agents[name="c",namespace="ns"].name`, `.spec.agents[name="c",namespace="ns"].namespace`}) {
		t.Errorf("added = %v", got)
	}
}

func TestOwnedByAnotherManager(t *testing.T) {
	helm := applied("helm", `{"f:spec":{".":{},"f:roomID":{},"f:paused":{},"f:agentRef":{".":{},"f:name":{},"f:namespace":{}},"f:agentAliases":{}}}`)
	old := v1alpha1.MatrixRoomSpec{RoomID: "!a:example.com", AgentRef: &v1alpha1.AgentRef{Namespace: "ns", Name: "one"}}
	tests := []struct {
		name    string
		entries []metav1.ManagedFieldsEntry
		edit    func(*v1alpha1.MatrixRoomSpec)
		want    bool
	}{
		{"a field that git owns", []metav1.ManagedFieldsEntry{helm}, func(s *v1alpha1.MatrixRoomSpec) { s.AgentRef.Name = "two" }, true},
		{"a list that git owns, as a whole", []metav1.ManagedFieldsEntry{helm}, func(s *v1alpha1.MatrixRoomSpec) { s.AgentAliases = []string{"x"} }, true},
		{"a field that nobody owns", []metav1.ManagedFieldsEntry{helm}, func(s *v1alpha1.MatrixRoomSpec) { s.AgentsMayInitiate = true }, false},
		{"a field that git owns but the patch leaves", []metav1.ManagedFieldsEntry{helm}, func(s *v1alpha1.MatrixRoomSpec) { s.AgentsMaySendFiles = true }, false},
		{"our own update does not count", []metav1.ManagedFieldsEntry{updated(fieldManager, `{"f:spec":{"f:paused":{}}}`)}, func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, false},
		{"another manager that updates does not count", []metav1.ManagedFieldsEntry{updated("kubectl-edit", `{"f:spec":{"f:paused":{}}}`)}, func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, false},
		{"an apply of our own manager does not count", []metav1.ManagedFieldsEntry{applied(fieldManager, `{"f:spec":{"f:paused":{}}}`)}, func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, false},
		{"the status of git does not count", []metav1.ManagedFieldsEntry{func() metav1.ManagedFieldsEntry {
			e := applied("helm", `{"f:status":{"f:pageURL":{}}}`)
			e.Subresource = "status"
			return e
		}()}, func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, false},
		{"fields that cannot be read count as owned", []metav1.ManagedFieldsEntry{applied("helm", `not json`)}, func(s *v1alpha1.MatrixRoomSpec) { s.Paused = true }, true},
	}
	for _, tc := range tests {
		spec := old
		ref := *old.AgentRef
		spec.AgentRef = &ref
		tc.edit(&spec)
		if got := ownedElsewhere(tc.entries, changedPaths(old, spec)); got != tc.want {
			t.Errorf("%s: owned = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAppliedElsewhere(t *testing.T) {
	if appliedElsewhere([]metav1.ManagedFieldsEntry{updated("kubectl", `{}`), applied(fieldManager, `{}`)}) {
		t.Error("an update, and an apply of our own manager, are not git")
	}
	if !appliedElsewhere([]metav1.ManagedFieldsEntry{updated("kubectl", `{}`), applied("helm", `{}`)}) {
		t.Error("an apply of helm is git")
	}
}

func pathStrings(ps []fieldpath.Path) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.String())
	}
	slices.SortFunc(out, cmp.Compare)
	return out
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
