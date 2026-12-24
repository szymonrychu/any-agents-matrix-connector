package status

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func roomWorld(t *testing.T, rules ...store.AccessRule) *world {
	t.Helper()
	v := settings.DefaultValues()
	v.DefaultPolicy = "deny"
	m := settings.NewMemory(v)
	if err := m.PatchConnector(t.Context(), settings.ConnectorPatch{DefaultAgent: store.Put("kagent/chat")}); err != nil {
		t.Fatal(err)
	}
	for _, r := range rules {
		if _, err := m.AddRule(t.Context(), r); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := m.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dm := "dm"
	return &world{obs: kube.Observed{Snapshot: snap},
		chats:  map[string]store.Room{"!r:example.com": {RoomID: "!r:example.com", Kind: &dm, Membership: "join"}},
		probes: probes{kagentOK: true, agents: map[string]bool{"kagent/chat": true}}}
}

func readyOf(t *testing.T, w *world) (ready, access cond) {
	t.Helper()
	room := &v1alpha1.MatrixRoom{Spec: v1alpha1.MatrixRoomSpec{RoomID: "!r:example.com"}}
	st := w.roomStatus(room, 1)
	for _, c := range st.Conditions {
		x := cond{Type: c.Type, Reason: c.Reason, Status: c.Status}
		switch c.Type {
		case v1alpha1.ConditionReady:
			ready = x
		case v1alpha1.ConditionAccessAllowed:
			access = x
		}
	}
	return ready, access
}

func TestRoomStatus_PeopleRulesAnswerAndKagentDownIsUnknown(t *testing.T) {
	w := roomWorld(t, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if ready, access := readyOf(t, w); access.Status != metav1.ConditionTrue || ready.Reason != v1alpha1.ReasonReady {
		t.Errorf("only person rules: access %+v ready %+v", access, ready)
	}
	w = roomWorld(t, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"}, store.AccessRule{List: "deny", Kind: "room", Value: "!r:example.com"})
	if ready, _ := readyOf(t, w); ready.Reason != v1alpha1.ReasonAccessDenied {
		t.Errorf("a deny rule of the room: ready %+v", ready)
	}
	if ready, _ := readyOf(t, roomWorld(t)); ready.Reason != v1alpha1.ReasonAccessDenied {
		t.Errorf("no rule at all: ready %+v", ready)
	}
	w = roomWorld(t, store.AccessRule{List: "allow", Kind: "room", Value: "!r:example.com"})
	w.probes.kagentOK = false
	if ready, _ := readyOf(t, w); ready.Status != metav1.ConditionUnknown || ready.Reason != v1alpha1.ReasonKagentUnavailable {
		t.Errorf("kagent away: ready %+v", ready)
	}
}
