package kube

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const roomA = "!a:example.com"

func ptr[T any](v T) *T { return &v }

func (r *rig) room(t *testing.T, name string) *v1alpha1.MatrixRoom {
	t.Helper()
	var o v1alpha1.MatrixRoom
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: name}, &o); err != nil {
		t.Fatal(err)
	}
	return &o
}

func (r *rig) rule(t *testing.T, name string) *v1alpha1.MatrixAccessRule {
	t.Helper()
	var o v1alpha1.MatrixAccessRule
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: name}, &o); err != nil {
		t.Fatal(err)
	}
	return &o
}

func (r *rig) connector(t *testing.T) *v1alpha1.MatrixConnector {
	t.Helper()
	var o v1alpha1.MatrixConnector
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: instance}, &o); err != nil {
		t.Fatal(err)
	}
	return &o
}

// apply writes an object as helm does: server-side apply with the manager helm, which then owns
// the fields that are in it.
func (r *rig) apply(t *testing.T, kind, name string, spec map[string]any) {
	t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(), "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": r.c.Namespace}, "spec": spec,
	}}
	if err := r.c.Client.Apply(t.Context(), client.ApplyConfigurationFromUnstructured(u), client.FieldOwner("helm"), client.ForceOwnership); err != nil {
		t.Fatal(err)
	}
}

func TestWrite_PatchRoomCreatesTheObjectAndTheSnapshotHasItWhenItReturns(t *testing.T) {
	r := newRig(t, rigOptions{})
	err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true), Agent: store.Put("ns/one"),
		Trigger: store.Put("all"), AgentAliases: store.Put([]string{"helper"}), AgentsMayInitiate: store.Put(true)}, ptr("0"))
	if err != nil {
		t.Fatal(err)
	}
	got := r.snap(t).Room(roomA)
	if !got.Paused || got.Agent == nil || *got.Agent != "ns/one" || got.Trigger == nil || *got.Trigger != "all" || !got.AgentsMayInitiate || len(got.AgentAliases) != 1 {
		t.Errorf("snapshot room = %+v: the write must be in the snapshot when the call returns", got)
	}
	obj := r.room(t, v1alpha1.RoomName(roomA))
	if obj.Spec.RoomID != roomA || obj.Spec.AgentRef.Namespace != "ns" || obj.Spec.Trigger != v1alpha1.TriggerAll {
		t.Errorf("spec = %+v", obj.Spec)
	}
	if r.snap(t).RoomVersion(roomA) != string(obj.UID)+"-1" {
		t.Errorf("version = %q", r.snap(t).RoomVersion(roomA))
	}
	if obj.Annotations[v1alpha1.Group+"/changed-from"] != "page" {
		t.Errorf("annotations = %v", obj.Annotations)
	}
	if _, ok := obj.Annotations[v1alpha1.Group+"/changed-by"]; ok {
		t.Errorf("changed-by is set without an actor: %v", obj.Annotations)
	}
	if len(obj.ManagedFields) != 1 || obj.ManagedFields[0].Manager != "any-agents-matrix-connector" || obj.ManagedFields[0].Operation != metav1.ManagedFieldsOperationUpdate {
		t.Errorf("managed fields = %+v", obj.ManagedFields)
	}
}

func TestWrite_TheActorIsRecordedAndReplacedOnTheNextWrite(t *testing.T) {
	r := newRig(t, rigOptions{})
	ctx := settings.WithActor(t.Context(), settings.Actor{By: "person:alice", From: "api"})
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	a := r.room(t, v1alpha1.RoomName(roomA)).Annotations
	if a[v1alpha1.Group+"/changed-by"] != "person:alice" || a[v1alpha1.Group+"/changed-from"] != "api" {
		t.Errorf("annotations = %v", a)
	}
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(false)}, nil); err != nil {
		t.Fatal(err)
	}
	a = r.room(t, v1alpha1.RoomName(roomA)).Annotations
	if _, ok := a[v1alpha1.Group+"/changed-by"]; ok || a[v1alpha1.Group+"/changed-from"] != "page" {
		t.Errorf("a write without an actor left %v", a)
	}
}

func TestWrite_APatchThatChangesNothingWritesNothing(t *testing.T) {
	r := newRig(t, rigOptions{})
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	before := r.room(t, v1alpha1.RoomName(roomA))
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true), Agent: store.Put(""), AgentAliases: store.Put([]string{})}, nil); err != nil {
		t.Fatal(err)
	}
	if after := r.room(t, v1alpha1.RoomName(roomA)); after.ResourceVersion != before.ResourceVersion {
		t.Error("the object was written although nothing changed")
	}
	// A room that has no object stays without one when the patch sets nothing.
	if err := r.PatchRoom(t.Context(), "!other:example.com", store.RoomSettingsPatch{Paused: store.Put(false)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: v1alpha1.RoomName("!other:example.com")}, &v1alpha1.MatrixRoom{}); !apierrors.IsNotFound(err) {
		t.Errorf("an object was made for a patch that sets nothing: %v", err)
	}
}

func TestWrite_ObjectsAreFoundByRoomIDNotByNameOnly(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.create(t, roomObject("my-own-name", roomA))
	eventually(t, "the room", func() bool { return r.snap(t).RoomVersion(roomA) != "0" })
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, ptr(r.snap(t).RoomVersion(roomA))); err != nil {
		t.Fatal(err)
	}
	if !r.room(t, "my-own-name").Spec.Paused {
		t.Error("the object with the other name was not changed")
	}
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: v1alpha1.RoomName(roomA)}, &v1alpha1.MatrixRoom{}); !apierrors.IsNotFound(err) {
		t.Errorf("a second object was made: %v", err)
	}
}

func TestWrite_StaleVersions(t *testing.T) {
	r := newRig(t, rigOptions{})
	ctx := t.Context()
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	old := r.snap(t).RoomVersion(roomA)
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(false)}, &old); !errors.Is(err, settings.ErrStale) {
		t.Errorf("an old version: %v, want ErrStale", err)
	}
	if !r.snap(t).Room(roomA).Paused {
		t.Error("a stale patch changed the room")
	}
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(false)}, ptr("0")); !errors.Is(err, settings.ErrStale) {
		t.Errorf("version 0 of a room that has an object: %v, want ErrStale", err)
	}
	if err := r.PatchRoom(ctx, "!none:example.com", store.RoomSettingsPatch{Paused: store.Put(true)}, ptr("123-4")); !errors.Is(err, settings.ErrStale) {
		t.Errorf("a version of a room that has no object: %v, want ErrStale", err)
	}
}

// Somebody else makes the object between the read (none) and the create: the person saw "0", the
// room is not that any more.
func TestWrite_AnObjectThatAppearsBetweenReadAndCreateIsStale(t *testing.T) {
	r := newRig(t, rigOptions{})
	once := false
	r.afterRead = func() {
		if !once {
			once = true
			r.create(t, roomObject(v1alpha1.RoomName(roomA), roomA))
		}
	}
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, ptr("0")); !errors.Is(err, settings.ErrStale) {
		t.Fatalf("error = %v, want ErrStale", err)
	}
	if r.room(t, v1alpha1.RoomName(roomA)).Spec.Paused {
		t.Error("the patch was applied")
	}
}

func TestWrite_WithoutSeenAnObjectThatAppearsBetweenReadAndCreateIsPatched(t *testing.T) {
	r := newRig(t, rigOptions{})
	once := false
	r.afterRead = func() {
		if !once {
			once = true
			o := roomObject(v1alpha1.RoomName(roomA), roomA)
			o.Spec.AgentsMaySendFiles = true
			r.create(t, o)
		}
	}
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	if o := r.room(t, v1alpha1.RoomName(roomA)); !o.Spec.Paused || !o.Spec.AgentsMaySendFiles {
		t.Errorf("spec = %+v: both changes must be there", o.Spec)
	}
}

// A status update changes the resourceVersion but not the generation: it is no conflict for the person.
func TestWrite_AStatusUpdateBetweenReadAndWriteIsNoConflict(t *testing.T) {
	r := newRig(t, rigOptions{})
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	seen := r.snap(t).RoomVersion(roomA)
	once := false
	r.afterRead = func() {
		if once {
			return
		}
		once = true
		o := r.room(t, v1alpha1.RoomName(roomA))
		o.Status.PageURL = "https://example.com/matrix/rooms/a"
		if err := r.c.Client.Status().Update(t.Context(), o); err != nil {
			t.Error(err)
		}
	}
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, &seen); err != nil {
		t.Fatalf("error = %v: a status update must not be a conflict", err)
	}
	if !r.room(t, v1alpha1.RoomName(roomA)).Spec.Paused {
		t.Error("not written")
	}
}

func TestWrite_ASpecChangeBetweenReadAndWrite(t *testing.T) {
	change := func(r *rig) func() {
		once := false
		return func() {
			if once {
				return
			}
			once = true
			o := r.room(t, v1alpha1.RoomName(roomA))
			o.Spec.AgentsMaySendFiles = true
			if err := r.c.Client.Update(t.Context(), o); err != nil {
				t.Error(err)
			}
		}
	}
	t.Run("with a version the person saw it is stale", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
			t.Fatal(err)
		}
		seen := r.snap(t).RoomVersion(roomA)
		r.afterRead = change(r)
		if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, &seen); !errors.Is(err, settings.ErrStale) {
			t.Fatalf("error = %v, want ErrStale", err)
		}
		if r.room(t, v1alpha1.RoomName(roomA)).Spec.Paused {
			t.Error("the stale patch was applied")
		}
	})
	t.Run("without one it is read again and both changes stay", func(t *testing.T) {
		r := newRig(t, rigOptions{})
		if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
			t.Fatal(err)
		}
		r.afterRead = change(r)
		if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
			t.Fatal(err)
		}
		if o := r.room(t, v1alpha1.RoomName(roomA)); !o.Spec.Paused || !o.Spec.AgentsMaySendFiles || !o.Spec.AgentsMayInitiate {
			t.Errorf("spec = %+v", o.Spec)
		}
	})
}

// An object that changes under every try does not keep a write busy for ever.
func TestWrite_ConflictsAreRetriedAFewTimesOnly(t *testing.T) {
	r := newRig(t, rigOptions{})
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	tries := 0
	r.afterRead = func() {
		tries++
		o := r.room(t, v1alpha1.RoomName(roomA))
		o.Annotations = map[string]string{"example.com/touch": time.Now().String()}
		if err := r.c.Client.Update(t.Context(), o); err != nil {
			t.Error(err)
		}
	}
	err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil)
	if err == nil {
		t.Fatal("a write that never gets through succeeded")
	}
	if tries < 2 || tries > 10 {
		t.Errorf("%d tries", tries)
	}
}

func TestWrite_AddRuleStoresTheObjectWithTheNumberAndTheSnapshotHasIt(t *testing.T) {
	r := newRig(t, rigOptions{})
	got, err := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "room", Value: "  " + roomA + " ", Note: ptr("because")})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID < 1 || got.Value != roomA || got.List != "allow" || got.Kind != "room" || got.Note == nil || *got.Note != "because" {
		t.Errorf("rule = %+v", got)
	}
	rules := r.snap(t).Rules()
	if len(rules) != 1 || rules[0].ID != got.ID {
		t.Fatalf("snapshot rules = %+v, want the new one when the call returns", rules)
	}
	obj := r.rule(t, v1alpha1.RuleName(v1alpha1.PolicyAllow, v1alpha1.RuleKindRoom, roomA))
	if obj.Spec.Value != roomA || obj.Spec.Note != "because" || obj.Annotations[v1alpha1.Group+"/changed-from"] != "page" {
		t.Errorf("object = %+v", obj)
	}
	if n, err := store.RuleNumber(t.Context(), r.db, string(obj.UID)); err != nil || n != got.ID {
		t.Errorf("number = %d, %v, want %d", n, err, got.ID)
	}
}

func TestWrite_ARuleThatExistsIsRefusedWhateverItsName(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.create(t, ruleObject("hand-made", v1alpha1.PolicyDeny, v1alpha1.RuleKindAlias, "#x:example.com"))
	eventually(t, "the rule", func() bool { return len(r.snap(t).Rules()) == 1 })
	if _, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "alias", Value: " #x:example.com"}); !errors.Is(err, settings.ErrRuleExists) {
		t.Errorf("error = %v, want ErrRuleExists", err)
	}
	if _, err := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "room", Value: roomA}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "room", Value: roomA}); !errors.Is(err, settings.ErrRuleExists) {
		t.Errorf("a second create of the same name: %v, want ErrRuleExists", err)
	}
}

func TestWrite_ARuleThatCannotBeWrittenIsRefusedWithoutItsValue(t *testing.T) {
	r := newRig(t, rigOptions{})
	for _, rule := range []store.AccessRule{
		{List: "sometimes", Kind: "room", Value: roomA},
		{List: "allow", Kind: "display_name", Value: "Some Person"},
		{List: "allow", Kind: "room", Value: "not a room id"},
	} {
		_, err := r.AddRule(t.Context(), rule)
		if err == nil || errors.Is(err, settings.ErrUnavailable) || strings.Contains(err.Error(), "Some Person") || strings.Contains(err.Error(), "not a room id") {
			t.Errorf("%+v: error = %v", rule, err)
		}
	}
	if len(r.snap(t).Rules()) != 0 {
		t.Error("a rule was stored")
	}
}

func TestWrite_DeleteRuleByNumber(t *testing.T) {
	r := newRig(t, rigOptions{})
	a, err := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := r.DeleteRule(t.Context(), a.ID); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if len(r.snap(t).Rules()) != 0 {
		t.Error("the snapshot has the rule when the call returns")
	}
	if ok, err := r.DeleteRule(t.Context(), a.ID); err != nil || ok {
		t.Errorf("second delete = %v, %v", ok, err)
	}
	if ok, err := r.DeleteRule(t.Context(), 99999); err != nil || ok {
		t.Errorf("a number that never was = %v, %v", ok, err)
	}
	b, err := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if err != nil || b.ID <= a.ID {
		t.Errorf("created again: %+v, %v: a new number is needed", b, err)
	}
}

func TestWrite_SetRulePreamble(t *testing.T) {
	r := newRig(t, rigOptions{})
	a, _ := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if ok, err := r.SetRulePreamble(t.Context(), a.ID, ptr("Hi {{.Sender}}")); err != nil || !ok {
		t.Fatalf("set = %v, %v", ok, err)
	}
	if p := r.snap(t).Rules()[0].Preamble; p == nil || *p != "Hi {{.Sender}}" {
		t.Errorf("preamble = %v", p)
	}
	before := r.rule(t, v1alpha1.RuleName(v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com"))
	if ok, err := r.SetRulePreamble(t.Context(), a.ID, ptr("Hi {{.Sender}}")); err != nil || !ok {
		t.Fatalf("again = %v, %v", ok, err)
	}
	if after := r.rule(t, before.Name); after.ResourceVersion != before.ResourceVersion {
		t.Error("the same preamble was written again")
	}
	if ok, err := r.SetRulePreamble(t.Context(), a.ID, nil); err != nil || !ok {
		t.Fatalf("remove = %v, %v", ok, err)
	}
	if r.snap(t).Rules()[0].Preamble != nil {
		t.Error("the preamble stays")
	}
	if ok, err := r.SetRulePreamble(t.Context(), 99999, ptr("x")); err != nil || ok {
		t.Errorf("a rule that does not exist = %v, %v", ok, err)
	}
}

func TestWrite_TheConnectorObjectIsMadeWhenItIsMissing(t *testing.T) {
	r := newRig(t, rigOptions{})
	if err := r.PatchConnector(t.Context(), settings.ConnectorPatch{DefaultAgent: store.Put("kagent/chat"), Preamble: store.Put("Hi {{.Sender}}")}); err != nil {
		t.Fatal(err)
	}
	c := r.snap(t).Connector()
	if c.DefaultAgent != "kagent/chat" || c.Preamble != "Hi {{.Sender}}" {
		t.Errorf("connector = %+v", c)
	}
	if o := r.connector(t); o.Spec.DefaultAgent.Name != "chat" || o.Annotations[v1alpha1.Group+"/changed-from"] != "page" {
		t.Errorf("object = %+v", o)
	}
	if err := r.SetAgentRight(t.Context(), "kagent/one", true); err != nil {
		t.Fatal(err)
	}
	if err := r.SetAgentRight(t.Context(), "kagent/two", false); err != nil {
		t.Fatal(err)
	}
	snap := r.snap(t)
	if !snap.AgentMayRequestRooms("kagent/one") || snap.AgentMayRequestRooms("kagent/two") || len(snap.AgentRights()) != 2 || snap.Connector().DefaultAgent != "kagent/chat" {
		t.Errorf("rights = %v, connector = %+v", snap.AgentRights(), snap.Connector())
	}
	before := r.connector(t)
	if err := r.SetAgentRight(t.Context(), "kagent/one", true); err != nil {
		t.Fatal(err)
	}
	if r.connector(t).ResourceVersion != before.ResourceVersion {
		t.Error("the same right was written again")
	}
	if err := r.SetAgentRight(t.Context(), "not-an-agent", true); err == nil {
		t.Error("an agent that is no namespace/name was stored")
	}
}

func TestWrite_ManagedByGitIsRefusedWhenItReallyChangesTheField(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.apply(t, "MatrixRoom", "room-git", map[string]any{"roomID": roomA, "paused": false,
		"agentRef": map[string]any{"namespace": "kagent", "name": "one"}, "agentAliases": []any{"helper"}})
	eventually(t, "the room", func() bool { return r.snap(t).RoomVersion(roomA) != "0" })
	ctx := t.Context()
	for name, patch := range map[string]store.RoomSettingsPatch{
		"another agent":                        {Agent: store.Put("kagent/two")},
		"the agent gone":                       {Agent: store.Put("")},
		"other aliases":                        {AgentAliases: store.Put([]string{"other"})},
		"pausing together with a field of git": {Paused: store.Put(true), Trigger: store.Put("all"), AgentAliases: store.Put([]string{})},
	} {
		before := r.room(t, "room-git")
		err := r.PatchRoom(ctx, roomA, patch, nil)
		if !errors.Is(err, settings.ErrManagedElsewhere) {
			t.Errorf("%s: error = %v, want ErrManagedElsewhere", name, err)
		}
		if after := r.room(t, "room-git"); after.ResourceVersion != before.ResourceVersion {
			t.Errorf("%s: the object was written", name)
		}
	}
	// A field that git did not apply, and values that are the same as git's, work.
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true), Paused: store.Put(false),
		Agent: store.Put("kagent/one"), AgentAliases: store.Put([]string{"helper"})}, nil); err != nil {
		t.Fatalf("a field that git did not apply, and values that are the same: %v", err)
	}
	// Pausing always works, also where git applied paused.
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatalf("pausing: %v", err)
	}
	if o := r.room(t, "room-git"); !o.Spec.Paused || !o.Spec.AgentsMayInitiate || o.Spec.AgentRef.Name != "one" || o.Spec.AgentAliases[0] != "helper" {
		t.Errorf("spec = %+v", o.Spec)
	}
}

func TestWrite_GitOwnedRulesAreNotDeletedAndTheirPreambleNotChanged(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.apply(t, "MatrixAccessRule", "allow-git", map[string]any{"list": "Allow", "kind": "Room", "value": roomA, "preamble": "Hi {{.Sender}}"})
	eventually(t, "the rule", func() bool { return len(r.snap(t).Rules()) == 1 })
	id := r.snap(t).Rules()[0].ID
	if _, err := r.DeleteRule(t.Context(), id); !errors.Is(err, settings.ErrManagedElsewhere) {
		t.Errorf("delete: %v, want ErrManagedElsewhere", err)
	}
	if _, err := r.SetRulePreamble(t.Context(), id, ptr("other")); !errors.Is(err, settings.ErrManagedElsewhere) {
		t.Errorf("preamble: %v, want ErrManagedElsewhere", err)
	}
	if ok, err := r.SetRulePreamble(t.Context(), id, ptr("Hi {{.Sender}}")); err != nil || !ok {
		t.Errorf("the same preamble: %v, %v", ok, err)
	}
	// Adding a deny rule always works.
	if _, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "room", Value: roomA}); err != nil {
		t.Errorf("deny rule: %v", err)
	}
	if len(r.snap(t).Rules()) != 2 {
		t.Errorf("rules = %+v", r.snap(t).Rules())
	}
	// A rule that a person made is deleted.
	mine, _ := r.AddRule(t.Context(), store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if ok, err := r.DeleteRule(t.Context(), mine.ID); err != nil || !ok {
		t.Errorf("delete of a rule of the page: %v, %v", ok, err)
	}
}

func TestWrite_GitOwnedConnectorFields(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.apply(t, "MatrixConnector", instance, map[string]any{
		"defaultAgent": map[string]any{"namespace": "kagent", "name": "chat"},
		"agents":       []any{map[string]any{"namespace": "kagent", "name": "one", "mayRequestRooms": true}},
	})
	eventually(t, "the connector", func() bool { return r.snap(t).Connector().DefaultAgent == "kagent/chat" })
	ctx := t.Context()
	if err := r.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("kagent/other")}); !errors.Is(err, settings.ErrManagedElsewhere) {
		t.Errorf("default agent: %v", err)
	}
	if err := r.SetAgentRight(ctx, "kagent/one", false); !errors.Is(err, settings.ErrManagedElsewhere) {
		t.Errorf("right of an agent of git: %v", err)
	}
	if err := r.PatchConnector(ctx, settings.ConnectorPatch{Preamble: store.Put("Hi {{.Sender}}")}); err != nil {
		t.Errorf("a field that git did not apply: %v", err)
	}
	if err := r.SetAgentRight(ctx, "kagent/two", true); err != nil {
		t.Errorf("another agent: %v", err)
	}
	c := r.snap(t)
	if c.Connector().DefaultAgent != "kagent/chat" || !c.AgentMayRequestRooms("kagent/one") || !c.AgentMayRequestRooms("kagent/two") {
		t.Errorf("connector = %+v, rights = %v", c.Connector(), c.AgentRights())
	}
}

func TestWrite_TheClusterBeingAwayIsUnavailable(t *testing.T) {
	ops := map[string]func(r *rig) error{
		"PatchRoom": func(r *rig) error {
			return r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil)
		},
		"AddRule": func(r *rig) error {
			_, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "user", Value: "@a:example.com"})
			return err
		},
		"DeleteRule":      func(r *rig) error { _, err := r.DeleteRule(t.Context(), 1); return err },
		"SetRulePreamble": func(r *rig) error { _, err := r.SetRulePreamble(t.Context(), 1, ptr("x")); return err },
		"PatchConnector": func(r *rig) error {
			return r.PatchConnector(t.Context(), settings.ConnectorPatch{Preamble: store.Put("x")})
		},
		"SetAgentRight": func(r *rig) error { return r.SetAgentRight(t.Context(), "ns/a", true) },
	}
	modes := map[string]func(*rig){
		"the connection is refused": func(r *rig) { r.link.cut() },
		"429":                       func(r *rig) { r.link.answerWith(429) },
		"500":                       func(r *rig) { r.link.answerWith(500) },
		"503":                       func(r *rig) { r.link.answerWith(503) },
		"504":                       func(r *rig) { r.link.answerWith(504) },
		"401":                       func(r *rig) { r.link.answerWith(401) },
		"403":                       func(r *rig) { r.link.answerWith(403) },
	}
	for mode, set := range modes {
		t.Run(mode, func(t *testing.T) {
			r := newRig(t, rigOptions{})
			// A rule to find: the deletes and preambles look it up first, in the database.
			if _, err := store.RuleNumber(t.Context(), r.db, "uid-1"); err != nil {
				t.Fatal(err)
			}
			set(r)
			for name, op := range ops {
				err := op(r)
				if !errors.Is(err, settings.ErrUnavailable) {
					t.Errorf("%s: error = %v, want ErrUnavailable", name, err)
				}
			}
			r.link.restore()
			if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
				t.Errorf("after the cluster is back: %v", err)
			}
		})
	}
}

func TestWrite_ACallThatHangsEndsAtTheTimeout(t *testing.T) {
	r := newRig(t, rigOptions{mod: func(o *Options) { o.CallTimeout = 300 * time.Millisecond }})
	r.link.setHang(true)
	start := time.Now()
	err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil)
	if !errors.Is(err, settings.ErrUnavailable) {
		t.Errorf("error = %v, want ErrUnavailable", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestWrite_ACallerThatGivesUpGetsItsOwnError(t *testing.T) {
	r := newRig(t, rigOptions{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// What is stored counts, also when the snapshot does not catch up in time. The callback after a
// snapshot is held here, so the goroutine that builds the next one is busy.
func TestWrite_ASnapshotThatDoesNotCatchUpEndsTheWaitAndSucceeds(t *testing.T) {
	hold, release := make(chan struct{}), make(chan struct{})
	var holding atomic.Bool
	r := newRig(t, rigOptions{mod: func(o *Options) {
		o.SettleTimeout = 300 * time.Millisecond
		o.OnSnapshot = func() {
			if holding.Load() {
				select {
				case hold <- struct{}{}:
				default:
				}
				<-release
			}
		}
	}})
	t.Cleanup(func() { close(release) })
	holding.Store(true)
	r.create(t, roomObject("room-other", "!other:example.com")) // its snapshot holds the builder
	<-hold
	start := time.Now()
	if err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 3*time.Second {
		t.Errorf("waited %s", d)
	}
	if !r.room(t, v1alpha1.RoomName(roomA)).Spec.Paused {
		t.Error("not stored")
	}
	if r.snap(t).Room(roomA).Paused {
		t.Error("the snapshot has it although the builder is held")
	}
}

func TestWrite_AValueTheServerRefusesNamesTheFieldAndNotTheValue(t *testing.T) {
	r := newRig(t, rigOptions{})
	aliases := []string{}
	for range 11 {
		aliases = append(aliases, "secret-alias-text")
	}
	err := r.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{AgentAliases: store.Put(aliases)}, nil)
	if err == nil || errors.Is(err, settings.ErrUnavailable) || strings.Contains(err.Error(), "secret-alias-text") || !strings.Contains(err.Error(), "agentAliases") {
		t.Errorf("error = %v", err)
	}
}

// The rule is stored, so the caller must not be told that nothing was changed: it gets the rule
// without a number, and the number comes when the database is back.
func TestWrite_AddRuleWithTheDatabaseAwayReturnsTheRuleWithoutANumber(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.db.down.Store(true)
	got, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "user", Value: "@a:example.com"})
	if err != nil {
		t.Fatalf("error = %v: the object is stored", err)
	}
	if got.ID != 0 || got.Value != "@a:example.com" || got.List != "deny" {
		t.Errorf("rule = %+v", got)
	}
	if rules := r.snap(t).Rules(); len(rules) != 1 || rules[0].List != "deny" {
		t.Errorf("rules = %+v: a deny rule must count at once", rules)
	}
	r.db.down.Store(false)
	eventually(t, "the number", func() bool { return r.snap(t).Rules()[0].ID > 0 })
}

// A deny rule must always work: when the standard name is taken by an object of another rule, the
// rule gets another name. The contract allows any name.
func TestWrite_AddRuleWhenItsNameIsTakenByAnotherRuleUsesAnotherName(t *testing.T) {
	r := newRig(t, rigOptions{})
	taken := v1alpha1.RuleName(v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com")
	r.create(t, ruleObject(taken, v1alpha1.PolicyAllow, v1alpha1.RuleKindRoom, roomA))
	eventually(t, "the rule", func() bool { return len(r.snap(t).Rules()) == 1 })
	got, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "user", Value: "@a:example.com"})
	if err != nil {
		t.Fatalf("error = %v: a deny rule must always be stored", err)
	}
	if got.ID == 0 || got.Value != "@a:example.com" {
		t.Errorf("rule = %+v", got)
	}
	rules := r.snap(t).Rules()
	if len(rules) != 2 {
		t.Fatalf("rules = %+v", rules)
	}
	if o := r.rule(t, taken); o.Spec.Kind != v1alpha1.RuleKindRoom {
		t.Errorf("the object of the other rule was changed: %+v", o.Spec)
	}
	// A real duplicate stays refused, whatever the name.
	if _, err := r.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "user", Value: "@a:example.com"}); !errors.Is(err, settings.ErrRuleExists) {
		t.Errorf("a duplicate: %v, want ErrRuleExists", err)
	}
}
