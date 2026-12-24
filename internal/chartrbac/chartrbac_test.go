// Package chartrbac asks a real API server (envtest) what the Role of the rendered chart allows.
package chartrbac

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

const (
	release          = "any-agents-matrix-connector"
	releaseNamespace = "matrix"
)

// renderRBAC gives the Roles and RoleBindings of the chart for one namespace of objects.
func renderRBAC(t *testing.T, namespace string) []*unstructured.Unstructured {
	t.Helper()
	cmd := exec.Command("helm", "template", release, "../../charts/"+release, "--namespace", releaseNamespace,
		"--set", "operator.url=http://operator.example.com:8080", "--set", "namespaces={"+namespace+"}",
		"--set", "secrets={matrix-bot,chat-token}", "--set", "tools.auth.token.value=test-token")
	// Not the plugins of the machine.
	cmd.Env = append(os.Environ(), "HELM_PLUGINS="+t.TempDir())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template (mise install gives helm): %v\n%s", err, stderr.String())
	}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	var objs []*unstructured.Unstructured
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); errors.Is(err, io.EOF) {
			return objs
		} else if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: obj}
		if slices.Contains([]string{"Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}, u.GetKind()) {
			objs = append(objs, u)
		}
	}
}

func TestChartRole(t *testing.T) {
	cl := crdtest.New(t)
	ctx := t.Context()
	for _, o := range renderRBAC(t, cl.Namespace) {
		if err := cl.Client.Create(ctx, o); err != nil {
			t.Fatalf("create %s %s: %v", o.GetKind(), o.GetName(), err)
		}
	}
	room := &v1alpha1.AgentMatrixRoom{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", Namespace: cl.Namespace},
		Spec:       v1alpha1.AgentMatrixRoomSpec{ConnectorRef: "messenger", PoolRef: "chat", RoomID: "!abc:example.org"},
	}
	if err := cl.Client.Create(ctx, room); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"chat-token", "other"} {
		if err := cl.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cl.Namespace}}); err != nil {
			t.Fatal(err)
		}
	}

	cfg := rest.CopyConfig(cl.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + releaseNamespace + ":" + release}
	sa, err := client.New(cfg, client.Options{Scheme: cl.Client.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var rooms v1alpha1.AgentMatrixRoomList
	if err := sa.List(ctx, &rooms, client.InNamespace(cl.Namespace)); err != nil || len(rooms.Items) != 1 {
		t.Fatalf("list rooms: %v (%d)", err, len(rooms.Items))
	}
	rooms.Items[0].Status.ObservedGeneration = 1
	if err := sa.Status().Update(ctx, &rooms.Items[0]); err != nil {
		t.Fatalf("update the status of a room: %v", err)
	}
	if err := sa.Get(ctx, client.ObjectKey{Namespace: cl.Namespace, Name: "chat-token"}, &corev1.Secret{}); err != nil {
		t.Fatalf("get the Secret chat-token: %v", err)
	}
	if err := sa.Get(ctx, client.ObjectKey{Namespace: cl.Namespace, Name: "other"}, &corev1.Secret{}); !apierrors.IsForbidden(err) {
		t.Errorf("get another Secret: %v, want Forbidden", err)
	}
	if err := sa.List(ctx, &corev1.SecretList{}, client.InNamespace(cl.Namespace)); !apierrors.IsForbidden(err) {
		t.Errorf("list Secrets: %v, want Forbidden", err)
	}
}
