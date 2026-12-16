package configmove

import (
	"context"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
)

// connWant is what the tables put into the MatrixConnector object, which belongs to the chart.
type connWant struct {
	agent    *v1alpha1.AgentRef
	preamble string
	rights   []v1alpha1.AgentRef // the agents that may ask for rooms; the others are the default
	refused  []string
}

func connectorWant(src source) connWant {
	var w connWant
	if a := src.settings.DefaultAgent; a != nil && *a != "" {
		ref, err := kube.AgentRefOf(*a)
		if err != nil {
			w.refused = append(w.refused, "spec.defaultAgent")
		}
		w.agent = ref
	}
	if p := src.settings.Preamble; p != nil {
		w.preamble = *p
	}
	for agent, may := range src.rights {
		if !may {
			continue
		}
		ref, err := kube.AgentRefOf(agent)
		if err != nil {
			w.refused = append(w.refused, "spec.agents")
			continue
		}
		w.rights = append(w.rights, *ref)
	}
	slices.SortFunc(w.rights, func(a, b v1alpha1.AgentRef) int {
		return compareStr(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return w
}

func compareStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (w connWant) empty() bool {
	return w.agent == nil && w.preamble == "" && len(w.rights) == 0 && len(w.refused) == 0
}

// merge puts the wanted values into the object. A value that is set otherwise, or a field that git
// owns, is a difference: nothing is overwritten.
func merge(obj *v1alpha1.MatrixConnector, w connWant) (v1alpha1.MatrixConnectorSpec, item) {
	it := item{kind: kube.KindConnector, name: obj.Name, action: "same"}
	spec := *obj.Spec.DeepCopy()
	var differs []string
	if w.agent != nil {
		switch {
		case spec.DefaultAgent == nil:
			spec.DefaultAgent = w.agent
			it.fields = append(it.fields, "spec.defaultAgent")
		case *spec.DefaultAgent != *w.agent:
			differs = append(differs, "spec.defaultAgent")
		}
	}
	if w.preamble != "" {
		switch {
		case spec.Preamble == "":
			spec.Preamble = w.preamble
			it.fields = append(it.fields, "spec.preamble")
		case spec.Preamble != w.preamble:
			differs = append(differs, "spec.preamble")
		}
	}
	for _, r := range w.rights {
		i := slices.IndexFunc(spec.Agents, func(a v1alpha1.AgentSpec) bool { return a.AgentRef == r })
		switch {
		case i < 0:
			spec.Agents = append(spec.Agents, v1alpha1.AgentSpec{AgentRef: r, MayRequestRooms: true})
			it.fields = append(it.fields, "spec.agents")
		case !spec.Agents[i].MayRequestRooms:
			spec.Agents[i].MayRequestRooms = true
			it.fields = append(it.fields, "spec.agents")
		}
	}
	if kube.OwnedElsewhere(obj.ManagedFields, kube.ChangedPaths(obj.Spec, spec)) {
		differs = append(differs, it.fields...)
	}
	switch {
	case len(w.refused) > 0:
		it.action, it.fields = "refused", w.refused
	case len(differs) > 0:
		it.action, it.fields = "different", differs
	case len(it.fields) > 0:
		it.action = "create"
		it.note = "added to the object"
	}
	return spec, it
}

func (o Options) connectorKey() client.ObjectKey {
	return client.ObjectKey{Namespace: o.Namespace, Name: o.Instance}
}

// waitConnector waits for the object that the chart makes.
func waitConnector(ctx context.Context, c client.Client, o Options) (*v1alpha1.MatrixConnector, error) {
	deadline := time.Now().Add(o.ConnectorWait)
	for {
		var obj v1alpha1.MatrixConnector
		err := c.Get(ctx, o.connectorKey(), &obj)
		if err == nil {
			return &obj, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the MatrixConnector object %s did not appear within %v: the chart makes it", o.Instance, o.ConnectorWait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(o.ConnectorPoll):
		}
	}
}

// writeConnector adds the wanted values to the object of the chart.
func writeConnector(ctx context.Context, c client.Client, o Options, w connWant) (item, error) {
	for range 5 {
		obj, err := waitConnector(ctx, c, o)
		if err != nil {
			return item{}, err
		}
		spec, it := merge(obj, w)
		if it.stops() || it.action == "same" {
			return it, nil
		}
		obj.Spec = spec
		obj.SetManagedFields(nil)
		ann := obj.GetAnnotations()
		if ann == nil {
			ann = map[string]string{}
		}
		ann[v1alpha1.Group+"/changed-from"] = "migration"
		obj.SetAnnotations(ann)
		switch err := c.Update(ctx, obj, client.FieldOwner(kube.FieldManager)); {
		case apierrors.IsConflict(err):
			continue
		case err != nil:
			if f, ok := refusals(err); ok {
				return item{kind: kube.KindConnector, name: o.Instance, action: "refused", fields: f}, nil
			}
			return item{}, err
		}
		return it, nil
	}
	return item{}, fmt.Errorf("the MatrixConnector object kept changing")
}

// dryConnector says what the move would do with the object, and sends the change with dryRun=All.
func dryConnector(ctx context.Context, c client.Client, o Options, w connWant) (item, error) {
	var obj v1alpha1.MatrixConnector
	err := c.Get(ctx, o.connectorKey(), &obj)
	if apierrors.IsNotFound(err) {
		spec, it := merge(&v1alpha1.MatrixConnector{ObjectMeta: metav1.ObjectMeta{Name: o.Instance}}, w)
		made := &v1alpha1.MatrixConnector{ObjectMeta: metav1.ObjectMeta{Name: o.Instance, Namespace: o.Namespace}, Spec: spec}
		if f, ok := refusals(c.Create(ctx, made, client.DryRunAll, client.FieldOwner(kube.FieldManager))); ok {
			return item{kind: kube.KindConnector, name: o.Instance, action: "refused", fields: f}, nil
		}
		it.action, it.note = "create", "the chart makes the object, the move waits for it"
		return it, nil
	}
	if err != nil {
		return item{}, err
	}
	spec, it := merge(&obj, w)
	if it.action == "create" {
		obj.Spec = spec
		if f, ok := refusals(c.Update(ctx, &obj, client.DryRunAll, client.FieldOwner(kube.FieldManager))); ok {
			it.action, it.fields = "refused", f
		}
	}
	return it, nil
}
