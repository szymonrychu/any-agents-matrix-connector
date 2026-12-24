// Package chartrbac proves the rights of the chart against a real API server (envtest): it renders
// the chart with helm, applies the objects with server-side apply as helm does (field manager "helm",
// strict field validation), and then asks the API server what the ServiceAccount of the pod may do.
// The Role must give what the connector needs and nothing more.
package chartrbac

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

const (
	release = "any-agents-matrix-connector"
	group   = "matrix.szymonrychu.github.io"
)

// connectorSpec is what the test gives as connector.spec; the object must hold exactly this.
const connectorSpec = `
connector:
  spec:
    groupTrigger: All
    turns:
      runTimeout: 4h
    agentLimits:
      roomFileBytesPerHour: 209715200
    agents:
      - namespace: kagent
        name: assistant
        runTimeout: 4h
        mayRequestRooms: true
`

// render runs helm template with the minimal values and returns the objects.
func render(t *testing.T, namespace string) []*unstructured.Unstructured {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Fatalf("helm is not on the PATH (mise install gives it): %v", err)
	}
	valuesFile := t.TempDir() + "/values.yaml"
	if err := os.WriteFile(valuesFile, []byte(connectorSpec), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helm, "template", release, "../../charts/any-agents-matrix-connector", "--namespace", namespace, "-f", valuesFile,
		"--set", "secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix", "--set", "secretEnv.MATRIX_ACCESS_TOKEN.key=token",
		"--set", "databaseUrl.secretName=db", "--set", "databaseUrl.key=url",
		"--set", "env.MATRIX_HOMESERVER_URL=https://matrix.example.com", "--set", "env.MATRIX_USER_ID=@bot:example.com",
		"--set", "env.KAGENT_URL=http://kagent.example.com", "--set", "env.KAGENT_OWNER_ISSUER=https://sso.example.com/realms/example",
		"--set", "env.KAGENT_OWNER_SUBJECT=owner", "--set", "env.TOOLS_PUBLIC_URL=http://connector.example.com:8080",
		"--set", "env.PAGE_PUBLIC_URL=https://kagent.example.com/matrix/", "--set", "env.PAGE_OIDC_ISSUER=https://sso.example.com/realms/example",
		"--set", "api.enabled=true", "--set-string", "env.API_CALLERS=system:serviceaccount:console:console",
		"--set-string", "env.API_ALERT_LINK_PREFIX=https://agents.example.com/", "--set-string", "env.API_PERSON_CLIENTS=console")
	// Never the machine's cluster or plugins.
	cmd.Env = append(filtered(os.Environ(), "KUBECONFIG", "BASH_ENV", "HELM_PLUGINS"), "HELM_PLUGINS="+t.TempDir())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	var objs []*unstructured.Unstructured
	for {
		obj := map[string]any{}
		if err := dec.Decode(&obj); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(obj) == 0 {
			continue
		}
		objs = append(objs, &unstructured.Unstructured{Object: obj})
	}
	return objs
}

func filtered(env []string, drop ...string) []string {
	var out []string
	for _, e := range env {
		keep := true
		for _, d := range drop {
			if strings.HasPrefix(e, d+"=") {
				keep = false
			}
		}
		if keep {
			out = append(out, e)
		}
	}
	return out
}

func applyAll(t *testing.T, cl *crdtest.Cluster, objs []*unstructured.Unstructured) {
	t.Helper()
	dyn, err := dynamic.NewForConfig(cl.Config)
	if err != nil {
		t.Fatal(err)
	}
	force := true
	for _, rendered := range objs {
		obj := rendered.DeepCopy()
		obj.SetNamespace(cl.Namespace)
		gvk := obj.GroupVersionKind()
		mapping, err := cl.Client.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			t.Fatalf("no resource for %s: %v", gvk, err)
		}
		data, err := json.Marshal(obj.Object)
		if err != nil {
			t.Fatal(err)
		}
		_, err = dyn.Resource(mapping.Resource).Namespace(cl.Namespace).Patch(t.Context(), obj.GetName(), types.ApplyPatchType, data,
			metav1.PatchOptions{FieldManager: "helm", Force: &force, FieldValidation: "Strict"})
		if err != nil {
			t.Fatalf("server-side apply of %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
}

// TestChartObjectsApply: the rendered chart holds exactly the expected kinds, none of them cluster
// wide, every one passes server-side apply with strict validation, and the MatrixConnector keeps
// the spec as given, with helm as owner of its fields.
func TestChartObjectsApply(t *testing.T) {
	cl := crdtest.New(t)
	objs := render(t, cl.Namespace)

	var kinds []string
	for _, o := range objs {
		kinds = append(kinds, o.GetKind())
	}
	sort.Strings(kinds)
	want := "ConfigMap Deployment MatrixConnector Role RoleBinding Service ServiceAccount"
	if got := strings.Join(kinds, " "); got != want {
		t.Fatalf("rendered kinds = %q, want %q (no ClusterRole, no Secret)", got, want)
	}
	applyAll(t, cl, objs)
	// Applying again changes nothing and does not fail (helm upgrades like that).
	applyAll(t, cl, objs)

	var mc v1alpha1.MatrixConnector
	if err := cl.Client.Get(t.Context(), client.ObjectKey{Namespace: cl.Namespace, Name: release}, &mc); err != nil {
		t.Fatal(err)
	}
	if mc.Spec.GroupTrigger != "All" || mc.Spec.Turns == nil || mc.Spec.Turns.RunTimeout == nil || mc.Spec.Turns.RunTimeout.Duration != 4*time.Hour {
		t.Fatalf("spec of the object differs from connector.spec: %+v", mc.Spec)
	}
	if mc.Spec.DefaultPolicy != "" || mc.Spec.Turns.MaxNewSessions != nil || mc.Spec.History != nil {
		t.Fatalf("the object holds a field that nobody gave: %+v", mc.Spec)
	}
	helmOwns := false
	for _, f := range mc.ManagedFields {
		if f.Manager == "helm" && f.Operation == metav1.ManagedFieldsOperationApply {
			helmOwns = strings.Contains(f.FieldsV1.GetRawString(), `"f:groupTrigger"`) && strings.Contains(f.FieldsV1.GetRawString(), `"f:runTimeout"`)
		}
	}
	if !helmOwns {
		t.Fatalf("helm does not own the given fields: %v", mc.ManagedFields)
	}
}

type resource struct{ group, name, subresource string }

var verbs = []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}

// allowed is what the connector needs, the plan's list of rights and nothing else.
func allowed(r resource, verb string) bool {
	crd := r.group == group && (r.name == "matrixconnectors" || r.name == "matrixrooms" || r.name == "matrixaccessrules")
	switch {
	case crd && r.subresource == "":
		return verb != "deletecollection"
	case crd && r.subresource == "status":
		return verb == "get" || verb == "update" || verb == "patch"
	case r.group == "events.k8s.io" && r.name == "events" && r.subresource == "":
		return verb == "create" || verb == "patch"
	}
	return false
}

// TestServiceAccountMayDoWhatItNeedsAndNothingMore asks the API server, with the Role the chart
// rendered, about every verb on the three kinds and on what the pod must not touch.
func TestServiceAccountMayDoWhatItNeedsAndNothingMore(t *testing.T) {
	cl := crdtest.New(t)
	applyAll(t, cl, render(t, cl.Namespace))
	user := "system:serviceaccount:" + cl.Namespace + ":" + release

	candidates := []resource{
		{group, "matrixconnectors", ""}, {group, "matrixrooms", ""}, {group, "matrixaccessrules", ""},
		{group, "matrixconnectors", "status"}, {group, "matrixrooms", "status"}, {group, "matrixaccessrules", "status"},
		{"events.k8s.io", "events", ""}, {"events.k8s.io", "events", "status"},
		{"", "events", ""}, {"", "secrets", ""}, {"", "configmaps", ""}, {"", "pods", ""}, {"", "pods", "exec"},
		{"", "serviceaccounts", ""}, {"", "serviceaccounts", "token"}, {"", "namespaces", ""},
		{"rbac.authorization.k8s.io", "roles", ""}, {"rbac.authorization.k8s.io", "rolebindings", ""},
		{"rbac.authorization.k8s.io", "clusterroles", ""}, {"apps", "deployments", ""}, {"coordination.k8s.io", "leases", ""},
		{"kagent.dev", "agents", ""}, {"kagent.dev", "remotemcpservers", ""}, {"matrix.example.com", "matrixrooms", ""},
	}
	ask := func(namespace string, r resource, verb string) bool {
		t.Helper()
		sar := &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{User: user, ResourceAttributes: &authv1.ResourceAttributes{
			Namespace: namespace, Verb: verb, Group: r.group, Resource: r.name, Subresource: r.subresource}}}
		if err := cl.Client.Create(t.Context(), sar); err != nil {
			t.Fatal(err)
		}
		return sar.Status.Allowed
	}
	for _, r := range candidates {
		for _, verb := range verbs {
			if got, want := ask(cl.Namespace, r, verb), allowed(r, verb); got != want {
				t.Errorf("%s %s/%s (%s) in the release namespace: allowed = %v, want %v", verb, r.group, r.name+slash(r.subresource), r.subresource, got, want)
			}
			// Nothing outside the namespace of the release, and nothing cluster wide.
			for _, other := range []string{"other-namespace", ""} {
				if ask(other, r, verb) {
					t.Errorf("%s %s/%s is allowed in namespace %q: the Role must not reach beyond the release namespace", verb, r.group, r.name, other)
				}
			}
		}
	}

	// Real calls as the ServiceAccount.
	cfg := rest.CopyConfig(cl.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user}
	sa, err := client.New(cfg, client.Options{Scheme: cl.Client.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	room := &v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: "room-0123456789ab", Namespace: cl.Namespace}, Spec: v1alpha1.MatrixRoomSpec{RoomID: "!abcdefg:example.com"}}
	if err := sa.Create(ctx, room); err != nil {
		t.Fatalf("create a MatrixRoom: %v", err)
	}
	room.Status.ObservedGeneration = room.Generation
	if err := sa.Status().Update(ctx, room); err != nil {
		t.Fatalf("update the status of a MatrixRoom: %v", err)
	}
	var rooms v1alpha1.MatrixRoomList
	if err := sa.List(ctx, &rooms, client.InNamespace(cl.Namespace)); err != nil || len(rooms.Items) != 1 {
		t.Fatalf("list MatrixRooms: %v (%d)", err, len(rooms.Items))
	}
	ev := &eventsv1.Event{
		ObjectMeta:          metav1.ObjectMeta{Name: "room-0123456789ab.1", Namespace: cl.Namespace},
		EventTime:           metav1.NewMicroTime(time.Now()),
		ReportingController: group + "/any-agents-matrix-connector", ReportingInstance: "pod",
		Action: "Turn", Reason: "TurnTimedOut", Type: corev1.EventTypeWarning,
		Regarding: corev1.ObjectReference{APIVersion: group + "/v1alpha1", Kind: "MatrixRoom", Name: room.Name, Namespace: cl.Namespace},
	}
	if err := sa.Create(ctx, ev); err != nil {
		t.Fatalf("create an event (events.k8s.io): %v", err)
	}
	before := ev.DeepCopy()
	ev.Series = &eventsv1.EventSeries{Count: 2, LastObservedTime: metav1.NewMicroTime(time.Now())}
	if err := sa.Patch(ctx, ev, client.MergeFrom(before)); err != nil {
		t.Fatalf("patch an event: %v", err)
	}
	if err := sa.Delete(ctx, room); err != nil {
		t.Fatalf("delete a MatrixRoom: %v", err)
	}
	// And what it must not.
	forbidden := func(what string, err error) {
		t.Helper()
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: err = %v, want Forbidden", what, err)
		}
	}
	forbidden("list Secrets", sa.List(ctx, &corev1.SecretList{}, client.InNamespace(cl.Namespace)))
	forbidden("get a Secret", sa.Get(ctx, client.ObjectKey{Namespace: cl.Namespace, Name: "db"}, &corev1.Secret{}))
	forbidden("create a core Event", sa.Create(ctx, &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: cl.Namespace}, InvolvedObject: corev1.ObjectReference{Kind: "MatrixRoom", Name: "r", Namespace: cl.Namespace}}))
	forbidden("list pods", sa.List(ctx, &corev1.PodList{}, client.InNamespace(cl.Namespace)))
	other := &v1alpha1.MatrixRoomList{}
	forbidden("list MatrixRooms of another namespace", sa.List(ctx, other, client.InNamespace("kube-system")))
	forbidden("list MatrixRooms cluster wide", sa.List(ctx, other))
	cluster := &unstructured.UnstructuredList{}
	cluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRoleList"})
	forbidden("list ClusterRoles", sa.List(ctx, cluster))
}

func slash(sub string) string {
	if sub == "" {
		return ""
	}
	return "/" + sub
}
