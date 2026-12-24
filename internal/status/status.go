// Package status writes the status of the cluster objects: what the connector does with each of
// them, as conditions and facts. Only the process that holds the advisory lock runs it. It writes
// only what differs, never a spec, and what it writes does not make it write again: the settings
// store ignores updates that leave the generation alone.
package status

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	every       = 30 * time.Second
	coalesce    = 200 * time.Millisecond
	probeWait   = 5 * time.Second
	maxAttempts = 3
)

// Options are what the reconciler needs.
type Options struct {
	Store      *kube.Store
	DB         store.DB
	Namespace  string
	Instance   string
	PageURL    string // ends with a slash
	Version    string
	FacebookID func(userID string) string
	Kagent     contract.Kagent
	Bridge     *bridge.Client
	LastSync   func() time.Time
	SyncWindow time.Duration
	Recorder   events.EventRecorder
	Log        *slog.Logger
}

// Reconciler computes and writes the status of every object.
type Reconciler struct {
	o      Options
	log    *slog.Logger
	kick   chan struct{}
	mu     sync.Mutex
	probes probes
	agree  time.Time // when the snapshot was last seen to equal the objects
}

// New makes a reconciler; Run starts it.
func New(o Options) *Reconciler {
	r := &Reconciler{o: o, log: o.Log, kick: make(chan struct{}, 1), agree: time.Now()}
	if r.log == nil {
		r.log = slog.Default()
	}
	return r
}

// Kick asks for a round; it never blocks. A new snapshot and the end of a turn call it.
func (r *Reconciler) Kick() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// ConfigAge is the time since the snapshot was last seen to equal the objects in the cluster.
func (r *Reconciler) ConfigAge() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.agree).Seconds()
}

// Run works until ctx ends.
func (r *Reconciler) Run(ctx context.Context) error {
	r.probe(ctx)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		r.round(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-r.kick:
		case <-tick.C:
			r.probe(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(coalesce):
		}
	}
}

// probe asks kagent and the bridge; the answers are used until the next probe.
func (r *Reconciler) probe(ctx context.Context) {
	p := probes{agents: map[string]bool{}}
	pctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	if list, err := r.o.Kagent.ListAgents(pctx); err == nil {
		p.kagentOK = true
		for _, a := range list {
			p.agents[a.Ref.String()] = a.Ready
		}
	}
	if r.o.Bridge != nil && r.o.Bridge.Configured() {
		p.bridge = "unavailable"
		if _, err := r.o.Bridge.Whoami(pctx); err == nil {
			p.bridge = "connected"
		}
	}
	r.mu.Lock()
	changed := !reflect.DeepEqual(r.probes, p)
	r.probes = p
	r.mu.Unlock()
	if changed {
		r.Kick()
	}
}

func (r *Reconciler) round(ctx context.Context) {
	obs, has := r.o.Store.Observed()
	if !has {
		return
	}
	api := r.o.Store.Client()
	in := client.InNamespace(r.o.Namespace)
	var connectors v1alpha1.MatrixConnectorList
	var rooms v1alpha1.MatrixRoomList
	var rules v1alpha1.MatrixAccessRuleList
	if err := errors.Join(api.List(ctx, &connectors, in), api.List(ctx, &rooms, in), api.List(ctx, &rules, in)); err != nil {
		r.log.Warn("status: the objects cannot be listed", slog.String("error_kind", errKind(err)))
		return
	}
	w := &world{obs: obs, syncAt: r.o.LastSync(), window: r.o.SyncWindow, now: time.Now(), pageURL: r.o.PageURL, version: r.o.Version,
		instance: r.o.Instance, findings: map[kube.ObjectRef][]kube.Finding{}, numbers: map[int64]string{}, rooms: rooms.Items, rules: rules.Items}
	r.mu.Lock()
	w.probes = r.probes
	r.mu.Unlock()
	for _, f := range obs.Findings {
		w.findings[f.Object] = append(w.findings[f.Object], f)
	}
	for ref, n := range obs.RuleNumbers {
		w.numbers[n] = ref.Name
	}
	if !r.read(ctx, w) {
		return
	}
	r.noteAgreement(w, connectors.Items, rooms.Items, rules.Items)

	for i := range connectors.Items {
		c := &connectors.Items[i]
		gen, seen := obs.Generations[ref(kube.KindConnector, &c.ObjectMeta)]
		if !seen {
			continue
		}
		r.push(ctx, c, func() (any, any, []event) {
			old := c.Status
			c.Status = w.connectorStatus(c, gen)
			return old, c.Status, nil
		})
	}
	for i := range rooms.Items {
		rm := &rooms.Items[i]
		gen, seen := obs.Generations[ref(kube.KindRoom, &rm.ObjectMeta)]
		if !seen {
			continue
		}
		r.push(ctx, rm, func() (any, any, []event) {
			old := rm.Status
			rm.Status = w.roomStatus(rm, gen)
			return old, rm.Status, roomEvents(old, rm.Status)
		})
	}
	for i := range rules.Items {
		ru := &rules.Items[i]
		gen, seen := obs.Generations[ref(kube.KindRule, &ru.ObjectMeta)]
		if !seen {
			continue
		}
		r.push(ctx, ru, func() (any, any, []event) {
			old := ru.Status
			ru.Status = w.ruleStatus(ru, gen)
			return old, ru.Status, nil
		})
	}
}

// read fills the facts of the database.
func (r *Reconciler) read(ctx context.Context, w *world) bool {
	fail := func(err error) bool {
		r.log.Warn("status: the database cannot be read", slog.String("error_kind", errKind(err)))
		return false
	}
	list, err := store.ListRooms(ctx, r.o.DB)
	if err != nil {
		return fail(err)
	}
	w.chats = make(map[string]store.Room, len(list))
	for _, c := range list {
		w.chats[c.RoomID] = c
	}
	if w.waiting, err = roomops.WaitingByRoom(ctx, r.o.DB, w.obs.Snapshot, list, r.o.FacebookID); err != nil {
		return fail(err)
	}
	if w.requests, err = roomops.OpenRequests(ctx, r.o.DB); err != nil {
		return fail(err)
	}
	if w.lastRuns, err = store.LastEndedRuns(ctx, r.o.DB); err != nil {
		return fail(err)
	}
	return true
}

// noteAgreement records the time at which every object in the cluster is the one the snapshot was
// built from.
func (r *Reconciler) noteAgreement(w *world, cs []v1alpha1.MatrixConnector, rs []v1alpha1.MatrixRoom, as []v1alpha1.MatrixAccessRule) {
	n := 0
	same := func(ref kube.ObjectRef, gen int64, deleting bool) bool {
		g, seen := w.obs.Generations[ref]
		if !seen {
			return deleting
		}
		n++
		return g == gen
	}
	agree := true
	for i := range cs {
		agree = same(ref(kube.KindConnector, &cs[i].ObjectMeta), cs[i].Generation, false) && agree
	}
	for i := range rs {
		agree = same(ref(kube.KindRoom, &rs[i].ObjectMeta), rs[i].Generation, false) && agree
	}
	for i := range as {
		agree = same(ref(kube.KindRule, &as[i].ObjectMeta), as[i].Generation, as[i].DeletionTimestamp != nil) && agree
	}
	if agree && n == len(w.obs.Generations) {
		r.mu.Lock()
		r.agree = time.Now()
		r.mu.Unlock()
	}
}

type event struct{ typ, reason, note string }

// push computes the status with derive, which sets it on obj and returns the old and the new one;
// when they differ it is written. A conflict is read again, a few times.
func (r *Reconciler) push(ctx context.Context, obj client.Object, derive func() (old, updated any, evs []event)) {
	api := r.o.Store.Client()
	for range maxAttempts {
		old, updated, evs := derive()
		if apiequality.Semantic.DeepEqual(old, updated) {
			return
		}
		err := api.Status().Update(ctx, obj)
		switch {
		case err == nil:
			// A status that was never written before has no change to tell of.
			for _, e := range evs {
				r.o.Recorder.Eventf(obj, nil, e.typ, e.reason, "Reconcile", "%s", e.note)
			}
			return
		case apierrors.IsConflict(err):
			if api.Get(ctx, client.ObjectKeyFromObject(obj), obj) != nil {
				return
			}
		default:
			if !apierrors.IsNotFound(err) {
				r.log.Warn("status: not written", slog.String("error_kind", errKind(err)))
			}
			return
		}
	}
}

func errKind(err error) string {
	var st apierrors.APIStatus
	if errors.As(err, &st) {
		return string(st.Status().Reason)
	}
	return "other"
}

// roomEvents tells what changed between two statuses of a room. A room without an earlier status
// has no change to tell of, so a restart repeats nothing.
func roomEvents(old, updated v1alpha1.MatrixRoomStatus) []event {
	if old.ObservedGeneration == 0 {
		return nil
	}
	var out []event
	reason := func(s v1alpha1.MatrixRoomStatus, typ string) string {
		for _, c := range s.Conditions {
			if c.Type == typ {
				return c.Reason
			}
		}
		return ""
	}
	ready, was := reason(updated, v1alpha1.ConditionReady), reason(old, v1alpha1.ConditionReady)
	switch {
	case ready == was:
	case ready == v1alpha1.ReasonPaused:
		out = append(out, event{corev1.EventTypeNormal, "Paused", "Messages are kept and not answered."})
	case was == v1alpha1.ReasonPaused:
		out = append(out, event{corev1.EventTypeNormal, "Resumed", "Messages are answered again."})
	}
	if ready != was && ready == v1alpha1.ReasonAccessDenied {
		out = append(out, event{corev1.EventTypeWarning, "AccessDenied", "No rule lets this chat in."})
	}
	if a := reason(updated, v1alpha1.ConditionAgentReady); a == v1alpha1.ReasonAgentMissing && a != reason(old, v1alpha1.ConditionAgentReady) {
		out = append(out, event{corev1.EventTypeWarning, "AgentMissing", "The agent of this chat does not exist in kagent."})
	}
	if lt := updated.LastTurn; lt != nil && lt.Outcome == v1alpha1.TurnOutcomeFailed &&
		(old.LastTurn == nil || old.LastTurn.FinishedAt == nil || lt.FinishedAt.After(old.LastTurn.FinishedAt.Time)) {
		name := "TurnFailed"
		if lt.Reason == v1alpha1.ReasonTimedOut {
			name = "TurnTimedOut"
		}
		out = append(out, event{corev1.EventTypeWarning, name, "The last turn ended with " + lt.Reason + "."})
	}
	return out
}
