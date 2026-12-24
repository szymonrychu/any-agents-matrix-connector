package app

import (
	"context"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/metrics"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/objects"
)

// restartAfter is the wait before a loop that ended by itself starts again.
const restartAfter = 30 * time.Second

// supervisor keeps one sync loop running for each connector object.
type supervisor struct {
	store *objects.Store
	op    contract.Operator
	m     *metrics.Metrics

	mu    sync.RWMutex
	loops map[types.NamespacedName]*connectorLoop
}

type connectorLoop struct {
	con    contract.Connector
	client *matrix.Client
	stop   context.CancelFunc
	done   chan struct{}
}

var _ contract.Clients = (*supervisor)(nil)

func newSupervisor(store *objects.Store, op contract.Operator, m *metrics.Metrics) *supervisor {
	return &supervisor{store: store, op: op, m: m, loops: map[types.NamespacedName]*connectorLoop{}}
}

// Matrix is the client of a connector that has a loop.
func (s *supervisor) Matrix(namespace, connector string) (contract.Matrix, contract.Connector, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	l, ok := s.loops[types.NamespacedName{Namespace: namespace, Name: connector}]
	if !ok {
		return nil, contract.Connector{}, false
	}
	return l.client, l.con, true
}

// run follows the connectors until ctx ends and returns after every loop has ended.
func (s *supervisor) run(ctx context.Context) error {
	for ctx.Err() == nil {
		changed := s.store.Changed()
		s.apply(ctx, s.store.Connectors())
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
	s.apply(ctx, nil)
	return nil
}

// apply stops the loops of the connectors that are gone or changed and starts those that are
// missing. A loop has ended before another one of the same object starts.
func (s *supervisor) apply(ctx context.Context, connectors []contract.Connector) {
	wanted := map[types.NamespacedName]contract.Connector{}
	for _, c := range connectors {
		wanted[types.NamespacedName{Namespace: c.Namespace, Name: c.Name}] = c
	}
	stopped := map[types.NamespacedName]*connectorLoop{}
	s.mu.Lock()
	for name, l := range s.loops {
		if c, ok := wanted[name]; ok && reflect.DeepEqual(c, l.con) {
			delete(wanted, name)
			continue
		}
		l.stop()
		stopped[name] = l
		delete(s.loops, name)
	}
	s.mu.Unlock()
	for name, l := range stopped {
		<-l.done
		if _, replaced := wanted[name]; !replaced {
			s.m.Forget(name.String())
		}
	}
	if ctx.Err() != nil {
		return
	}
	for name, con := range wanted {
		client, err := matrix.New(con)
		if err != nil {
			slog.Error("connector not usable", slog.String("namespace", con.Namespace), slog.String("connector", con.Name),
				slog.String("error_kind", errkind.Of(err)))
			continue
		}
		running, stop := context.WithCancel(ctx)
		l := &connectorLoop{con: con, client: client, stop: stop, done: make(chan struct{})}
		s.mu.Lock()
		s.loops[name] = l
		s.mu.Unlock()
		go s.keep(running, l)
	}
}

// keep runs the loop of one connector until ctx ends.
func (s *supervisor) keep(ctx context.Context, l *connectorLoop) {
	defer close(l.done)
	for ctx.Err() == nil {
		err := matrix.NewLoop(l.client, l.con, s.store, s.op, s.store, s.m, slog.Default()).Run(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Error("sync loop ended", slog.String("namespace", l.con.Namespace), slog.String("connector", l.con.Name),
			slog.String("error_kind", errkind.Of(err)), slog.Duration("retry_in", restartAfter))
		select {
		case <-ctx.Done():
		case <-time.After(restartAfter):
		}
	}
}
