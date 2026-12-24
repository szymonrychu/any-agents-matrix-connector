package objects

import (
	"context"
	"log/slog"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

const attempts = 3

// SetRoom writes the condition Accepted of the room; a problem of the object itself wins.
func (s *Store) SetRoom(ctx context.Context, namespace, name, reason, message string) error {
	at := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	s.said[at] = verdict{reason, message}
	s.mu.Unlock()
	var r v1alpha1.AgentMatrixRoom
	if err := s.api.Get(ctx, at, &r); err != nil {
		return client.IgnoreNotFound(err)
	}
	return client.IgnoreNotFound(push(ctx, s.api, &r, s.roomStatus))
}

// SetConnected writes the condition Connected of the connector.
func (s *Store) SetConnected(ctx context.Context, namespace, name, reason, message string) error {
	at := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	s.connected[at] = verdict{reason, message}
	s.mu.Unlock()
	var c v1alpha1.AgentMatrixConnector
	if err := s.api.Get(ctx, at, &c); err != nil {
		return client.IgnoreNotFound(err)
	}
	return client.IgnoreNotFound(push(ctx, s.api, &c, s.connectorStatus))
}

// RoomEvent remembers the newest event of the room for the next round.
func (s *Store) RoomEvent(namespace, name string, at time.Time) {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.After(s.events[key]) {
		s.events[key] = at
	}
}

func (s *Store) writeStatus(ctx context.Context, connectors []v1alpha1.AgentMatrixConnector, rooms []v1alpha1.AgentMatrixRoom) {
	failed := func(err error) {
		if err != nil && !apierrors.IsNotFound(err) && ctx.Err() == nil {
			s.log.Warn("status not written", slog.String("error_kind", errReason(err)))
		}
	}
	for i := range connectors {
		failed(push(ctx, s.api, &connectors[i], s.connectorStatus))
	}
	for i := range rooms {
		failed(push(ctx, s.api, &rooms[i], s.roundStatus))
	}
}

func (s *Store) roomStatus(r *v1alpha1.AgentMatrixRoom) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r.Status.ObservedGeneration = r.Generation
	var problem verdict
	var refused bool
	if s.view != nil {
		problem, refused = s.view.problems[r.UID]
	}
	said, spoke := s.said[key(r)]
	stored := meta.FindStatusCondition(r.Status.Conditions, v1alpha1.ConditionAccepted)
	switch {
	case refused:
		setCondition(&r.Status.Conditions, v1alpha1.ConditionAccepted, problem, r.Generation)
	case spoke:
		if said.reason == contract.ReasonPoolNotFound {
			pool := string(r.Spec.PoolRef)
			said.message = "SessionPool " + pool + " or its Secret " + pool + "-token is not there"
		}
		setCondition(&r.Status.Conditions, v1alpha1.ConditionAccepted, said, r.Generation)
	// A hold of an earlier process stays until the sync loop says otherwise.
	case stored == nil || stored.Reason != contract.ReasonPoolNotFound:
		setCondition(&r.Status.Conditions, v1alpha1.ConditionAccepted, verdict{}, r.Generation)
	}
}

// roundStatus is roomStatus with the time of the last event, which is written in the round only.
func (s *Store) roundStatus(r *v1alpha1.AgentMatrixRoom) {
	s.roomStatus(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if at, ok := s.events[key(r)]; ok {
		at = at.Truncate(time.Second)
		if last := r.Status.LastEventTime; last == nil || at.After(last.Time) {
			r.Status.LastEventTime = &metav1.Time{Time: at}
		}
	}
}

func (s *Store) connectorStatus(c *v1alpha1.AgentMatrixConnector) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.Status.ObservedGeneration = c.Generation
	var problem verdict
	if s.view != nil {
		problem = s.view.problems[c.UID]
	}
	setCondition(&c.Status.Conditions, v1alpha1.ConditionAccepted, problem, c.Generation)
	if v, ok := s.connected[key(c)]; ok {
		setCondition(&c.Status.Conditions, v1alpha1.ConditionConnected, v, c.Generation)
	}
}

func setCondition(conditions *[]metav1.Condition, typ string, v verdict, generation int64) {
	c := metav1.Condition{Type: typ, Status: metav1.ConditionFalse, Reason: v.reason, Message: v.message, ObservedGeneration: generation}
	if v.reason == "" {
		c.Status, c.Reason = metav1.ConditionTrue, typ
	}
	meta.SetStatusCondition(conditions, c)
}

// push applies the wanted status to obj and writes it when that changed something. After a
// conflict the object is read again.
func push[T any, P interface {
	*T
	client.Object
}](ctx context.Context, api client.Client, obj P, apply func(P)) error {
	var err error
	for range attempts {
		before := obj.DeepCopyObject()
		apply(obj)
		if apiequality.Semantic.DeepEqual(before, obj) {
			return nil
		}
		if err = api.Status().Update(ctx, obj); !apierrors.IsConflict(err) {
			return err
		}
		fresh := P(new(T))
		if err := api.Get(ctx, client.ObjectKeyFromObject(obj), fresh); err != nil {
			return err
		}
		obj = fresh
	}
	return err
}
