package cli

import (
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/app"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/objects"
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
			kube, err := objects.InClusterConfig()
			if err != nil {
				slog.Warn("no cluster configuration, the service stays not ready", slog.String("error", err.Error()))
			}
			return app.Run(cmd.Context(), cfg, kube)
		},
	}
}
