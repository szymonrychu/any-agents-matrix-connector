// Package configmove moves the configuration from the old tables into the cluster objects and
// back. The move never overwrites an object with other content, keeps the number of every rule,
// and sets its mark only after every field was compared.
package configmove

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// ErrStopped says that the move found a difference or a refusal and wrote no mark. The output
// names each object.
var ErrStopped = errors.New("the move stopped: see the objects marked different or refused")

// CrashPoints are the names of the points where tests cut the move off, in order.
var CrashPoints = []string{"after-deny-rules", "after-rules", "after-rooms", "after-numbers", "after-connector", "before-mark"}

// Options are what the commands need.
type Options struct {
	URL, Namespace, Instance, Version string
	Out                               io.Writer
	ShowValues                        bool
	// LockWait is how long to wait for the lock of the working process (60s), ConnectorWait how
	// long for the MatrixConnector object of the chart (2m), checked every ConnectorPoll (2s).
	LockWait, ConnectorWait, ConnectorPoll time.Duration
	// Client is asked for only when the cluster is needed.
	Client func() (client.Client, error)
}

// Mode of Migrate.
type Mode struct{ DryRun, Again bool }

func (o *Options) defaults() {
	if o.LockWait == 0 {
		o.LockWait = 60 * time.Second
	}
	if o.ConnectorWait == 0 {
		o.ConnectorWait = 2 * time.Minute
	}
	if o.ConnectorPoll == 0 {
		o.ConnectorPoll = 2 * time.Second
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
}

// item is one object of the move and what is to be done with it.
type item struct {
	kind   kube.Kind
	name   string
	action string // create, same, different, refused
	fields []string
	values []string // field=value, shown only with --show-values
	note   string
}

func (i item) stops() bool { return i.action == "different" || i.action == "refused" }

func printItems(o Options, items []item) {
	w := tabwriter.NewWriter(o.Out, 0, 4, 2, ' ', 0)
	for _, i := range items {
		extra := strings.Join(i.fields, ",")
		if o.ShowValues && len(i.values) > 0 {
			extra += " " + strings.Join(i.values, " ")
		}
		if i.note != "" {
			extra += " (" + i.note + ")"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", i.kind, i.name, i.action, extra)
	}
	_ = w.Flush()
}

func anyStops(items []item) bool {
	for _, i := range items {
		if i.stops() {
			return true
		}
	}
	return false
}

func sortItems(items []item) {
	rank := func(i item) int {
		switch {
		case i.kind == kube.KindRule && strings.HasPrefix(i.name, "deny-"):
			return 0
		case i.kind == kube.KindRule:
			return 1
		case i.kind == kube.KindRoom:
			return 2
		}
		return 3
	}
	sort.SliceStable(items, func(a, b int) bool { return rank(items[a]) < rank(items[b]) })
}

// takeLock holds the advisory lock of the working process on a connection of its own.
func takeLock(ctx context.Context, url string, wait time.Duration) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("lock: connect: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", store.WorkerLockID).Scan(&got); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("lock: %w", err)
		}
		if got {
			return conn, nil
		}
		if time.Now().After(deadline) {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("lock: the working process holds the lock of the database for more than %v", wait)
		}
		select {
		case <-ctx.Done():
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func point(name string) { crash.Point(name) }
