package cli

import (
	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/app"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

func newServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the service",
		Long:  "Run the service: /healthz and /readyz on METRICS_ADDR.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			logLevel.Set(cfg.LogLevel)
			return app.Run(cmd.Context(), cfg)
		},
	}
}
