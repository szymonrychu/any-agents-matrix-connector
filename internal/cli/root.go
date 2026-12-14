// Package cli holds the cobra command tree.
package cli

import (
	"errors"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
)

// exitConfig is EX_CONFIG of sysexits.h: the settings are wrong, so a restart cannot help.
const exitConfig = 78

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

// ExitCode is the exit status of the process for the error of a command.
func ExitCode(err error) int {
	var bad *config.Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &bad):
		return exitConfig
	default:
		return 1
	}
}
