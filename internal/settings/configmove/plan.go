package configmove

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

type ruleWant struct {
	row  store.AccessRule
	obj  *v1alpha1.MatrixAccessRule
	uid  string // of the object that holds the rule, once there is one
	item item
}

type roomWant struct {
	obj  *v1alpha1.MatrixRoom
	item item
}

type plan struct {
	rules []*ruleWant
	rooms []*roomWant
}

func (p *plan) items() []item {
	var out []item
	for _, r := range p.rules {
		out = append(out, r.item)
	}
	for _, r := range p.rooms {
		out = append(out, r.item)
	}
	return out
}

var specFields = map[string]string{"agent": "spec.agentRef", "trigger": "spec.trigger", "list": "spec.list", "kind": "spec.kind"}

func specField(err error) string {
	name, _, _ := strings.Cut(err.Error(), ":")
	if f, ok := specFields[name]; ok {
		return f
	}
	return "spec"
}

func annotated(o client.Object) {
	o.SetAnnotations(map[string]string{v1alpha1.Group + "/changed-from": "migration"})
}

// planObjects compares what the tables hold with the objects that exist, and decides what is to be
// made. Nothing is written.
func planObjects(ctx context.Context, c client.Client, o Options, src source, nums numbers) (*plan, error) {
	var rules v1alpha1.MatrixAccessRuleList
	var rooms v1alpha1.MatrixRoomList
	if err := c.List(ctx, &rules, client.InNamespace(o.Namespace)); err != nil {
		return nil, err
	}
	if err := c.List(ctx, &rooms, client.InNamespace(o.Namespace)); err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, r := range rules.Items {
		live[string(r.UID)] = true
	}
	p := &plan{}
	for _, row := range src.rules {
		w := &ruleWant{row: row}
		w.item = item{kind: kube.KindRule}
		spec, err := kube.RuleSpecOf(row)
		if err != nil {
			w.item.name, w.item.action, w.item.fields = "rule-"+strconv.FormatInt(row.ID, 10), "refused", []string{specField(err)}
			p.rules = append(p.rules, w)
			continue
		}
		w.item.name = v1alpha1.RuleName(spec.List, spec.Kind, spec.Value)
		w.obj = &v1alpha1.MatrixAccessRule{ObjectMeta: metav1.ObjectMeta{Name: w.item.name, Namespace: o.Namespace}, Spec: spec}
		annotated(w.obj)
		var match []*v1alpha1.MatrixAccessRule
		for i := range rules.Items {
			r := &rules.Items[i]
			if r.Spec.List == spec.List && r.Spec.Kind == spec.Kind && r.Spec.Value == spec.Value {
				match = append(match, r)
			}
		}
		switch {
		case len(match) > 1:
			w.item.action, w.item.fields = "different", []string{"duplicate"}
		case len(match) == 1:
			m := match[0]
			w.uid, w.item.name = string(m.UID), m.Name
			w.item.action = "same"
			if m.Spec.Note != spec.Note {
				w.item.fields = append(w.item.fields, "spec.note")
			}
			if m.Spec.Preamble != spec.Preamble {
				w.item.fields = append(w.item.fields, "spec.preamble")
			}
			if n, ok := nums.byUID[w.uid]; ok && n != row.ID {
				w.item.fields = append(w.item.fields, "number")
			}
		default:
			w.item.action = "create"
			w.item.values = []string{"value=" + spec.Value}
		}
		if holder, taken := nums.byID[row.ID]; taken && holder != w.uid && live[holder] {
			w.item.fields = append(w.item.fields, "number")
		}
		if len(w.item.fields) > 0 {
			w.item.action = "different"
		}
		p.rules = append(p.rules, w)
	}
	for _, row := range src.rooms {
		w := &roomWant{item: item{kind: kube.KindRoom, name: v1alpha1.RoomName(row.RoomID)}}
		spec, err := kube.RoomSpecOf(row)
		if err != nil {
			w.item.action, w.item.fields = "refused", []string{specField(err)}
			p.rooms = append(p.rooms, w)
			continue
		}
		w.obj = &v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: w.item.name, Namespace: o.Namespace}, Spec: spec}
		annotated(w.obj)
		var match []*v1alpha1.MatrixRoom
		for i := range rooms.Items {
			if rooms.Items[i].Spec.RoomID == row.RoomID {
				match = append(match, &rooms.Items[i])
			}
		}
		switch {
		case len(match) > 1:
			w.item.action, w.item.fields = "different", []string{"duplicate"}
		case len(match) == 1:
			w.item.name = match[0].Name
			w.item.action, w.item.fields = "same", roomDiff(match[0].Spec, spec)
			if len(w.item.fields) > 0 {
				w.item.action = "different"
			}
		default:
			w.item.action = "create"
			w.item.values = []string{"roomID=" + row.RoomID}
		}
		p.rooms = append(p.rooms, w)
	}
	return p, nil
}

// roomDiff lists the fields that the tables know and that differ.
func roomDiff(have, want v1alpha1.MatrixRoomSpec) []string {
	var out []string
	add := func(diff bool, f string) {
		if diff {
			out = append(out, "spec."+f)
		}
	}
	add(!sameRef(have.AgentRef, want.AgentRef), "agentRef")
	add(have.Trigger != want.Trigger, "trigger")
	add(have.Paused != want.Paused, "paused")
	add(have.AgentsMayInitiate != want.AgentsMayInitiate, "agentsMayInitiate")
	add(have.AgentsMaySendFiles != want.AgentsMaySendFiles, "agentsMaySendFiles")
	add(have.AnonymizeNames != want.AnonymizeNames, "anonymizeNames")
	add(!slices.Equal(have.AgentAliases, want.AgentAliases) && (len(have.AgentAliases) > 0 || len(want.AgentAliases) > 0), "agentAliases")
	return out
}

func sameRef(a, b *v1alpha1.AgentRef) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// refusals names the fields that the API server refused, never the values.
func refusals(err error) ([]string, bool) {
	var st apierrors.APIStatus
	if !errors.As(err, &st) || (!apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err)) {
		return nil, false
	}
	var out []string
	if d := st.Status().Details; d != nil {
		for _, c := range d.Causes {
			out = append(out, cmp.Or(c.Field, "spec"))
		}
	}
	if len(out) == 0 {
		out = []string{"spec"}
	}
	return out, true
}

// validate sends every object that is to be made with dryRun=All, so that the real validation
// decides, and turns a refusal into the item.
func validate(ctx context.Context, c client.Client, p *plan) error {
	try := func(it *item, obj client.Object) error {
		if it.action != "create" {
			return nil
		}
		err := c.Create(ctx, obj.DeepCopyObject().(client.Object), client.DryRunAll, client.FieldOwner(kube.FieldManager))
		if f, ok := refusals(err); ok {
			it.action, it.fields = "refused", f
			return nil
		}
		return err
	}
	for _, r := range p.rules {
		if r.obj != nil {
			if err := try(&r.item, r.obj); err != nil {
				return err
			}
		}
	}
	for _, r := range p.rooms {
		if r.obj != nil {
			if err := try(&r.item, r.obj); err != nil {
				return err
			}
		}
	}
	return nil
}
