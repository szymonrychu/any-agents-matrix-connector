package kube

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

var _ settings.Store = (*Store)(nil)

// maxAttempts is how often a write reads again and tries again after a conflict.
const maxAttempts = 5

const (
	annChangedBy   = v1alpha1.Group + "/changed-by"
	annChangedFrom = v1alpha1.Group + "/changed-from"
	fromPage       = "page"
)

// Every write reads the object fresh from the API server (never the cache), changes a copy and
// updates it with the resourceVersion it read, as the field manager fieldManager. The write is a
// plain Update or Create: the objects are shared with git, whose Apply keeps its own fields.

// written says what a write stored, for the wait until the own snapshot has it.
type written struct {
	ref        ObjectRef
	generation int64
	deleted    bool
}

func writtenOf(kind Kind, o client.Object) *written {
	return &written{ref: ObjectRef{Kind: kind, Name: o.GetName(), UID: o.GetUID()}, generation: o.GetGeneration()}
}

// write is the frame of every write: one timeout for the whole call, the error mapped, and the wait
// until the own snapshot has what was stored.
func (s *Store) write(ctx context.Context, f func(ctx context.Context) (*written, error)) error {
	callCtx, cancel := context.WithTimeout(ctx, s.o.CallTimeout)
	defer cancel()
	w, err := f(callCtx)
	if err != nil {
		return s.fail(ctx, err)
	}
	s.settle(ctx, w)
	return nil
}

// settle waits until the snapshot has the write. After the timeout it gives up quietly: the change
// is stored, and counts as soon as the snapshot catches up.
func (s *Store) settle(ctx context.Context, w *written) {
	if w == nil {
		return
	}
	s.waitFor(ctx, s.o.SettleTimeout, func(v *view) bool {
		g, ok := v.generations[w.ref]
		if w.deleted {
			return !ok
		}
		return ok && g >= w.generation
	})
}

// fail turns an error of a call into the error of the Writer. A caller that gave up gets its own
// error. The API server or the database not reachable, a 5xx, 429, 401 and 403, and a call that ran
// out of time are ErrUnavailable, with the cause wrapped. What the server refused is named by field
// and reason, never with the value: it can be a note, a preamble or an alias.
func (s *Store) fail(parent context.Context, err error) error {
	switch {
	case parent.Err() != nil:
		return err
	case errors.Is(err, settings.ErrStale), errors.Is(err, settings.ErrRuleExists), errors.Is(err, settings.ErrManagedElsewhere),
		errors.Is(err, settings.ErrUnavailable):
		return err
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return fmt.Errorf("%w: %w", settings.ErrUnavailable, err)
	}
	st := status.Status()
	switch {
	case st.Code == 401, st.Code == 403, st.Code == 429, st.Code >= 500:
		return fmt.Errorf("%w: %w", settings.ErrUnavailable, err)
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		var fields []string
		if st.Details != nil {
			for _, c := range st.Details.Causes {
				fields = append(fields, c.Field+" ("+string(c.Type)+")")
			}
		}
		return fmt.Errorf("kube settings: the cluster refused the object: %s", strings.Join(fields, ", "))
	}
	return fmt.Errorf("kube settings: the cluster answered %d %s", st.Code, st.Reason)
}

// annotate records who asked for the change and from where.
func annotate(ctx context.Context, o client.Object) {
	a, _ := settings.ActorFrom(ctx)
	from := cmpOr(a.From, fromPage)
	ann := map[string]string{}
	for k, v := range o.GetAnnotations() {
		ann[k] = v
	}
	ann[annChangedFrom] = from
	if a.By != "" {
		ann[annChangedBy] = a.By
	} else {
		delete(ann, annChangedBy)
	}
	o.SetAnnotations(ann)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

var writeOpts = []client.CreateOption{client.FieldOwner(fieldManager)}

func (s *Store) create(ctx context.Context, o client.Object) error {
	annotate(ctx, o)
	o.SetNamespace(s.o.Namespace)
	return s.api.Create(ctx, o, writeOpts...)
}

func (s *Store) update(ctx context.Context, o client.Object) error {
	annotate(ctx, o)
	o.SetManagedFields(nil) // the server keeps the ones it has
	return s.api.Update(ctx, o, client.FieldOwner(fieldManager))
}

func (s *Store) hook() {
	if s.afterRead != nil {
		s.afterRead()
	}
}

func agentPtr(agent string) *v1alpha1.AgentRef {
	if agent == "" {
		return nil
	}
	r := refOf(agent)
	return &r
}

// ---- rooms ----

func (s *Store) findRoom(ctx context.Context, roomID string) (*v1alpha1.MatrixRoom, error) {
	var list v1alpha1.MatrixRoomList
	if err := s.api.List(ctx, &list, client.InNamespace(s.o.Namespace)); err != nil {
		return nil, err
	}
	var found *v1alpha1.MatrixRoom
	for i := range list.Items {
		r := &list.Items[i]
		if r.Spec.RoomID == roomID && (found == nil || older(&r.ObjectMeta, &found.ObjectMeta) < 0) {
			found = r
		}
	}
	return found, nil
}

func applyRoomPatch(spec v1alpha1.MatrixRoomSpec, p store.RoomSettingsPatch) v1alpha1.MatrixRoomSpec {
	spec.AgentRef = cloneRef(spec.AgentRef)
	if p.Agent.Set {
		spec.AgentRef = agentPtr(p.Agent.Value)
	}
	if p.Trigger.Set {
		spec.Trigger = ""
		if p.Trigger.Value != "" {
			if t, ok := triggerFromStore(p.Trigger.Value); ok {
				spec.Trigger = t
			} else {
				spec.Trigger = v1alpha1.TriggerMention // the narrower one
			}
		}
	}
	if p.AgentsMayInitiate.Set {
		spec.AgentsMayInitiate = p.AgentsMayInitiate.Value
	}
	if p.AgentsMaySendFiles.Set {
		spec.AgentsMaySendFiles = p.AgentsMaySendFiles.Value
	}
	if p.AnonymizeNames.Set {
		spec.AnonymizeNames = p.AnonymizeNames.Value
	}
	if p.Paused.Set {
		spec.Paused = p.Paused.Value
	}
	if p.AgentAliases.Set {
		spec.AgentAliases = slices.Clone(p.AgentAliases.Value)
	}
	if len(spec.AgentAliases) == 0 {
		spec.AgentAliases = nil
	}
	return spec
}

func cloneRef(r *v1alpha1.AgentRef) *v1alpha1.AgentRef {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

// exemptPausing drops the change of paused to true: stopping the bot never depends on git.
func exemptPausing(old, updated v1alpha1.MatrixRoomSpec, changed []fieldpath.Path) []fieldpath.Path {
	if old.Paused || !updated.Paused {
		return changed
	}
	pausedPath := fieldpath.MakePathOrDie("spec", "paused")
	return slices.DeleteFunc(slices.Clone(changed), func(p fieldpath.Path) bool { return p.Equals(pausedPath) })
}

// PatchRoom changes the settings of a room. The object is found by spec.roomID. A seen that is
// given must be the version of the object (<uid>-<generation>), or "0" for a room without one;
// anything else is ErrStale. A patch that changes nothing writes nothing.
func (s *Store) PatchRoom(ctx context.Context, roomID string, patch store.RoomSettingsPatch, seen *string) error {
	return s.write(ctx, func(ctx context.Context) (*written, error) {
		for range maxAttempts {
			obj, err := s.findRoom(ctx, roomID)
			if err != nil {
				return nil, err
			}
			s.hook()
			if obj == nil {
				if seen != nil && *seen != "0" {
					return nil, settings.ErrStale
				}
				base := v1alpha1.MatrixRoomSpec{RoomID: roomID}
				spec := applyRoomPatch(base, patch)
				if apiequality.Semantic.DeepEqual(base, spec) {
					return nil, nil
				}
				o := &v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.RoomName(roomID)}, Spec: spec}
				switch err := s.create(ctx, o); {
				case apierrors.IsAlreadyExists(err):
					if seen != nil {
						return nil, settings.ErrStale
					}
					continue
				case err != nil:
					return nil, err
				}
				return writtenOf(KindRoom, o), nil
			}
			if seen != nil && roomVersion(&obj.ObjectMeta) != *seen {
				return nil, settings.ErrStale
			}
			spec := applyRoomPatch(obj.Spec, patch)
			if apiequality.Semantic.DeepEqual(normalizeRoom(obj.Spec), spec) {
				return nil, nil
			}
			if ownedElsewhere(obj.ManagedFields, exemptPausing(obj.Spec, spec, changedPaths(normalizeRoom(obj.Spec), spec))) {
				return nil, settings.ErrManagedElsewhere
			}
			obj.Spec = spec
			switch err := s.update(ctx, obj); {
			case apierrors.IsConflict(err), apierrors.IsNotFound(err):
				continue // read again: the generation decides whether this is still the change the person saw
			case err != nil:
				return nil, err
			}
			return writtenOf(KindRoom, obj), nil
		}
		return nil, fmt.Errorf("%w: the room object kept changing", settings.ErrStale)
	})
}

func normalizeRoom(spec v1alpha1.MatrixRoomSpec) v1alpha1.MatrixRoomSpec {
	if len(spec.AgentAliases) == 0 {
		spec.AgentAliases = nil
	}
	return spec
}

// ---- rules ----

func (s *Store) listRules(ctx context.Context) ([]v1alpha1.MatrixAccessRule, error) {
	var list v1alpha1.MatrixAccessRuleList
	if err := s.api.List(ctx, &list, client.InNamespace(s.o.Namespace)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// ruleByNumber finds the object that holds the rule with this number; nil when there is none.
func (s *Store) ruleByNumber(ctx context.Context, number int64) (*v1alpha1.MatrixAccessRule, error) {
	uid, ok, err := store.RuleObjectUID(ctx, s.o.Pool, number)
	if err != nil {
		return nil, fmt.Errorf("%w: rule number: %w", settings.ErrUnavailable, err)
	}
	if !ok {
		return nil, nil
	}
	rules, err := s.listRules(ctx)
	if err != nil {
		return nil, err
	}
	for i := range rules {
		if string(rules[i].UID) == uid {
			return &rules[i], nil
		}
	}
	return nil, nil
}

// AddRule stores a rule, with its value trimmed as policy.ValidateRule does, and returns it with
// its number. ErrRuleExists says that an object with the same list, kind and value exists,
// whatever its name.
func (s *Store) AddRule(ctx context.Context, r store.AccessRule) (store.AccessRule, error) {
	clean, err := policy.ValidateRule(r.List, r.Kind, r.Value)
	if err != nil {
		return store.AccessRule{}, fmt.Errorf("access rule: %w", err)
	}
	list, _ := policyFromStore(clean.List)
	kind, _ := kindFromStore(clean.Kind)
	var obj *v1alpha1.MatrixAccessRule
	err = s.write(ctx, func(ctx context.Context) (*written, error) {
		nameTaken := false
		for range maxAttempts {
			rules, err := s.listRules(ctx)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(rules, func(have v1alpha1.MatrixAccessRule) bool {
				return have.Spec.List == list && have.Spec.Kind == kind && have.Spec.Value == clean.Value
			}) {
				return nil, settings.ErrRuleExists
			}
			s.hook()
			meta := metav1.ObjectMeta{Name: v1alpha1.RuleName(list, kind, clean.Value)}
			if nameTaken {
				// The name belongs to an object of another rule: the contract allows other names.
				meta = metav1.ObjectMeta{GenerateName: meta.Name + "-"}
			}
			o := &v1alpha1.MatrixAccessRule{ObjectMeta: meta,
				Spec: v1alpha1.MatrixAccessRuleSpec{List: list, Kind: kind, Value: clean.Value, Note: deref(r.Note), Preamble: deref(r.Preamble)}}
			switch err := s.create(ctx, o); {
			case apierrors.IsAlreadyExists(err):
				nameTaken = true // another process may have made this very rule: the next round tells
				continue
			case err != nil:
				return nil, err
			}
			obj = o
			return writtenOf(KindRule, o), nil
		}
		return nil, errors.New("kube settings: no free name for the rule object")
	})
	if err != nil {
		return store.AccessRule{}, err
	}
	// The rule is stored and counts. Without its number (the database is away) the caller still gets
	// the rule, with 0; the snapshot gives it its number when the database is back.
	numCtx, cancel := context.WithTimeout(ctx, s.o.CallTimeout)
	defer cancel()
	n, err := store.RuleNumber(numCtx, s.o.Pool, string(obj.UID))
	if err != nil {
		n = 0
		s.log.Warn("rule stored without a number", slog.String("error_kind", errReason(err)))
	}
	out := store.AccessRule{ID: n, List: clean.List, Kind: clean.Kind, Value: clean.Value, CreatedAt: obj.CreationTimestamp.Time}
	if obj.Spec.Note != "" {
		out.Note = ptrOf(obj.Spec.Note)
	}
	if obj.Spec.Preamble != "" {
		out.Preamble = ptrOf(obj.Spec.Preamble)
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func ptrOf[T any](v T) *T { return &v }

// DeleteRule removes the object that holds the rule with this number, and says whether there was
// one. An object that git applied is not deleted: the next deploy would bring it back.
func (s *Store) DeleteRule(ctx context.Context, id int64) (bool, error) {
	found := false
	err := s.write(ctx, func(ctx context.Context) (*written, error) {
		for range maxAttempts {
			obj, err := s.ruleByNumber(ctx, id)
			if err != nil || obj == nil {
				return nil, err
			}
			s.hook()
			if appliedElsewhere(obj.ManagedFields) {
				return nil, settings.ErrManagedElsewhere
			}
			uid := obj.UID
			switch err := s.api.Delete(ctx, obj, client.Preconditions{UID: &uid}); {
			case apierrors.IsNotFound(err):
				return nil, nil
			case apierrors.IsConflict(err):
				continue
			case err != nil:
				return nil, err
			}
			found = true
			return &written{ref: ObjectRef{Kind: KindRule, Name: obj.Name, UID: obj.UID}, deleted: true}, nil
		}
		return nil, fmt.Errorf("%w: the rule object kept changing", settings.ErrStale)
	})
	return found && err == nil, err
}

// SetRulePreamble sets the preamble of the rule with this number, nil removes it, and says whether
// the rule exists.
func (s *Store) SetRulePreamble(ctx context.Context, id int64, preamble *string) (bool, error) {
	found := false
	err := s.write(ctx, func(ctx context.Context) (*written, error) {
		for range maxAttempts {
			obj, err := s.ruleByNumber(ctx, id)
			if err != nil || obj == nil {
				return nil, err
			}
			found = true
			s.hook()
			updated := obj.Spec
			updated.Preamble = deref(preamble)
			if updated == obj.Spec {
				return nil, nil
			}
			if ownedElsewhere(obj.ManagedFields, changedPaths(obj.Spec, updated)) {
				return nil, settings.ErrManagedElsewhere
			}
			obj.Spec = updated
			switch err := s.update(ctx, obj); {
			case apierrors.IsConflict(err):
				continue
			case apierrors.IsNotFound(err):
				found = false
				return nil, nil
			case err != nil:
				return nil, err
			}
			return writtenOf(KindRule, obj), nil
		}
		return nil, fmt.Errorf("%w: the rule object kept changing", settings.ErrStale)
	})
	return found && err == nil, err
}

// ---- the connector ----

// editConnector changes the spec of the instance's MatrixConnector, which it makes when it is missing.
func (s *Store) editConnector(ctx context.Context, edit func(*v1alpha1.MatrixConnectorSpec) error) error {
	return s.write(ctx, func(ctx context.Context) (*written, error) {
		for range maxAttempts {
			obj := &v1alpha1.MatrixConnector{}
			err := s.api.Get(ctx, client.ObjectKey{Namespace: s.o.Namespace, Name: s.o.Instance}, obj)
			missing := apierrors.IsNotFound(err)
			if err != nil && !missing {
				return nil, err
			}
			s.hook()
			if missing {
				obj = &v1alpha1.MatrixConnector{ObjectMeta: metav1.ObjectMeta{Name: s.o.Instance}}
			}
			updated := *obj.Spec.DeepCopy()
			if err := edit(&updated); err != nil {
				return nil, err
			}
			if apiequality.Semantic.DeepEqual(obj.Spec, updated) {
				return nil, nil
			}
			if !missing && ownedElsewhere(obj.ManagedFields, changedPaths(obj.Spec, updated)) {
				return nil, settings.ErrManagedElsewhere
			}
			obj.Spec = updated
			if missing {
				if err := s.create(ctx, obj); apierrors.IsAlreadyExists(err) {
					continue
				} else if err != nil {
					return nil, err
				}
				return writtenOf(KindConnector, obj), nil
			}
			switch err := s.update(ctx, obj); {
			case apierrors.IsConflict(err), apierrors.IsNotFound(err):
				continue
			case err != nil:
				return nil, err
			}
			return writtenOf(KindConnector, obj), nil
		}
		return nil, fmt.Errorf("%w: the connector object kept changing", settings.ErrStale)
	})
}

// PatchConnector changes the default agent and the preamble of the instance's MatrixConnector.
func (s *Store) PatchConnector(ctx context.Context, p settings.ConnectorPatch) error {
	return s.editConnector(ctx, func(spec *v1alpha1.MatrixConnectorSpec) error {
		if p.DefaultAgent.Set {
			spec.DefaultAgent = agentPtr(p.DefaultAgent.Value)
		}
		if p.Preamble.Set {
			spec.Preamble = p.Preamble.Value
		}
		return nil
	})
}

// SetAgentRight allows or forbids the agent (namespace/name) to ask for rooms.
func (s *Store) SetAgentRight(ctx context.Context, agent string, may bool) error {
	ref := refOf(agent)
	if ref == unusableRef {
		return errors.New("kube settings: the agent is not namespace/name")
	}
	return s.editConnector(ctx, func(spec *v1alpha1.MatrixConnectorSpec) error {
		i := slices.IndexFunc(spec.Agents, func(a v1alpha1.AgentSpec) bool { return a.AgentRef == ref })
		if i < 0 {
			spec.Agents = append(spec.Agents, v1alpha1.AgentSpec{AgentRef: ref, MayRequestRooms: may})
		} else {
			spec.Agents[i].MayRequestRooms = may
		}
		return nil
	})
}
