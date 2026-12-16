package cli

import (
	"errors"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kubeconfig "sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/version"
)

const podNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func newConfigCmd() *cobra.Command {
	var namespace, name string
	cfg := &cobra.Command{
		Use:   "config",
		Short: "Move the configuration between the tables and the cluster objects",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return &UsageError{Err: errors.New("config needs a command")}
		},
	}
	cfg.PersistentFlags().StringVar(&namespace, "namespace", "", "namespace of the objects (default: POD_NAMESPACE, else the namespace of the pod)")
	cfg.PersistentFlags().StringVar(&name, "name", "", "name of the MatrixConnector object (default: CONNECTOR_NAME)")
	options := func(cmd *cobra.Command) (configmove.Options, error) {
		url, err := config.LoadDatabaseURL()
		if err != nil {
			return configmove.Options{}, err
		}
		ns, inst := namespace, name
		if ns == "" {
			ns = os.Getenv("POD_NAMESPACE")
		}
		if ns == "" {
			if b, err := os.ReadFile(podNamespaceFile); err == nil {
				ns = strings.TrimSpace(string(b))
			}
		}
		if inst == "" {
			inst = os.Getenv("CONNECTOR_NAME")
		}
		if ns == "" || inst == "" {
			return configmove.Options{}, &UsageError{Err: errors.New("the namespace (--namespace) and the name of the MatrixConnector (--name or CONNECTOR_NAME) are needed")}
		}
		return configmove.Options{URL: url.Value(), Namespace: ns, Instance: inst, Version: version.Version, Out: cmd.OutOrStdout(), Client: kubeClient}, nil
	}
	cfg.AddCommand(newConfigMigrateCmd(options), newConfigExportCmd(options), newConfigExportToDatabaseCmd(options))
	return cfg
}

type optionsFunc func(*cobra.Command) (configmove.Options, error)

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

func newConfigMigrateCmd(options optionsFunc) *cobra.Command {
	var mode configmove.Mode
	var show bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Move the configuration of the tables into the cluster objects",
		Long: `Move the rules, rooms, default agent, preamble and agent rights of the tables into the objects
MatrixAccessRule, MatrixRoom and MatrixConnector, keeping the number of every rule. It holds the lock of the
working process (waits up to 60 seconds), never overwrites an object with other content, compares every
field and sets the mark only then. A run after the mark ends at once. --dry-run sends every object with
dryRun=All, takes no lock and writes nothing; exit 1 when something would stop the move.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := options(cmd)
			if err != nil {
				return err
			}
			o.ShowValues = show
			return configmove.Migrate(cmd.Context(), o, mode)
		},
	}
	cmd.Flags().BoolVar(&mode.DryRun, "dry-run", false, "check everything with dryRun=All and write nothing")
	cmd.Flags().BoolVar(&show, "show-values", false, "print values too (otherwise only kinds, names and fields)")
	cmd.Flags().BoolVar(&mode.Again, "again", false, "run the move although the mark is set")
	return cmd
}

func newConfigExportCmd(options optionsFunc) *cobra.Command {
	return &cobra.Command{
		Use:   "export",
		Short: "Write all objects as YAML, without status and server fields",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := options(cmd)
			if err != nil {
				return err
			}
			return configmove.Export(cmd.Context(), o)
		},
	}
}

func newConfigExportToDatabaseCmd(options optionsFunc) *cobra.Command {
	return &cobra.Command{
		Use:   "export-to-database",
		Short: "Write the objects into the old tables, keep the rule numbers and remove the mark",
		Long:  "The way back: after it, release 0.1.2 can run on the tables. Fields that 0.1.2 does not know are listed as lost.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			o, err := options(cmd)
			if err != nil {
				return err
			}
			return configmove.ExportToDatabase(cmd.Context(), o)
		},
	}
}
