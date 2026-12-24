package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// defaultPauseWait bounds room pause --wait. A question nobody answers keeps its run open for up
// to a day, so the wait has a bound of its own.
const defaultPauseWait = 10 * time.Minute

// pauseCheckEvery is how often room pause --wait looks for an open run.
const pauseCheckEvery = time.Second

func newRoomCmd() *cobra.Command {
	room := &cobra.Command{
		Use:   "room",
		Short: "Commands for one room: list, import, export, take-over, pause",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), cmd.UsageString())
			return &UsageError{Err: errors.New("room needs a command")}
		},
	}
	room.AddCommand(newRoomListCmd(), newRoomImportCmd(), newRoomExportCmd(), newRoomTakeOverCmd(), newRoomPauseCmd())
	return room
}

// openDB opens the database of DATABASE_URL; it needs no other setting.
func openDB(ctx context.Context) (*pgxpool.Pool, error) {
	url, err := config.LoadDatabaseURL()
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, url.Value())
}

// settingsWait is how long a command waits for the first read of the settings objects.
const settingsWait = 30 * time.Second

// openSettings opens the settings objects of the pod's namespace and waits until they are read.
// The commands that use it read and write the settings of rooms only.
func openSettings(ctx context.Context, db store.DB) (*kube.Store, error) {
	svc, err := config.LoadService()
	if err != nil {
		return nil, err
	}
	rc, err := kube.RestConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes: %w", err)
	}
	st, err := kube.Open(ctx, kube.Options{Config: rc, Namespace: svc.Namespace, Instance: svc.ConnectorName, Pool: db, Values: settings.DefaultValues()})
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(settingsWait)
	for {
		if _, err := st.Current(ctx); err == nil {
			return st, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			st.Close()
			return nil, fmt.Errorf("the settings objects cannot be read: %w", settings.ErrUnavailable)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// roomFlag adds the required --room flag.
func roomFlag(cmd *cobra.Command, room *string) {
	cmd.Flags().StringVar(room, "room", "", "the Matrix room id (required)")
	_ = cmd.MarkFlagRequired("room")
}

// inputError makes an unknown room or marker a usage error.
func inputError(err error) error {
	if roomops.IsInput(err) {
		return &UsageError{Err: err}
	}
	return err
}

func newRoomListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the rooms with their agent, pause and active session",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDB(cmd.Context())
			if err != nil {
				return err
			}
			defer db.Close()
			cfg, err := openSettings(cmd.Context(), db)
			if err != nil {
				return err
			}
			defer cfg.Close()
			rooms, err := roomops.List(cmd.Context(), db, cfg)
			if err != nil {
				return err
			}
			var b strings.Builder
			b.WriteString("ROOM\tKIND\tMEMBERSHIP\tAGENT\tSTATE\tSESSION\tNAME\n")
			for _, r := range rooms {
				state := "-"
				if r.Paused {
					state = "paused"
				}
				b.WriteString(strings.Join([]string{r.RoomID, dash(r.Kind), r.Membership, dash(r.Agent), state, dash(r.Session), dash(r.Name)}, "\t") + "\n")
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			if _, err := io.WriteString(w, b.String()); err != nil {
				return err
			}
			return w.Flush()
		},
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func newRoomImportCmd() *cobra.Command {
	var room, agent string
	cmd := &cobra.Command{
		Use:   "import --room <id> --agent <namespace/name>",
		Short: "Set the settings and notes of a room from the JSON on stdin, and its agent",
		Long: `Read {"settings": {trigger, agent_aliases, anonymize_names, agents_may_initiate, agents_may_send_files},
"notes": [{section, body, version}]} from stdin and store it in one transaction: the notes of the room are
replaced by those of the file, and the agent of the room is --agent. The settings are stored first and the
notes after them, so a command that stops half way is run again.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := contract.ParseAgentRef(agent); err != nil {
				return &UsageError{Err: fmt.Errorf("--agent: %w", err)}
			}
			var t roomops.Transfer
			dec := json.NewDecoder(cmd.InOrStdin())
			dec.DisallowUnknownFields()
			if err := dec.Decode(&t); err != nil {
				return &UsageError{Err: fmt.Errorf("import: stdin: %w", err)}
			}
			if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return &UsageError{Err: errors.New("import: stdin holds more than one JSON value")}
			}
			db, err := openDB(cmd.Context())
			if err != nil {
				return err
			}
			defer db.Close()
			cfg, err := openSettings(cmd.Context(), db)
			if err != nil {
				return err
			}
			defer cfg.Close()
			if err := roomops.Import(cmd.Context(), db, cfg, room, agent, t); err != nil {
				return inputError(err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "imported %d note sections into %s\n", len(t.Notes), room)
			return err
		},
	}
	roomFlag(cmd, &room)
	cmd.Flags().StringVar(&agent, "agent", "", "the agent of the room, namespace/name (required)")
	_ = cmd.MarkFlagRequired("agent")
	return cmd
}

func newRoomExportCmd() *cobra.Command {
	var room string
	cmd := &cobra.Command{
		Use:   "export --room <id>",
		Short: "Write the settings and notes of a room as JSON, in the shape room import reads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDB(cmd.Context())
			if err != nil {
				return err
			}
			defer db.Close()
			cfg, err := openSettings(cmd.Context(), db)
			if err != nil {
				return err
			}
			defer cfg.Close()
			t, err := roomops.Export(cmd.Context(), db, cfg, room)
			if err != nil {
				return inputError(err)
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(t)
		},
	}
	roomFlag(cmd, &room)
	return cmd
}

func newRoomTakeOverCmd() *cobra.Command {
	var room, after string
	cmd := &cobra.Command{
		Use:   "take-over --room <id> --after-event <event id>",
		Short: "Allow a room, end its pause and answer every message after the given one",
		Long: `Add an allow rule for the room, end its pause, and then decide again, in one transaction, by the
normal rules each unanswered message that came after --after-event (the last message the old connector
accepted), with no limit of waiting messages. An event id that is no message of the room changes
nothing and exits with 2. A command that stops half way is run again. Needs the settings of serve,
for the rules of the room.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			db, err := store.Open(cmd.Context(), cfg.DatabaseURL.Value())
			if err != nil {
				return err
			}
			defer db.Close()
			st, err := openSettings(cmd.Context(), db)
			if err != nil {
				return err
			}
			defer st.Close()
			res, err := roomops.TakeOver(cmd.Context(), db, st, cfg.Policy.Identity, room, after)
			if err != nil {
				return inputError(err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%d messages will be answered\n", res.Waiting)
			return err
		},
	}
	roomFlag(cmd, &room)
	cmd.Flags().StringVar(&after, "after-event", "", "the event id of the last message the old connector accepted (required)")
	_ = cmd.MarkFlagRequired("after-event")
	return cmd
}

func newRoomPauseCmd() *cobra.Command {
	var room string
	var wait, showText bool
	var bound time.Duration
	cmd := &cobra.Command{
		Use:   "pause --room <id> [--wait] [--show-text]",
		Short: "Stop the answers in a room and print the messages nobody will answer",
		Long: `Pause the room: waiting messages become ignored (paused) and new ones are stored but not answered.
An open run goes on to its end, and a pending agent post is still sent; --wait returns when no run is
open and no agent post of the room is pending, or fails after --wait-timeout naming the open run or the
pending rows (an unanswered question keeps its run open for up to a day). Prints the time
and event id of each message the pause left without an answer; the text only with --show-text.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := openDB(cmd.Context())
			if err != nil {
				return err
			}
			defer db.Close()
			cfg, err := openSettings(cmd.Context(), db)
			if err != nil {
				return err
			}
			defer cfg.Close()
			res, err := roomops.Pause(cmd.Context(), db, cfg, room)
			if err != nil {
				return inputError(err)
			}
			var waitErr error
			if wait {
				ctx, cancel := context.WithTimeout(cmd.Context(), bound)
				waitErr = roomops.WaitIdle(ctx, db, room, pauseCheckEvery)
				cancel()
			}
			list, err := roomops.Unanswered(cmd.Context(), db, room, res)
			if err != nil {
				return err
			}
			var b strings.Builder
			_, _ = fmt.Fprintf(&b, "paused %s; %d messages without an answer\n", room, len(list))
			for _, m := range list {
				at := m.ReceivedAt
				if m.OriginTS != nil {
					at = *m.OriginTS
				}
				line := at.UTC().Format(time.RFC3339) + " " + m.EventID
				if showText && m.Body != nil {
					line += " " + strings.ReplaceAll(*m.Body, "\n", " ")
				}
				b.WriteString(line + "\n")
			}
			if _, err := io.WriteString(cmd.OutOrStdout(), b.String()); err != nil {
				return err
			}
			if waitErr != nil {
				return fmt.Errorf("pause: the wait ended after %s: %w", bound, waitErr)
			}
			return nil
		},
	}
	roomFlag(cmd, &room)
	cmd.Flags().BoolVar(&wait, "wait", false, "return only when no run of the room is open and no agent post is pending")
	cmd.Flags().DurationVar(&bound, "wait-timeout", defaultPauseWait, "the longest --wait")
	cmd.Flags().BoolVar(&showText, "show-text", false, "print the text of each message")
	return cmd
}
