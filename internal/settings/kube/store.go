package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Timing of the store. A change of an object is read at once, and the builds that its events ask
// for within coalesce are one build.
const (
	coalesce           = 50 * time.Millisecond
	retryMin           = 100 * time.Millisecond
	defaultRetry       = 10 * time.Second
	defaultCallTimeout = 10 * time.Second
	// settleTimeout is how long a write waits until the own snapshot has it.
	settleTimeout = 5 * time.Second
)

// Options are what Open needs.
type Options struct {
	// Config reaches the API server. The store never changes it.
	Config *rest.Config
	// Namespace is the only namespace that is read and written.
	Namespace string
	// Instance is the name of the one MatrixConnector that counts.
	Instance string
	// Pool gives the numbers of the rules (store.RuleNumber).
	Pool store.DB
	// Values are the connector values that the MatrixConnector object overrides where it sets one.
	Values settings.Values
	// OnSnapshot is called after each new snapshot has been put in place, from the goroutine that
	// builds it: it must not block. Findings and Generations give what was seen by that snapshot.
	OnSnapshot func()
	// CallTimeout is the longest any call to the API server or the database takes, a whole write
	// with its tries included; 10 seconds when zero.
	CallTimeout time.Duration
	// SettleTimeout is how long a write waits until the own snapshot has the change; 5 seconds when zero.
	SettleTimeout time.Duration
	// RetryMax is the longest pause between two tries of a build that failed; 10 seconds when zero.
	RetryMax time.Duration
	// Log gets one line per failed build or watch; slog.Default() when nil.
	Log *slog.Logger
}

// view is what one build saw: the snapshot, the findings, the generation of each object, and which
// object holds which rule. It is put in place as one.
type view struct {
	snap        *settings.Snapshot
	findings    []Finding
	generations map[ObjectRef]int64
	rules       map[int64]ObjectRef
	built       output // what the build made, to tell a retry that changed nothing
}

// Store keeps the configuration in the cluster objects. It reads from a cache of the three kinds in
// the namespace and rebuilds the whole snapshot when an object changes. Without a complete build
// Current says ErrUnavailable; after the first one it always gives the last good snapshot, also
// when the API server is away.
type Store struct {
	o       Options
	log     *slog.Logger
	cfg     *rest.Config
	scheme  *runtime.Scheme
	cache   cache.Cache // made by run, which is the only one to read it
	api     client.Client
	view    atomic.Pointer[view]
	kicks   chan struct{}
	numbers map[string]int64 // only the build goroutine uses it

	mu      sync.Mutex
	changed chan struct{} // closed and replaced when a new snapshot is in place

	// afterRead, when set, is called by a write after it has read the object and before it writes:
	// the tests change the object there, as a second writer would.
	afterRead func()

	cancel    context.CancelFunc
	done      chan struct{}
	cacheDone chan struct{} // closed when the goroutine of the cache has ended (or never began)
	failed    chan struct{} // closed when the cache ended with an error that nobody asked for
}

// Open starts the store. It does not wait for the API server: Current says ErrUnavailable until
// the first complete build, and the store retries until it has one or ctx ends.
func Open(ctx context.Context, o Options) (*Store, error) {
	switch {
	case o.Config == nil:
		return nil, errors.New("kube settings: no rest config")
	case o.Namespace == "" || o.Instance == "":
		return nil, errors.New("kube settings: namespace and instance are needed")
	case o.Pool == nil:
		return nil, errors.New("kube settings: no database for the rule numbers")
	}
	if o.RetryMax <= 0 {
		o.RetryMax = defaultRetry
	}
	if o.CallTimeout <= 0 {
		o.CallTimeout = defaultCallTimeout
	}
	if o.SettleTimeout <= 0 {
		o.SettleTimeout = settleTimeout
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(k8sscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	// The cache holds watches open for minutes: a time limit on its requests would cut them. Only
	// single calls have one.
	watchCfg := rest.CopyConfig(o.Config)
	watchCfg.Timeout = 0
	cfg := rest.CopyConfig(o.Config)
	cfg.Timeout = o.CallTimeout
	api, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("kube settings: client: %w", err)
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &Store{o: o, log: log, cfg: watchCfg, scheme: scheme, api: api, kicks: make(chan struct{}, 1), numbers: map[string]int64{},
		changed: make(chan struct{}), cancel: cancel, done: make(chan struct{}), cacheDone: make(chan struct{}), failed: make(chan struct{})}
	go s.run(ctx)
	return s, nil
}

func dropManagedFields(obj any) (any, error) {
	if m, err := meta.Accessor(obj); err == nil {
		m.SetManagedFields(nil)
	}
	return obj, nil
}

// Failed is closed when the cache of the objects ended with an error while the store was not being
// closed: the snapshot is then old for good and the process must end. The API server being away is
// not this case; the cache goes on trying.
func (s *Store) Failed() <-chan struct{} { return s.failed }

// Close stops the store and waits for its goroutines.
func (s *Store) Close() {
	s.cancel()
	<-s.done
}

// Current returns the last snapshot that a complete build made, or ErrUnavailable before the first.
func (s *Store) Current(context.Context) (*settings.Snapshot, error) {
	v := s.view.Load()
	if v == nil {
		return nil, fmt.Errorf("%w: the settings objects have not been read yet", settings.ErrUnavailable)
	}
	return v.snap, nil
}

// Findings returns what the build of the current snapshot found wrong with each object.
func (s *Store) Findings() []Finding {
	if v := s.view.Load(); v != nil {
		return slices.Clone(v.findings)
	}
	return nil
}

// Generations returns the generation of every object that the build of the current snapshot saw. A
// writer that wants to know that a change counts compares it with the generation it wrote.
func (s *Store) Generations() map[ObjectRef]int64 {
	if v := s.view.Load(); v != nil {
		return maps.Clone(v.generations)
	}
	return map[ObjectRef]int64{}
}

func (s *Store) kick() {
	select {
	case s.kicks <- struct{}{}:
	default:
	}
}

// run sets the cache up, waits for its first sync and then builds on every change.
func (s *Store) run(ctx context.Context) {
	defer close(s.done)
	started := false
	defer func() {
		if started {
			<-s.cacheDone // the cache has been told to stop with ctx; wait until it has
		} else {
			close(s.cacheDone)
		}
	}()
	if !s.setUpWatches(ctx) {
		return
	}
	started = true
	go func() {
		defer close(s.cacheDone)
		if err := s.cache.Start(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("settings cache stopped", slog.String("error_kind", errReason(err)))
			close(s.failed)
		}
	}()
	if !s.cache.WaitForCacheSync(ctx) {
		return
	}
	s.kick()
	wait := retryMin
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kicks:
		}
		sleep(ctx, coalesce)
		for ctx.Err() == nil {
			err := s.rebuild(ctx)
			if err == nil {
				wait = retryMin
				break
			}
			s.log.Warn("settings build incomplete, trying again", slog.String("error_kind", errReason(err)), slog.Duration("retry_in", wait))
			sleep(ctx, wait)
			wait = min(wait*2, s.o.RetryMax)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// setUpWatches makes the cache, asks it for the three informers and tells it to rebuild on each
// change. This is repeated until the API server answers.
func (s *Store) setUpWatches(ctx context.Context) bool {
	handler := toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { s.kick() },
		DeleteFunc: func(any) { s.kick() },
		// A status update and a resync leave the generation alone, and nothing is read from them. A
		// deletion that waits for a finalizer is read: it changes what an allow rule means.
		UpdateFunc: func(oldObj, newObj any) {
			o, err1 := meta.Accessor(oldObj)
			n, err2 := meta.Accessor(newObj)
			if err1 != nil || err2 != nil || o.GetGeneration() != n.GetGeneration() || o.GetUID() != n.GetUID() ||
				(o.GetDeletionTimestamp() == nil) != (n.GetDeletionTimestamp() == nil) {
				s.kick()
			}
		},
	}
	wait := retryMin
	for {
		err := func() error {
			// The cache asks the API server what the kinds are, so it cannot be made while it is away.
			c, err := cache.New(s.cfg, cache.Options{
				Scheme:            s.scheme,
				DefaultNamespaces: map[string]cache.Config{s.o.Namespace: {}},
				// Only the writes read the managed fields, and they read from the API server.
				DefaultTransform: dropManagedFields,
				ByObject: map[client.Object]cache.ByObject{
					&v1alpha1.MatrixConnector{}:  {},
					&v1alpha1.MatrixRoom{}:       {},
					&v1alpha1.MatrixAccessRule{}: {},
				},
			})
			if err != nil {
				return err
			}
			for _, obj := range []client.Object{&v1alpha1.MatrixConnector{}, &v1alpha1.MatrixRoom{}, &v1alpha1.MatrixAccessRule{}} {
				inf, err := c.GetInformer(ctx, obj, cache.BlockUntilSynced(false))
				if err != nil {
					return err
				}
				if _, err := inf.AddEventHandler(handler); err != nil {
					return err
				}
			}
			s.cache = c
			return nil
		}()
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		s.log.Warn("settings watches not set up, trying again", slog.String("error_kind", errReason(err)), slog.Duration("retry_in", wait))
		sleep(ctx, wait)
		wait = min(wait*2, s.o.RetryMax)
	}
}

// rebuild reads the cache and, when every number is there, puts a new snapshot in place.
func (s *Store) rebuild(ctx context.Context) error {
	var connectors v1alpha1.MatrixConnectorList
	var rooms v1alpha1.MatrixRoomList
	var rules v1alpha1.MatrixAccessRuleList
	in := client.InNamespace(s.o.Namespace)
	if err := errors.Join(s.cache.List(ctx, &connectors, in), s.cache.List(ctx, &rooms, in), s.cache.List(ctx, &rules, in)); err != nil {
		return err
	}
	kept := map[string]int64{}
	dbAway := false // after one failure the others of this build are not tried: each could take the whole timeout
	out := build(input{
		instance: s.o.Instance, base: s.o.Values, connectors: connectors.Items, rooms: rooms.Items, rules: rules.Items,
		number: func(uid string) (int64, error) {
			n, ok := s.numbers[uid]
			if !ok {
				if dbAway {
					return 0, errUnnumbered
				}
				cctx, cancel := context.WithTimeout(ctx, s.o.CallTimeout)
				defer cancel()
				var err error
				if n, err = store.RuleNumber(cctx, s.o.Pool, uid); err != nil {
					dbAway = true
					return 0, fmt.Errorf("rule number: %w", err)
				}
			}
			kept[uid] = n
			return n, nil
		},
	})
	s.numbers = kept
	// The same objects again (a retry for the numbers) make no new snapshot.
	if prev := s.view.Load(); prev == nil || !reflect.DeepEqual(prev.built.data, out.data) || !reflect.DeepEqual(prev.built.findings, out.findings) ||
		!reflect.DeepEqual(prev.built.generations, out.generations) || !reflect.DeepEqual(prev.built.rules, out.rules) {
		s.publish(&view{snap: settings.NewSnapshot(out.data), built: out, findings: out.findings, generations: out.generations, rules: out.rules})
	}
	if out.unnumbered > 0 {
		return errUnnumbered
	}
	return nil
}

// errUnnumbered says that a snapshot is in place but some rules are still without a number; the
// build is tried again, with a pause, until the database gives them.
var errUnnumbered = errors.New("rule numbers missing")

func (s *Store) publish(v *view) {
	s.mu.Lock()
	s.view.Store(v)
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	if s.o.OnSnapshot != nil {
		s.o.OnSnapshot()
	}
}

// waitFor waits until the current view satisfies ok, at most d.
func (s *Store) waitFor(ctx context.Context, d time.Duration, ok func(*view) bool) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		s.mu.Lock()
		changed := s.changed
		s.mu.Unlock()
		if v := s.view.Load(); v != nil && ok(v) {
			return true
		}
		select {
		case <-changed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}
