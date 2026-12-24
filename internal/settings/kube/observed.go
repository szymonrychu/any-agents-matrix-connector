package kube

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

// Observed is one view of what the store works with: the snapshot and everything the build of it
// saw, taken together so that they agree.
type Observed struct {
	Snapshot    *settings.Snapshot
	Findings    []Finding
	Generations map[ObjectRef]int64
	// RuleNumbers is the number of each rule object that has one.
	RuleNumbers map[ObjectRef]int64
}

// Observed returns the current view, false before the first snapshot.
func (s *Store) Observed() (Observed, bool) {
	v := s.view.Load()
	if v == nil {
		return Observed{}, false
	}
	o := Observed{Snapshot: v.snap, Findings: slices.Clone(v.findings), Generations: maps.Clone(v.generations), RuleNumbers: map[ObjectRef]int64{}}
	for n, ref := range v.rules {
		o.RuleNumbers[ref] = n
	}
	return o, true
}

// Client reads and writes the cluster objects directly, not through the cache. The status of the
// objects is written with it.
func (s *Store) Client() client.Client { return s.api }

// RestConfig is the in-cluster configuration; KUBECONFIG names another one, for tests. No other
// file is read, so a developer's cluster is never reached by accident.
func RestConfig() (*rest.Config, error) {
	if path := os.Getenv("KUBECONFIG"); path != "" {
		return clientcmd.BuildConfigFromFlags("", path)
	}
	return rest.InClusterConfig()
}

var _ settings.Observer = (*Store)(nil)

// WaitObserved waits until the status of the room's object says that the working process has the
// spec as it is now (observedGeneration equals the generation), at most d. A room without an object
// has nothing to wait for.
func (s *Store) WaitObserved(ctx context.Context, roomID string, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		var rooms v1alpha1.MatrixRoomList
		err := s.api.List(ctx, &rooms, client.InNamespace(s.o.Namespace))
		if err == nil {
			var counting *v1alpha1.MatrixRoom
			for i := range rooms.Items {
				r := &rooms.Items[i]
				if r.Spec.RoomID == roomID && (counting == nil || older(&r.ObjectMeta, &counting.ObjectMeta) < 0) {
					counting = r
				}
			}
			if counting == nil || counting.Status.ObservedGeneration >= counting.Generation {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: the working process has not confirmed the change", settings.ErrUnavailable)
		case <-time.After(200 * time.Millisecond):
		}
	}
}
