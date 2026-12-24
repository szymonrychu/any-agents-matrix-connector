package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/version"
)

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print build information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "any-agents-matrix-connector %s\ncommit: %s\nbuilt: %s\n",
				version.Version, version.Commit, version.Date)
			return err
		},
	}
}
