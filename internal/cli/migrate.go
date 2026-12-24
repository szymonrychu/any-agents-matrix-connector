package cli

import (
	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func newMigrateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "migrate",
		Short: "Apply database migrations",
		Long:  "Bring the schema of the database in DATABASE_URL to the newest version. It needs no other setting.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			url, err := config.LoadDatabaseURL()
			if err != nil {
				return err
			}
			return store.Migrate(cmd.Context(), url.Value())
		},
	}
}
