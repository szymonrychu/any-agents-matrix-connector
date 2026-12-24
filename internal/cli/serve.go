package cli

import (
	"log/slog"

	"github.com/spf13/cobra"
	"k8s.io/client-go/rest"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/app"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

func newServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the service",
		Long:  "Run the service: the tools on TOOLS_ADDR, uploads on FILES_ADDR, /healthz, /readyz and /metrics on METRICS_ADDR.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			logLevel.Set(cfg.LogLevel)
			kube, err := rest.InClusterConfig()
			if err != nil {
				slog.Warn("no cluster configuration, the service stays not ready", slog.String("error", err.Error()))
			}
			return app.Run(cmd.Context(), cfg, kube)
		},
	}
}
