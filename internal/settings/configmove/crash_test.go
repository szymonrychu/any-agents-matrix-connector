//go:build crashtest

package configmove_test

import (
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

type cut struct{}

// cutAt runs f and ends it with a panic at the named crash point, as a kill would, and says
// whether the point was reached.
func cutAt(t *testing.T, point string, f func() error) (reached bool) {
	t.Helper()
	restore := crash.Set(func(name string) {
		if name == point {
			panic(cut{})
		}
	})
	defer restore()
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(cut); !ok {
				panic(r)
			}
			reached = true
		}
	}()
	_ = f()
	return false
}

func TestMigrate_StoppedAfterEachStepAndRunAgain(t *testing.T) {
	for _, point := range configmove.CrashPoints {
		t.Run(point, func(t *testing.T) {
			e := newEnv(t)
			s := e.seed()
			e.chart()
			stopped := cutAt(t, point, func() error { return configmove.Migrate(t.Context(), e.opts(), configmove.Mode{}) })
			if !stopped {
				t.Fatalf("the point %s was never reached", point)
			}
			if e.mark() != nil {
				t.Fatal("the mark is set after a stop before the end")
			}
			switch point {
			case "after-deny-rules":
				// The deny rules come first: a stop never leaves allow without the deny that goes with it.
				var list v1alpha1.MatrixAccessRuleList
				if err := e.c.Client.List(t.Context(), &list, client.InNamespace(e.c.Namespace)); err != nil {
					t.Fatal(err)
				}
				for _, o := range list.Items {
					if o.Spec.List != v1alpha1.PolicyDeny {
						t.Errorf("an allow rule exists after the stop that follows the deny rules")
					}
				}
				if len(list.Items) != 2 {
					t.Errorf("%d deny rules after the stop, want 2", len(list.Items))
				}
			}
			e.mustMigrate(configmove.Mode{})
			if rules, rooms := e.count(); rules != 5 || rooms != 3 {
				t.Errorf("objects: %d rules, %d rooms, want 5 and 3", rules, rooms)
			}
			for _, r := range []store.AccessRule{s.allowUser, s.allowRoom, s.denyName, s.denyUser, s.allowFB} {
				got, err := store.RuleNumber(t.Context(), e.pool, string(e.getRule(ruleName(r)).UID))
				if err != nil || got != r.ID {
					t.Errorf("rule %d got number %d, %v", r.ID, got, err)
				}
			}
			if n := scalar[int](t, e.pool, "SELECT count(*) FROM access_rule_ids"); n != 5 {
				t.Errorf("%d numbers stored, want 5", n)
			}
			if e.mark() == nil {
				t.Error("no mark after the second run")
			}
			assertSameSnapshot(t, e)
		})
	}
}
