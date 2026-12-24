package kube

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

// fieldManager is the manager of every write of this store, always the operation Update.
const fieldManager = "any-agents-matrix-connector"

// A declarative manager (helm, with the operation Apply) owns the fields that it applied: the
// objects say so in metadata.managedFields. A person who changes such a field here would see the
// change undone by the next deploy, so the store refuses it and says that the value is set in git.

// appliedElsewhere says whether a manager other than this store has applied the object: an object
// that git made is not deleted here, the next deploy would bring it back.
func appliedElsewhere(managed []metav1.ManagedFieldsEntry) bool {
	for _, e := range managed {
		if e.Operation == metav1.ManagedFieldsOperationApply && e.Manager != fieldManager && e.Subresource == "" {
			return true
		}
	}
	return false
}

// ownedElsewhere says whether one of the paths is owned by a manager other than this store that
// applied the object. Fields that cannot be read count as owned.
func ownedElsewhere(managed []metav1.ManagedFieldsEntry, changed []fieldpath.Path) bool {
	if len(changed) == 0 {
		return false
	}
	for _, e := range managed {
		if e.Operation != metav1.ManagedFieldsOperationApply || e.Manager == fieldManager || e.Subresource != "" || e.FieldsV1 == nil {
			continue
		}
		var owned fieldpath.Set
		if err := owned.FromJSON(e.FieldsV1.GetRawReader()); err != nil {
			return true
		}
		if slices.ContainsFunc(changed, owned.Has) {
			return true
		}
	}
	return false
}

// changedPaths lists the fields of a spec that differ between two versions: each field that was
// added, removed or changed with the fields below it, and in a map of one field an atomic list as
// one field. The items of spec.agents are told apart by namespace and name, as the CRD says, so a
// changed order is no change.
func changedPaths(oldSpec, newSpec any) []fieldpath.Path {
	a, b := toMap(oldSpec), toMap(newSpec)
	var out []fieldpath.Path
	diff(fieldpath.MakePathOrDie("spec"), a, b, true, true, func(p fieldpath.Path) { out = append(out, p) })
	return out
}

func toMap(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func child(p fieldpath.Path, name string) fieldpath.Path {
	return append(slices.Clone(p), fieldpath.PathElement{FieldName: &name})
}

func keyed(p fieldpath.Path, item map[string]any) fieldpath.Path {
	key := fieldpath.KeyByFields("name", item["name"], "namespace", item["namespace"])
	return append(slices.Clone(p), fieldpath.PathElement{Key: key})
}

// isAgents says that p is spec.agents, the one list that has keyed items.
func isAgents(p fieldpath.Path) bool {
	return len(p) == 2 && p[1].FieldName != nil && *p[1].FieldName == "agents"
}

func diff(p fieldpath.Path, a, b any, hasA, hasB bool, add func(fieldpath.Path)) {
	am, aMap := a.(map[string]any)
	bm, bMap := b.(map[string]any)
	switch {
	case hasA && hasB && aMap && bMap:
		for _, k := range slices.Sorted(maps.Keys(union(am, bm))) {
			av, aok := am[k]
			bv, bok := bm[k]
			diff(child(p, k), av, bv, aok, bok, add)
		}
		return
	case hasA && hasB && isAgents(p):
		al, bl := asItems(a), asItems(b)
		keys := map[string]map[string]any{}
		for _, it := range slices.Concat(al, bl) {
			keys[itemKey(it)] = it
		}
		index := func(l []map[string]any) map[string]map[string]any {
			m := map[string]map[string]any{}
			for _, it := range l {
				m[itemKey(it)] = it
			}
			return m
		}
		ai, bi := index(al), index(bl)
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			av, aok := ai[k]
			bv, bok := bi[k]
			diff(keyed(p, keys[k]), anyOf(av, aok), anyOf(bv, bok), aok, bok, add)
		}
		return
	}
	if hasA == hasB && reflect.DeepEqual(a, b) {
		return
	}
	add(p)
	below(p, a, hasA, add)
	below(p, b, hasB, add)
}

func anyOf(m map[string]any, ok bool) any {
	if !ok {
		return nil
	}
	return m
}

func union(a, b map[string]any) map[string]any {
	out := maps.Clone(a)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, b)
	return out
}

func asItems(v any) []map[string]any {
	var out []map[string]any
	l, _ := v.([]any)
	for _, it := range l {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func itemKey(it map[string]any) string {
	ns, _ := it["namespace"].(string)
	name, _ := it["name"].(string)
	return ns + "/" + name
}

// below adds every field under p of a value that was added or removed.
func below(p fieldpath.Path, v any, has bool, add func(fieldpath.Path)) {
	if !has {
		return
	}
	switch x := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(x)) {
			add(child(p, k))
			below(child(p, k), x[k], true, add)
		}
	case []any:
		if !isAgents(p) {
			return
		}
		for _, it := range asItems(x) {
			add(keyed(p, it))
			below(keyed(p, it), it, true, add)
		}
	}
}
