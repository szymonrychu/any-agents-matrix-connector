// Package objects reads the AgentMatrixConnector and AgentMatrixRoom objects and their Secrets
// into one snapshot and writes the status of the objects.
package objects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
)

var (
	_ contract.Directory = (*Store)(nil)
	_ contract.Status    = (*Store)(nil)
)

const (
	defaultRound = 30 * time.Second
	coalesce     = 50 * time.Millisecond
	retryMin     = 100 * time.Millisecond
	retryMax     = 10 * time.Second
	callTimeout  = 10 * time.Second
)

// Options are what Open needs.
type Options struct {
	Config     *rest.Config
	Namespaces []string
	Round      time.Duration // status and Secrets; 30 s when zero
	Log        *slog.Logger
}

// Store is the contract.Directory and contract.Status of the cluster objects. The objects come
// from a cache; Secrets are read and status is written directly.
type Store struct {
	o      Options
	log    *slog.Logger
	scheme *runtime.Scheme
	watch  *rest.Config
	api    client.Client
	kicks  chan struct{}

	mu        sync.Mutex
	view      *view // nil before the first snapshot
	changed   chan struct{}
	said      map[types.NamespacedName]verdict // the last SetRoom
	connected map[types.NamespacedName]verdict // the last SetConnected
	events    map[types.NamespacedName]time.Time
}

// verdict is a reason of a False condition, or an empty one for True.
type verdict struct{ reason, message string }

// InClusterConfig is the configuration of the pod's service account.
func InClusterConfig() (*rest.Config, error) { return rest.InClusterConfig() }

// Open makes the store; Run fills it and keeps it current.
func Open(_ context.Context, o Options) (*Store, error) {
	if o.Config == nil || len(o.Namespaces) == 0 {
		return nil, errors.New("objects: a rest config and namespaces are needed")
	}
	if o.Round <= 0 {
		o.Round = defaultRound
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(k8sscheme.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	// The cache holds watches open for minutes: a time limit on its requests would cut them.
	watch := rest.CopyConfig(o.Config)
	watch.Timeout = 0
	direct := rest.CopyConfig(o.Config)
	direct.Timeout = callTimeout
	api, err := client.New(direct, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("objects: client: %w", err)
	}
	return &Store{
		o: o, log: o.Log, scheme: scheme, watch: watch, api: api,
		kicks: make(chan struct{}, 1), changed: make(chan struct{}),
		said:      map[types.NamespacedName]verdict{},
		connected: map[types.NamespacedName]verdict{},
		events:    map[types.NamespacedName]time.Time{},
	}, nil
}

// Run reads the objects until ctx ends. It is called once.
func (s *Store) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := s.setUpCache(ctx)
	if c == nil {
		return nil
	}
	stopped := make(chan error, 1)
	go func() {
		stopped <- c.Start(ctx)
		cancel()
	}()
	s.loop(ctx, c)
	if err := <-stopped; err != nil {
		return fmt.Errorf("objects: cache: %w", err)
	}
	return nil
}

func (s *Store) loop(ctx context.Context, c cache.Cache) {
	if !c.WaitForCacheSync(ctx) {
		return
	}
	s.kick()
	tick := time.NewTicker(s.o.Round)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kicks:
		case <-tick.C:
		}
		sleep(ctx, coalesce)
		for wait := retryMin; ctx.Err() == nil; wait = min(wait*2, retryMax) {
			err := s.round(ctx, c)
			if err == nil || ctx.Err() != nil {
				break
			}
			s.log.Warn("objects not read, trying again", slog.String("error_kind", errReason(err)), slog.Duration("retry_in", wait))
			sleep(ctx, wait)
		}
	}
}

// setUpCache retries until the API server answers; nil when ctx ends first.
func (s *Store) setUpCache(ctx context.Context) cache.Cache {
	handler := toolscache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { s.kick() },
		DeleteFunc: func(any) { s.kick() },
		// Status writes leave the generation alone and nothing is built from them.
		UpdateFunc: func(oldObj, newObj any) {
			o, err1 := meta.Accessor(oldObj)
			n, err2 := meta.Accessor(newObj)
			if err1 != nil || err2 != nil || o.GetGeneration() != n.GetGeneration() || o.GetUID() != n.GetUID() {
				s.kick()
			}
		},
	}
	namespaces := map[string]cache.Config{}
	for _, ns := range s.o.Namespaces {
		namespaces[ns] = cache.Config{}
	}
	for wait := retryMin; ; wait = min(wait*2, retryMax) {
		c, err := cache.New(s.watch, cache.Options{Scheme: s.scheme, DefaultNamespaces: namespaces})
		if err == nil {
			for _, obj := range []client.Object{&v1alpha1.AgentMatrixConnector{}, &v1alpha1.AgentMatrixRoom{}} {
				var inf cache.Informer
				if inf, err = c.GetInformer(ctx, obj, cache.BlockUntilSynced(false)); err == nil {
					_, err = inf.AddEventHandler(handler)
				}
				if err != nil {
					break
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			return c
		}
		s.log.Warn("watches not set up, trying again", slog.String("error_kind", errReason(err)), slog.Duration("retry_in", wait))
		sleep(ctx, wait)
	}
}

// round builds a snapshot from the cache and the Secrets and then writes the status.
func (s *Store) round(ctx context.Context, c cache.Cache) error {
	var connectors v1alpha1.AgentMatrixConnectorList
	var rooms v1alpha1.AgentMatrixRoomList
	if err := errors.Join(c.List(ctx, &connectors), c.List(ctx, &rooms)); err != nil {
		return err
	}
	v, err := s.build(ctx, connectors.Items, rooms.Items)
	if err != nil {
		return err
	}
	s.publish(v)
	s.writeStatus(ctx, connectors.Items, rooms.Items)
	return nil
}

func (s *Store) publish(v *view) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.view
	s.view = v
	forget(s.said, v.roomNames)
	forget(s.events, v.roomNames)
	forget(s.connected, v.connectorNames)
	if prev == nil || !reflect.DeepEqual(prev.connectors, v.connectors) || !reflect.DeepEqual(prev.rooms, v.rooms) {
		close(s.changed)
		s.changed = make(chan struct{})
	}
}

// forget drops what is kept of objects that are gone.
func forget[V any](m map[types.NamespacedName]V, present map[types.NamespacedName]bool) {
	for name := range m {
		if !present[name] {
			delete(m, name)
		}
	}
}

// Ready is nil after the first snapshot.
func (s *Store) Ready(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view == nil {
		return errors.New("objects: not read yet")
	}
	return nil
}

// Changed is closed at the next change of Connectors or of the rooms.
func (s *Store) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

// Connectors gives the usable connectors with their token, sorted by namespace and name.
func (s *Store) Connectors() []contract.Connector {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view == nil {
		return nil
	}
	return slices.Clone(s.view.connectors)
}

// Room is a usable room.
func (s *Store) Room(namespace, name string) (contract.Room, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.view != nil {
		for _, r := range s.view.rooms {
			if r.Namespace == namespace && r.Name == name {
				return s.withHeld(r), true
			}
		}
	}
	return contract.Room{}, false
}

// Rooms gives the usable rooms of the namespace, sorted by name.
func (s *Store) Rooms(namespace string) []contract.Room {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []contract.Room
	if s.view != nil {
		for _, r := range s.view.rooms {
			if r.Namespace == namespace {
				out = append(out, s.withHeld(r))
			}
		}
	}
	return out
}

// withHeld must be called with the lock held.
func (s *Store) withHeld(r contract.Room) contract.Room {
	name := types.NamespacedName{Namespace: r.Namespace, Name: r.Name}
	if said, ok := s.said[name]; ok {
		r.Held = said.reason == contract.ReasonPoolNotFound
	} else {
		r.Held = s.view.held[name]
	}
	return r
}

// PoolToken reads the Secret <pool>-token.
func (s *Store) PoolToken(ctx context.Context, namespace, pool string) (string, error) {
	token, err := s.secret(ctx, namespace, pool+"-token", "token")
	switch {
	case err != nil:
		return "", fmt.Errorf("pool token: %w: %w", &contract.Unavailable{}, err)
	case token == "":
		return "", contract.ErrOperatorNotFound
	}
	return token, nil
}

// secret is empty without an error when the Secret or its key is not there, or may not be read.
func (s *Store) secret(ctx context.Context, namespace, name, key string) (string, error) {
	var secret corev1.Secret
	err := s.api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(secret.Data[key]), nil
}

func (s *Store) kick() {
	select {
	case s.kicks <- struct{}{}:
	default:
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

// errReason names an error for a log line without its text, which can hold object names or values.
func errReason(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return "api " + string(apierrors.ReasonForError(err))
	}
	return errkind.Of(err)
}
