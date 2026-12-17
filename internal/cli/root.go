// Package cli holds the cobra command tree.
package cli

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
)

const (
	// exitConfig is EX_CONFIG of sysexits.h: the settings are wrong, so a restart cannot help.
	exitConfig = 78
	// exitUsage is the status of a wrong command line, as argparse uses it.
	exitUsage = 2
)

// UsageError is a wrong command line: an unknown command or flag, or a missing argument.
type UsageError struct{ Err error }

func (e *UsageError) Error() string { return e.Err.Error() }

func (e *UsageError) Unwrap() error { return e.Err }

// Root builds the kagent-matrix-connector root command.
func Root() *cobra.Command {
	root := &cobra.Command{
		Use:              "kagent-matrix-connector",
		Short:            "Connect Matrix rooms to kagent agents",
		SilenceUsage:     true,
		SilenceErrors:    true,
		PersistentPreRun: func(*cobra.Command, []string) { setupLogging(slog.LevelInfo) },
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				_, _ = fmt.Fprint(cmd.ErrOrStderr(), cmd.UsageString())
				return &UsageError{Err: fmt.Errorf("unknown command %q", args[0])}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, _ = fmt.Fprint(cmd.OutOrStdout(), cmd.UsageString())
			return &UsageError{Err: errors.New("no command given")}
		},
	}
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		_, _ = fmt.Fprint(cmd.ErrOrStderr(), cmd.UsageString())
		return &UsageError{Err: err}
	})
	root.AddCommand(newServeCmd(), newMigrateCmd(), newVersionCmd(), newRoomCmd(), newConfigCmd())
	return root
}

// ExitCode is the exit status of the process for the error of a command.
func ExitCode(err error) int {
	var bad *config.Error
	var usage *UsageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &bad):
		return exitConfig
	case errors.As(err, &usage):
		return exitUsage
	default:
		return 1
	}
}
