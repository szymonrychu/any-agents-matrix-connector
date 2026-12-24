package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kubeconfig "sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
)

const podNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func newConfigCmd() *cobra.Command {
	var namespace string
	cfg := &cobra.Command{
		Use:   "config",
		Short: "Work with the configuration objects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return &UsageError{Err: errors.New("config needs a command")}
		},
	}
	cfg.PersistentFlags().StringVar(&namespace, "namespace", "", "namespace of the objects (default: POD_NAMESPACE, else the namespace of the pod)")
	cfg.AddCommand(&cobra.Command{
		Use:   "export",
		Short: "Write all objects as YAML, without status and server fields",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ns := namespace
			if ns == "" {
				ns = os.Getenv("POD_NAMESPACE")
			}
			if ns == "" {
				if b, err := os.ReadFile(podNamespaceFile); err == nil {
					ns = strings.TrimSpace(string(b))
				}
			}
			if ns == "" {
				return &UsageError{Err: errors.New("the namespace (--namespace) is needed")}
			}
			c, err := kubeClient()
			if err != nil {
				return err
			}
			return exportObjects(cmd.Context(), c, ns, cmd.OutOrStdout())
		},
	})
	return cfg
}

func kubeClient() (client.Client, error) {
	rc, err := kubeconfig.GetConfig()
	if err != nil {
		return nil, err
	}
	s := runtime.NewScheme()
	if err := errors.Join(k8sscheme.AddToScheme(s), v1alpha1.AddToScheme(s)); err != nil {
		return nil, err
	}
	return client.New(rc, client.Options{Scheme: s})
}

// exportObjects writes every object as YAML, without status and the fields that the server sets,
// so that kubectl create restores them. It takes no lock.
func exportObjects(ctx context.Context, c client.Client, namespace string, out io.Writer) error {
	var conns v1alpha1.MatrixConnectorList
	var rooms v1alpha1.MatrixRoomList
	var rules v1alpha1.MatrixAccessRuleList
	for _, l := range []client.ObjectList{&conns, &rooms, &rules} {
		if err := c.List(ctx, l, client.InNamespace(namespace)); err != nil {
			return err
		}
	}
	var docs []string
	add := func(kind string, obj client.Object, spec any) error {
		meta := map[string]any{"name": obj.GetName(), "namespace": obj.GetNamespace()}
		if l := obj.GetLabels(); len(l) > 0 {
			meta["labels"] = l
		}
		ann := map[string]string{}
		for k, v := range obj.GetAnnotations() {
			if k != "kubectl.kubernetes.io/last-applied-configuration" {
				ann[k] = v
			}
		}
		if len(ann) > 0 {
			meta["annotations"] = ann
		}
		raw, err := yaml.Marshal(map[string]any{"apiVersion": v1alpha1.GroupVersion.String(), "kind": kind, "metadata": meta, "spec": spec})
		docs = append(docs, string(raw))
		return err
	}
	for i := range conns.Items {
		if err := add("MatrixConnector", &conns.Items[i], conns.Items[i].Spec); err != nil {
			return err
		}
	}
	for i := range rooms.Items {
		if err := add("MatrixRoom", &rooms.Items[i], rooms.Items[i].Spec); err != nil {
			return err
		}
	}
	for i := range rules.Items {
		if err := add("MatrixAccessRule", &rules.Items[i], rules.Items[i].Spec); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(out, strings.Join(docs, "---\n"))
	return err
}
