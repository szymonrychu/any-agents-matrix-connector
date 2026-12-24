package objects_test

import (
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
)

func stored(t *testing.T, c *crdtest.Cluster, name string) v1alpha1.AgentMatrixRoomStatus {
	t.Helper()
	var r v1alpha1.AgentMatrixRoom
	if err := c.Client.Get(t.Context(), client.ObjectKey{Namespace: c.Namespace, Name: name}, &r); err != nil {
		t.Fatal(err)
	}
	return r.Status
}

// accepted is "True", or the reason of a False condition Accepted, or empty without one.
func accepted(st v1alpha1.AgentMatrixRoomStatus) string {
	switch a := apimeta.FindStatusCondition(st.Conditions, v1alpha1.ConditionAccepted); {
	case a == nil:
		return ""
	case a.Status == metav1.ConditionTrue:
		return "True"
	default:
		return a.Reason
	}
}

func TestStatus(t *testing.T) {
	c := crdtest.New(t)
	create(t, c, connector(c), secret(c, "bot-token", "token", "bot-1"), room(c, "owner", "!owner:example.org"))
	s, stop := open(t, c, 50*time.Millisecond)
	eventually(t, "the room", func() bool { return accepted(stored(t, c, "owner")) == "True" })

	if err := s.SetRoom(t.Context(), c.Namespace, "owner", contract.ReasonPoolNotFound, "no pool"); err != nil {
		t.Fatal(err)
	}
	if got := accepted(stored(t, c, "owner")); got != contract.ReasonPoolNotFound {
		t.Fatalf("Accepted %q", got)
	}
	if r, _ := s.Room(c.Namespace, "owner"); !r.Held {
		t.Error("not held")
	}

	stop()
	restarted, _ := open(t, c, 50*time.Millisecond)
	if r, _ := restarted.Room(c.Namespace, "owner"); !r.Held {
		t.Error("not held after a restart")
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	restarted.RoomEvent(c.Namespace, "owner", at)
	restarted.RoomEvent(c.Namespace, "owner", at.Add(-time.Hour))
	eventually(t, "lastEventTime", func() bool {
		got := stored(t, c, "owner").LastEventTime
		return got != nil && got.Time.Equal(at)
	})
	if got := accepted(stored(t, c, "owner")); got != contract.ReasonPoolNotFound {
		t.Errorf("a round of the new process wrote Accepted %q over the hold", got)
	}

	if err := restarted.SetRoom(t.Context(), c.Namespace, "owner", "", ""); err != nil {
		t.Fatal(err)
	}
	if got := accepted(stored(t, c, "owner")); got != "True" {
		t.Errorf("Accepted %q", got)
	}
	if r, _ := restarted.Room(c.Namespace, "owner"); r.Held {
		t.Error("still held")
	}

	if err := restarted.SetConnected(t.Context(), c.Namespace, "bot", contract.ReasonTokenRefused, ""); err != nil {
		t.Fatal(err)
	}
	var con v1alpha1.AgentMatrixConnector
	if err := c.Client.Get(t.Context(), client.ObjectKey{Namespace: c.Namespace, Name: "bot"}, &con); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(con.Status.Conditions, v1alpha1.ConditionConnected)
	if cond == nil || cond.Reason != contract.ReasonTokenRefused || cond.Status != metav1.ConditionFalse {
		t.Errorf("Connected %+v", cond)
	}
}

func TestProblemsAreShown(t *testing.T) {
	c := crdtest.New(t)
	lost := room(c, "lost", "!lost:example.org")
	lost.Spec.ConnectorRef = "gone"
	bad := room(c, "bad", "!bad:example.org")
	bad.Spec.FollowupPrompt = "{{ .nothing }}"
	create(t, c, connector(c), secret(c, "bot-token", "token", "bot-1"),
		room(c, "first", "!twice:example.org"), room(c, "second", "!twice:example.org"), lost, bad)
	s, _ := open(t, c, 0)

	for name, want := range map[string]string{"lost": "ConnectorNotFound", "second": "Duplicate", "bad": "InvalidPrompt", "first": "True"} {
		t.Run(name, func(t *testing.T) {
			eventually(t, want, func() bool { return accepted(stored(t, c, name)) == want })
			if _, ok := s.Room(c.Namespace, name); ok != (want == "True") {
				t.Errorf("usable: %v", ok)
			}
		})
	}
	if rooms := s.Rooms(c.Namespace); len(rooms) != 1 {
		t.Errorf("rooms: %+v", rooms)
	}
}

func TestMissingReferencesRecover(t *testing.T) {
	c := crdtest.New(t)
	create(t, c, room(c, "owner", "!owner:example.org"))
	s, _ := open(t, c, 50*time.Millisecond)
	shows := func(reason, names string) {
		t.Helper()
		eventually(t, reason+" naming "+names, func() bool {
			st := stored(t, c, "owner")
			a := apimeta.FindStatusCondition(st.Conditions, v1alpha1.ConditionAccepted)
			return accepted(st) == reason && strings.Contains(a.Message, names)
		})
	}

	shows("ConnectorNotFound", "AgentMatrixConnector bot")
	create(t, c, connector(c))
	shows("ConnectorNotAccepted", "SecretNotFound: no access token in Secret bot-token, key token")
	if _, ok := s.Room(c.Namespace, "owner"); ok {
		t.Error("usable without the token of its connector")
	}
	create(t, c, secret(c, "bot-token", "token", "bot-1"))
	shows("True", "")
	eventually(t, "the room", func() bool { return len(s.Rooms(c.Namespace)) == 1 })

	if err := s.SetRoom(t.Context(), c.Namespace, "owner", contract.ReasonPoolNotFound, ""); err != nil {
		t.Fatal(err)
	}
	shows(contract.ReasonPoolNotFound, "SessionPool chat or its Secret chat-token")

	if err := c.Client.Delete(t.Context(), room(c, "owner", "!owner:example.org")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRoom(t.Context(), c.Namespace, "owner", "", ""); err != nil {
		t.Errorf("SetRoom of a deleted room: %v", err)
	}
}
