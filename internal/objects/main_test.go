package objects_test

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/objects"
)

const wait = 20 * time.Second

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

// open starts a Store; stop ends it before the test does.
func open(t *testing.T, c *crdtest.Cluster, round time.Duration) (s *objects.Store, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := objects.Open(ctx, objects.Options{Config: c.Config, Namespaces: []string{c.Namespace}, Round: round})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	eventually(t, "the first snapshot", func() bool { return s.Ready(ctx) == nil })
	return s, stop
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(wait); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited %s for %s", wait, what)
		}
	}
}

func create(t *testing.T, c *crdtest.Cluster, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		if err := c.Client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func meta(c *crdtest.Cluster, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: c.Namespace, Name: name}
}

func secret(c *crdtest.Cluster, name, key, value string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: meta(c, name), Data: map[string][]byte{key: []byte(value)}}
}

func connector(c *crdtest.Cluster) *v1alpha1.AgentMatrixConnector {
	return &v1alpha1.AgentMatrixConnector{ObjectMeta: meta(c, "bot"), Spec: v1alpha1.AgentMatrixConnectorSpec{
		HomeserverURL:        "https://matrix.example.org",
		UserID:               "@bot:example.org",
		AccessTokenSecretRef: v1alpha1.SecretKeyRef{Name: "bot-token", Key: "token"},
		Bridge:               &v1alpha1.MatrixBridge{BotIDs: []string{"@bridge:example.org"}},
		StartPrompt:          "connector {{ .text }}",
	}}
}

func room(c *crdtest.Cluster, name, roomID string) *v1alpha1.AgentMatrixRoom {
	return &v1alpha1.AgentMatrixRoom{ObjectMeta: meta(c, name), Spec: v1alpha1.AgentMatrixRoomSpec{
		ConnectorRef: "bot", PoolRef: "chat", RoomID: roomID,
	}}
}
