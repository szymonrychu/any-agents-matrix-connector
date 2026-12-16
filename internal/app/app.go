// Package app puts the parts of the connector together into the service that `serve` runs.
//
// One process does the work (R41). The metrics port answers at once; then the process opens the
// database, takes a session-level advisory lock on a connection of its own (waiting, and not
// ready, while another process holds it), waits for the first snapshot of the settings objects
// in the cluster (not ready, and nothing is answered, until it has one), checks that the access token belongs to the configured
// user and device, and only then starts the turn engine (which goes on with every open run
// first), the outbox, the workers, the tool and page ports, and last the sync. A lost lock
// connection ends the process.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/admin"
	"github.com/szymonrychu/kagent-matrix-connector/internal/api"
	"github.com/szymonrychu/kagent-matrix-connector/internal/bridge"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/files"
	"github.com/szymonrychu/kagent-matrix-connector/internal/health"
	"github.com/szymonrychu/kagent-matrix-connector/internal/history"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix"
	"github.com/szymonrychu/kagent-matrix-connector/internal/metrics"
	"github.com/szymonrychu/kagent-matrix-connector/internal/outbox"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/roomreq"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/status"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/tools"
	"github.com/szymonrychu/kagent-matrix-connector/internal/turns"
	"github.com/szymonrychu/kagent-matrix-connector/internal/version"
)

// LockID is the key of the advisory lock that the working process holds.
const LockID = store.WorkerLockID

const (
	// lockCheckEvery is how often the lock connection is checked.
	lockCheckEvery = 5 * time.Second
	// minReadyWindow is the shortest time a sync may lie back before the process is not ready.
	minReadyWindow = 30 * time.Second
	// joinEvery is how often an invite to the bridge's management room is looked for.
	joinEvery = 3 * time.Second
	// whoamiEvery is the wait before the bridge is asked again for its management room.
	whoamiEvery = time.Minute
)

// Time limits of the listeners. A tool call may read or write a file for up to a minute (the
// limit of the files module), so the tool port allows two.
const (
	headerTimeout   = 10 * time.Second
	toolsIOTimeout  = 2 * time.Minute
	pageIOTimeout   = 30 * time.Second
	idleTimeout     = 2 * time.Minute
	metricsTimeout  = 30 * time.Second
	maxStartBackoff = 30 * time.Second
)

var errLockLost = errors.New("the connection that holds the lock of the working process is lost")

// Run serves until ctx ends (it returns nil then) or a part fails for good, such as a refused
// access token or a lost lock. A wrong setting found at the start is a *config.Error.
func Run(ctx context.Context, cfg config.Config) error {
	log := slog.Default()
	m := metrics.New()
	var working atomic.Bool
	window := max(3*cfg.Matrix.SyncTimeout, minReadyWindow)
	ready := func(context.Context) error {
		if !working.Load() || time.Since(m.LastSync()) > window {
			return errors.New("not ready")
		}
		return nil
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	mux.Handle("/", health.Handler(ready))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g := &group{cancel: cancel}
	grace := cfg.ShutdownGrace
	if err := g.serve(ctx, "metrics", cfg.Metrics.Addr, &http.Server{Handler: mux, ReadHeaderTimeout: headerTimeout,
		ReadTimeout: metricsTimeout, WriteTimeout: metricsTimeout, IdleTimeout: idleTimeout}, grace); err != nil {
		return err
	}
	err := start(ctx, cfg, g, m, &working, log)
	if err != nil {
		g.fail(err)
	}
	g.wait()
	if g.failed {
		log.Error("stopped", slog.String("error", g.err.Error()))
		return g.err
	}
	return nil
}

// start brings the service up in the order of the package comment and hands every part to g.
func start(ctx context.Context, cfg config.Config, g *group, m *metrics.Metrics, working *atomic.Bool, log *slog.Logger) error {
	url := cfg.DatabaseURL.Value()
	pool, err := openPool(ctx, url, log)
	if err != nil {
		return err
	}
	g.onEnd(pool.Close)
	m.WatchAges(pool)

	lock, err := takeLock(ctx, url, log)
	if err != nil {
		return err
	}
	g.onEnd(func() { _ = lock.Close(context.Background()) })
	g.loop(ctx, "lock", func(ctx context.Context) error { return watchLock(ctx, lock) })
	if err := configmove.CheckMoved(ctx, url); err != nil {
		if errors.Is(err, configmove.ErrNotMoved) {
			return &config.Error{Problems: map[string]string{"database": err.Error()}}
		}
		return fmt.Errorf("move check: %w", err)
	}

	// Nothing is answered without a snapshot: there is no fallback and no default that lets people in.
	first := make(chan struct{})
	var once sync.Once
	var rec atomic.Pointer[status.Reconciler]
	cfgStore, err := openSettings(ctx, cfg, pool, func() {
		once.Do(func() { close(first) })
		if r := rec.Load(); r != nil {
			r.Kick()
		}
	})
	if err != nil {
		return err
	}
	g.onEnd(cfgStore.Close)
	g.loop(ctx, "settings cache", func(ctx context.Context) error {
		select {
		case <-cfgStore.Failed():
			return errors.New("the cache of the settings objects ended")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if err := waitSnapshot(ctx, first, log); err != nil {
		return err
	}

	mx, err := matrix.New(cfg.Matrix)
	if err != nil {
		return err
	}
	if err := checkDevice(ctx, mx, log); err != nil {
		return err
	}

	kc, err := kagent.New(cfg.Kagent)
	if err != nil {
		return err
	}
	g.onEnd(func() { _ = kc.Close() })
	intake := policy.NewIntake(cfg.Policy.Identity)
	inbox, wake := contract.NewWake(), contract.NewWake()
	ob, err := outbox.New(pool, mx, cfgStore, intake, wake, m, cfg.Matrix.UserID)
	if err != nil {
		return err
	}
	m.WatchUnclear(ob.Unclear)
	engine := turns.New(pool, kc, mx, cfg.Turns.Identity, cfgStore, inbox, wake, m)
	fs := files.New(pool, mx, cfg.Files, cfgStore)
	toolHandler := tools.NewServer(kagent.NewAuthenticator(kc, cfg.Tools.Audience),
		tools.NewChat(pool, cfg.Tools, cfgStore, intake, fs, wake), fs, history.NewTool(pool, cfg.History.Identity, cfgStore), roomreq.NewTool(pool, cfg.RoomRequests, cfgStore, intake))
	page, err := admin.New(pool, cfgStore, kc, cfg.Page)
	if err != nil {
		return err
	}
	br := bridge.New(cfg.Bridge)
	worker := roomreq.NewWorker(pool, br, mx, cfg.RoomRequests, cfgStore)
	crawler := history.NewCrawler(pool, mx, cfg.History.Identity, cfgStore)
	syncer := matrix.NewSyncer(mx, pool, cfgStore, intake, inbox, m)
	m.WatchSkipped(syncer.Skipped)

	if err := g.serve(ctx, "tools", cfg.Tools.Addr, &http.Server{Handler: toolHandler, ReadHeaderTimeout: headerTimeout,
		ReadTimeout: toolsIOTimeout, WriteTimeout: toolsIOTimeout, IdleTimeout: idleTimeout}, cfg.ShutdownGrace); err != nil {
		return err
	}
	if err := g.serve(ctx, "page", cfg.Page.Addr, &http.Server{Handler: page, ReadHeaderTimeout: headerTimeout,
		ReadTimeout: pageIOTimeout, WriteTimeout: pageIOTimeout, IdleTimeout: idleTimeout}, cfg.ShutdownGrace); err != nil {
		return err
	}
	if len(cfg.API.Callers) > 0 {
		apiHandler, err := api.New(api.Deps{Pool: pool, Settings: cfgStore, Kagent: kc, Config: cfg.API, Page: cfg.Page})
		if err != nil {
			return err
		}
		if err := g.serve(ctx, "api", cfg.API.Addr, &http.Server{Handler: apiHandler, ReadHeaderTimeout: headerTimeout, MaxHeaderBytes: 32 << 10,
			ReadTimeout: pageIOTimeout, WriteTimeout: pageIOTimeout, IdleTimeout: idleTimeout}, cfg.ShutdownGrace); err != nil {
			return err
		}
	}
	// The engine goes on with the runs a stopped process left open before the sync brings news.
	g.loop(ctx, "turns", engine.Run)
	g.loop(ctx, "outbox", ob.Run)
	g.loop(ctx, "files", fs.Run)
	g.loop(ctx, "room requests", worker.Run)
	g.loop(ctx, "history crawler", crawler.Run)
	g.loop(ctx, "retention", func(ctx context.Context) error { return retain(ctx, pool, cfgStore, log) })
	if br.Configured() {
		g.loop(ctx, "management room", func(ctx context.Context) error { return joinManagementRoom(ctx, pool, br, mx, log) })
	}
	g.loop(ctx, "sync", syncer.Run)
	recorder, err := newRecorder(ctx, g)
	if err != nil {
		return err
	}
	r := status.New(status.Options{Store: cfgStore, DB: pool, Namespace: cfg.Namespace, Instance: cfg.ConnectorName, PageURL: cfg.Page.PublicURL,
		Version: version.Version, FacebookID: cfg.Page.FacebookID, Kagent: kc, Bridge: br, LastSync: m.LastSync,
		SyncWindow: max(3*cfg.Matrix.SyncTimeout, minReadyWindow), Recorder: recorder})
	rec.Store(r)
	m.WatchConfigAge(r.ConfigAge)
	m.OnTurn(r.Kick)
	g.loop(ctx, "status", r.Run)
	working.Store(true)
	log.Info("started", slog.String("tools", cfg.Tools.Addr), slog.String("page", cfg.Page.Addr), slog.String("metrics", cfg.Metrics.Addr))
	return nil
}

// openSettings starts the store on the cluster objects of the pod's namespace. It does not wait for
// the API server.
func openSettings(ctx context.Context, cfg config.Config, pool store.DB, onSnapshot func()) (*kube.Store, error) {
	rc, err := kube.RestConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes: %w", err)
	}
	return kube.Open(ctx, kube.Options{Config: rc, Namespace: cfg.Namespace, Instance: cfg.ConnectorName, Pool: pool,
		Values: settings.DefaultValues(), OnSnapshot: onSnapshot})
}

// newRecorder makes the recorder of the events of the objects (events.k8s.io); it stops with g.
func newRecorder(ctx context.Context, g *group) (events.EventRecorder, error) {
	rc, err := kube.RestConfig()
	if err != nil {
		return nil, fmt.Errorf("kubernetes: %w", err)
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("kubernetes: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	b := events.NewBroadcaster(&events.EventSinkImpl{Interface: cs.EventsV1()})
	if err := b.StartRecordingToSinkWithContext(ctx); err != nil {
		return nil, fmt.Errorf("kubernetes events: %w", err)
	}
	g.onEnd(b.Shutdown)
	return b.NewRecorder(scheme, "kagent-matrix-connector"), nil
}

// waitSnapshot waits, not ready, until the store has read the objects once.
func waitSnapshot(ctx context.Context, first <-chan struct{}, log *slog.Logger) error {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-first:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			log.Warn("the settings objects have not been read yet, waiting")
		}
	}
}

// openPool connects to the database, waiting while it cannot be reached.
func openPool(ctx context.Context, url string, log *slog.Logger) (*pgxpool.Pool, error) {
	if _, err := pgxpool.ParseConfig(url); err != nil {
		return nil, &config.Error{Problems: map[string]string{"DATABASE_URL": "not a valid value"}}
	}
	wait := time.Second
	for {
		pool, err := store.Open(ctx, url)
		if err == nil {
			return pool, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.Warn("database not reachable, trying again", slog.Duration("in", wait))
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
		wait = min(2*wait, maxStartBackoff)
	}
}

// takeLock takes the lock of the working process on a connection of its own and waits while
// another process holds it.
func takeLock(ctx context.Context, url string, log *slog.Logger) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("lock: connect: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", LockID).Scan(&got); err != nil {
		_ = conn.Close(context.Background())
		return nil, fmt.Errorf("lock: %w", err)
	}
	if !got {
		log.Info("another process holds the lock of the working process, waiting")
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", LockID); err != nil {
			_ = conn.Close(context.Background())
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("lock: %w", err)
		}
	}
	log.Info("holding the lock of the working process")
	return conn, nil
}

// watchLock checks the lock connection until ctx ends; it fails when the connection is lost.
func watchLock(ctx context.Context, conn *pgx.Conn) error {
	for {
		if err := sleep(ctx, lockCheckEvery); err != nil {
			return nil
		}
		check, cancel := context.WithTimeout(ctx, lockCheckEvery)
		_, err := conn.Exec(check, "SELECT 1")
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return errLockLost
		}
	}
}

// checkDevice fails with a *config.Error when the token belongs to another user or device, and
// waits while the homeserver cannot be reached.
func checkDevice(ctx context.Context, mx *matrix.Client, log *slog.Logger) error {
	wait := time.Second
	for {
		err := mx.CheckDevice(ctx)
		var unavailable *contract.Unavailable
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &unavailable):
			log.Warn("homeserver not reachable for the device check, trying again", slog.Duration("in", wait))
			if err := sleep(ctx, wait); err != nil {
				return err
			}
			wait = min(2*wait, maxStartBackoff)
		case strings.Contains(err.Error(), "the token belongs to user"):
			log.Error("wrong account", slog.String("error", err.Error()))
			return &config.Error{Problems: map[string]string{"MATRIX_USER_ID": "is not the user of the access token"}}
		case strings.Contains(err.Error(), "the token belongs to device"):
			log.Error("wrong account", slog.String("error", err.Error()))
			return &config.Error{Problems: map[string]string{"MATRIX_DEVICE_ID": "is not the device of the access token"}}
		default:
			return fmt.Errorf("device check: %w", err)
		}
	}
}

// joinManagementRoom asks the bridge for its management room and joins it when the bot is
// invited, as the old connector did. Without an answer of the bridge it asks again later.
func joinManagementRoom(ctx context.Context, db store.DB, br *bridge.Client, mx contract.Matrix, log *slog.Logger) error {
	var room string
	for room == "" {
		who, err := br.Whoami(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil && who.ManagementRoom == "" {
			<-ctx.Done() // the bridge has none: nothing to join
			return nil
		}
		if err == nil {
			room = who.ManagementRoom
			break
		}
		log.Warn("bridge whoami failed; the management room is not auto-joined yet", slog.String("error_kind", fmt.Sprintf("%T", err)))
		if err := sleep(ctx, whoamiEvery); err != nil {
			return nil
		}
	}
	for {
		var invited bool
		err := db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM rooms WHERE room_id = $1 AND membership = 'invite')", room).Scan(&invited)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			log.Warn("management room: database error", slog.String("error_kind", fmt.Sprintf("%T", err)))
		case invited:
			if err := mx.Join(ctx, room); err != nil {
				if errors.Is(err, contract.ErrMatrixAuth) {
					return err
				}
				if ctx.Err() == nil {
					log.Warn("join of the management room failed, trying again", slog.String("room", room))
				}
			} else {
				log.Info("joined the management room", slog.String("room", room))
			}
		}
		if err := sleep(ctx, joinEvery); err != nil {
			return nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// group runs the parts of the service. The first part that fails ends all of them.
type group struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	err    error
	failed bool
	ends   []func()
}

// fail records the first failure and stops every part.
func (g *group) fail(err error) {
	g.mu.Lock()
	if g.err == nil {
		g.err = err
		g.failed = !errors.Is(err, context.Canceled)
	}
	g.mu.Unlock()
	g.cancel()
}

// loop runs f until ctx ends; an error of f, other than the end of ctx, ends the service.
func (g *group) loop(ctx context.Context, name string, f func(context.Context) error) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		err := f(ctx)
		switch {
		case err != nil && !errors.Is(err, context.Canceled):
			g.fail(fmt.Errorf("%s: %w", name, err))
		case ctx.Err() == nil:
			g.fail(fmt.Errorf("%s: ended", name))
		}
	}()
}

// serve listens on addr and serves until ctx ends, then shuts down within grace.
func (g *group) serve(ctx context.Context, name, addr string, srv *http.Server, grace time.Duration) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("%s port: %w", name, err)
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		errc := make(chan error, 1)
		go func() { errc <- srv.Serve(ln) }()
		select {
		case err := <-errc:
			g.fail(fmt.Errorf("%s port: %w", name, err))
			return
		case <-ctx.Done():
		}
		shutdown, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Warn("listener ended", slog.String("port", name), slog.String("error", err.Error()))
		}
	}()
	return nil
}

// onEnd runs f after every part has stopped, the last added first.
func (g *group) onEnd(f func()) {
	g.mu.Lock()
	g.ends = append(g.ends, f)
	g.mu.Unlock()
}

// wait waits for the end of ctx or of a failure, then for every part, and runs the onEnd functions.
func (g *group) wait() {
	g.wg.Wait()
	g.mu.Lock()
	ends := g.ends
	g.mu.Unlock()
	for i := len(ends) - 1; i >= 0; i-- {
		ends[i]()
	}
}
