package v1alpha1_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

const connectorExample = `
apiVersion: any-agents.io/v1alpha1
kind: AgentMatrixConnector
metadata:
  name: messenger
spec:
  homeserverURL: https://matrix.example.org
  userID: "@bot:example.org"
  accessTokenSecretRef: {name: matrix-bot, key: token}
  bridge:
    botIDs: ["@facebookbot:example.org"]
    selfIDs: ["@facebook_1000:example.org"]
  startPrompt: |
    New message in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}):
    {{ .text }}
    Answer with matrix_send. Without that call nobody in the room sees your answer.
    matrix_history shows older messages.
  followupPrompt: |
    New message in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}):
    {{ .text }}
    Answer with matrix_send. Without that call nobody in the room sees your answer.
`

// The example of the design without its trigger line, so that the default shows.
const roomExample = `
apiVersion: any-agents.io/v1alpha1
kind: AgentMatrixRoom
metadata:
  name: owner
spec:
  connectorRef: messenger
  roomID: "!abc:example.org"
  poolRef: chat
  allowedSenders: ["@facebook_2000:example.org"]
`

func object(t *testing.T, manifest, namespace string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(manifest), &u.Object); err != nil {
		t.Fatal(err)
	}
	u.SetNamespace(namespace)
	return u
}

func TestExamplesAreAccepted(t *testing.T) {
	c := crdtest.New(t)
	strict := client.WithFieldValidation(c.Client, metav1.FieldValidationStrict)
	for _, manifest := range []string{connectorExample, roomExample} {
		if err := strict.Create(t.Context(), object(t, manifest, c.Namespace)); err != nil {
			t.Fatal(err)
		}
	}
	var room v1alpha1.AgentMatrixRoom
	if err := c.Client.Get(t.Context(), client.ObjectKey{Namespace: c.Namespace, Name: "owner"}, &room); err != nil {
		t.Fatal(err)
	}
	if room.Spec.Trigger != v1alpha1.TriggerAll {
		t.Errorf("trigger = %q, want All", room.Spec.Trigger)
	}
}

func TestRoomNameLimit(t *testing.T) {
	c := crdtest.New(t)
	for _, n := range []int{249, 250} {
		room := object(t, roomExample, c.Namespace)
		room.SetName(strings.Repeat("a", n))
		err := c.Client.Create(t.Context(), room)
		switch {
		case n == 249 && err != nil:
			t.Errorf("%d characters refused: %v", n, err)
		case n == 250 && !apierrors.IsInvalid(err):
			t.Errorf("%d characters: want an Invalid error, got %v", n, err)
		}
	}
}

// A living session is keyed by the object's name: the object must not move to another room.
func TestRoomIDCannotChange(t *testing.T) {
	c := crdtest.New(t)
	room := object(t, roomExample, c.Namespace)
	if err := c.Client.Create(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(room.Object, "!other:example.org", "spec", "roomID"); err != nil {
		t.Fatal(err)
	}
	if err := c.Client.Update(t.Context(), room); !apierrors.IsInvalid(err) {
		t.Errorf("want an Invalid error, got %v", err)
	}
}

func TestMentionWordsNeedTriggerMention(t *testing.T) {
	c := crdtest.New(t)
	for i, tt := range []struct {
		field, refusal string
		value          any
		trigger        v1alpha1.MatrixTrigger
	}{
		{"mentionWords", "mentionWords needs trigger: Mention", []any{"robot"}, v1alpha1.TriggerAll},
		{"mentionWords", "", []any{"\U0001F916"}, v1alpha1.TriggerMention},
		{"mentionWords", "spec.mentionWords", []any{"   "}, v1alpha1.TriggerMention},
		{"enableShellCommands", "enableShellCommands needs a session operator that supports shell commands; none does yet", true, v1alpha1.TriggerAll},
	} {
		room := object(t, roomExample, c.Namespace)
		room.SetName(fmt.Sprintf("room-%d", i))
		spec := room.Object["spec"].(map[string]any)
		spec[tt.field], spec["trigger"] = tt.value, string(tt.trigger)
		err := c.Client.Create(t.Context(), room)
		switch {
		case tt.refusal == "" && err != nil:
			t.Errorf("%s %v refused: %v", tt.field, tt.value, err)
		case tt.refusal != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tt.refusal)):
			t.Errorf("%s %v: error = %v", tt.field, tt.value, err)
		}
	}
}
