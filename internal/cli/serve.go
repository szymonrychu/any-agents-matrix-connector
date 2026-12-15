package cli

import (
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/kagent-matrix-connector/internal/app"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
)

func newServeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "serve",
		Short: "Run the service",
		Long: "Run the service: sync Matrix, run the turns of the agents, serve the tools (TOOLS_ADDR), the page " +
			"(PAGE_ADDR) and /metrics, /healthz and /readyz (METRICS_ADDR). Only one process works at a time; a " +
			"second one waits, not ready, until the first one ends.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel})))
			return app.Run(cmd.Context(), cfg)
		},
	}
}
