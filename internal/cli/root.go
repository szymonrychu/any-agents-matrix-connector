// Package cli holds the cobra command tree.
package cli

import "github.com/spf13/cobra"

// Root builds the kagent-matrix-connector root command.
func Root() *cobra.Command {
	root := &cobra.Command{
		Use:           "kagent-matrix-connector",
		Short:         "Connect Matrix rooms to kagent agents",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newServeCmd(), newMigrateCmd(), newVersionCmd())
	return root
}
