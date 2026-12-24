package kube

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestRead_ObjectsBecomeTheSnapshot(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.create(t, &v1alpha1.MatrixConnector{ObjectMeta: objMeta(instance, "", 0, 0), Spec: v1alpha1.MatrixConnectorSpec{
		DefaultAgent: &v1alpha1.AgentRef{Namespace: "kagent", Name: "chat"}, DefaultPolicy: v1alpha1.PolicyAllow}})
	room := roomObject("room-a", "!a:example.com")
	room.Spec.Paused = true
	r.create(t, room)
	r.create(t, ruleObject("rule-a", v1alpha1.PolicyAllow, v1alpha1.RuleKindRoom, "!a:example.com"))
	eventually(t, "the objects in the snapshot", func() bool { return len(r.snap(t).Rules()) == 1 })
	snap := r.snap(t)
	if c := snap.Connector(); c.DefaultAgent != "kagent/chat" || c.DefaultPolicy != "allow" {
		t.Errorf("connector = %+v", c)
	}
	if !snap.Room("!a:example.com").Paused {
		t.Error("the room is not paused")
	}
	var got v1alpha1.MatrixRoom
	if err := r.c.Client.Get(t.Context(), client.ObjectKey{Namespace: r.c.Namespace, Name: "room-a"}, &got); err != nil {
		t.Fatal(err)
	}
	if want := string(got.UID) + "-1"; snap.RoomVersion("!a:example.com") != want {
		t.Errorf("version = %q, want %q", snap.RoomVersion("!a:example.com"), want)
	}
	if rules := snap.Rules(); rules[0].ID < 1 || rules[0].List != "allow" || rules[0].Kind != "room" {
		t.Errorf("rules = %+v", rules)
	}
	if g := r.Generations()[ObjectRef{KindRoom, "room-a", got.UID}]; g != 1 {
		t.Errorf("generations = %v", r.Generations())
	}
}

// Nothing is ever read from the database or another namespace: the objects of another namespace
// do not count.
func TestRead_OtherNamespacesDoNotCount(t *testing.T) {
	c := newRig(t, rigOptions{})
	other := newRig(t, rigOptions{})
	other.create(t, ruleObject("rule-b", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com"))
	c.create(t, ruleObject("rule-a", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com"))
	eventually(t, "the own rule", func() bool { return len(c.snap(t).Rules()) == 1 })
	time.Sleep(300 * time.Millisecond)
	if rules := c.snap(t).Rules(); len(rules) != 1 || rules[0].Value != "@a:example.com" {
		t.Errorf("rules = %+v", rules)
	}
}

func TestRead_ChangesAreOneNewSnapshotAndTheCallbackSaysSo(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, rigOptions{mod: func(o *Options) { o.OnSnapshot = func() { calls.Add(1) } }})
	first := r.snap(t)
	before := calls.Load()
	r.create(t, roomObject("room-a", "!a:example.com"))
	eventually(t, "the room", func() bool { return r.snap(t).RoomVersion("!a:example.com") != "0" })
	if r.snap(t) == first || calls.Load() <= before {
		t.Error("no new snapshot, or no call")
	}
	if first.RoomVersion("!a:example.com") != "0" {
		t.Error("the old snapshot changed")
	}
}

// A burst of changes is read in a few builds, not one per object.
func TestRead_ABurstIsCoalesced(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, rigOptions{mod: func(o *Options) { o.OnSnapshot = func() { calls.Add(1) } }})
	before := calls.Load()
	const n = 30
	for i := range n {
		r.create(t, ruleObject("rule-"+string(rune('a'+i%26))+string(rune('a'+i/26)), v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@u"+string(rune('a'+i%26))+string(rune('a'+i/26))+":example.com"))
	}
	eventually(t, "all rules", func() bool { return len(r.snap(t).Rules()) == n })
	if got := calls.Load() - before; got >= n/2 {
		t.Errorf("%d builds for %d changes", got, n)
	}
}

func TestRead_StatusUpdatesAreNotRebuilt(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, rigOptions{mod: func(o *Options) { o.OnSnapshot = func() { calls.Add(1) } }})
	room := roomObject("room-a", "!a:example.com")
	r.create(t, room)
	eventually(t, "the room", func() bool { return r.snap(t).RoomVersion("!a:example.com") != "0" })
	time.Sleep(300 * time.Millisecond)
	before := calls.Load()
	room.Status.PageURL = "https://example.com/matrix/rooms/a"
	if err := r.c.Client.Status().Update(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if got := calls.Load(); got != before {
		t.Errorf("%d builds after a status update", got-before)
	}
	if want := string(room.UID) + "-1"; r.snap(t).RoomVersion("!a:example.com") != want {
		t.Errorf("version = %q: a status update must not change it", r.snap(t).RoomVersion("!a:example.com"))
	}
}

func TestRead_ADeletedRuleIsGoneAndACreatedAgainOneGetsANewNumber(t *testing.T) {
	r := newRig(t, rigOptions{})
	rule := ruleObject("rule-a", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com")
	r.create(t, rule)
	eventually(t, "the rule", func() bool { return len(r.snap(t).Rules()) == 1 })
	first := r.snap(t).Rules()[0].ID
	if err := r.c.Client.Delete(t.Context(), rule); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the rule gone", func() bool { return len(r.snap(t).Rules()) == 0 })
	again := ruleObject("rule-a", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com")
	r.create(t, again)
	eventually(t, "the rule again", func() bool { return len(r.snap(t).Rules()) == 1 })
	if second := r.snap(t).Rules()[0].ID; second <= first {
		t.Errorf("number %d after %d: a rule created again needs a new one", second, first)
	}
}

func TestRead_TwoProcessesGiveOneNumberToARule(t *testing.T) {
	c := newRig(t, rigOptions{})
	c.create(t, ruleObject("rule-a", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com"))
	c.create(t, ruleObject("rule-b", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com"))
	eventually(t, "the rules", func() bool { return len(c.snap(t).Rules()) == 2 })
	second := newRig(t, rigOptions{cluster: c.c, db: c.db.DB})
	eventually(t, "the rules of the second process", func() bool { return len(second.snap(t).Rules()) == 2 })
	for i, rule := range c.snap(t).Rules() {
		if got := second.snap(t).Rules()[i]; got.ID != rule.ID || got.Value != rule.Value {
			t.Errorf("rule %d: %+v and %+v", i, rule, got)
		}
	}
}

func TestRead_FindingsAndGenerationsComeFromTheBuild(t *testing.T) {
	r := newRig(t, rigOptions{})
	old := roomObject("room-old", "!a:example.com")
	r.create(t, old)
	time.Sleep(1100 * time.Millisecond) // creation times have a resolution of one second
	dup := roomObject("room-new", "!a:example.com")
	r.create(t, dup)
	r.create(t, &v1alpha1.MatrixConnector{ObjectMeta: objMeta("not-this-one", "", 0, 0)})
	eventually(t, "the findings", func() bool { return len(r.Findings()) == 2 })
	want := map[ObjectRef]string{
		{KindRoom, "room-new", dup.UID}:                v1alpha1.ReasonDuplicate,
		{KindConnector, "not-this-one", types.UID("")}: v1alpha1.ReasonNotUsed,
	}
	for _, f := range r.Findings() {
		reason, ok := want[ObjectRef{f.Object.Kind, f.Object.Name, types.UID("")}]
		if f.Object.Kind == KindRoom {
			reason, ok = want[ObjectRef{f.Object.Kind, f.Object.Name, dup.UID}]
		}
		if !ok || reason != f.Reason {
			t.Errorf("finding %+v", f)
		}
	}
	if v := r.snap(t).RoomVersion("!a:example.com"); v != string(old.UID)+"-1" {
		t.Errorf("version = %q, want the older object's", v)
	}
	if len(r.Generations()) != 3 {
		t.Errorf("generations = %v", r.Generations())
	}
}

func TestRead_UnavailableUntilTheFirstBuildThenTheLastGoodSnapshotAlways(t *testing.T) {
	c := newRig(t, rigOptions{notReady: true, linkDown: true})
	if _, err := c.Current(t.Context()); !errors.Is(err, settings.ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := c.Current(t.Context()); !errors.Is(err, settings.ErrUnavailable) {
		t.Fatalf("error with the API server away = %v, want ErrUnavailable", err)
	}
	c.link.restore()
	c.ready(t)
	c.create(t, ruleObject("rule-a", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@a:example.com"))
	eventually(t, "the rule", func() bool { return len(c.snap(t).Rules()) == 1 })

	c.link.cut()
	if err := c.c.Client.Create(t.Context(), withNS(ruleObject("rule-b", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com"), c.c.Namespace)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	snap, err := c.Current(t.Context())
	if err != nil || len(snap.Rules()) != 1 {
		t.Fatalf("with the API server away: %v, %v", snap, err)
	}
	c.link.restore()
	eventually(t, "the change made while the link was down", func() bool { return len(c.snap(t).Rules()) == 2 })
}

// A rule number only names a rule: with the database away a new deny rule counts at once, a
// deleted allow rule stops counting, and the number comes when the database is back.
func TestRead_DatabaseAwayNeverDecidesAboutAccess(t *testing.T) {
	r := newRig(t, rigOptions{})
	allow := ruleObject("rule-allow", v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com")
	r.create(t, allow)
	r.create(t, ruleObject("rule-keep", v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@k:example.com"))
	eventually(t, "the rules", func() bool { return len(r.snap(t).Rules()) == 2 })
	numbered := r.snap(t).Rules()

	r.db.down.Store(true)
	r.create(t, ruleObject("rule-deny", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com"))
	if err := r.c.Client.Delete(t.Context(), allow); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the new deny rule and the end of the deleted allow rule", func() bool {
		rules := r.snap(t).Rules()
		return len(rules) == 2 && rules[1].Value == "@b:example.com"
	})
	rules := r.snap(t).Rules()
	if rules[0].Value != "@k:example.com" || rules[0].ID != numbered[1].ID || rules[1].ID != 0 || rules[1].List != "deny" {
		t.Fatalf("rules = %+v, want the kept rule with its number and the deny rule without one, last", rules)
	}
	r.db.down.Store(false)
	eventually(t, "the number after the database is back", func() bool { return r.snap(t).Rules()[1].ID > 0 })
}

func TestRead_ARoomWithoutAnObjectHasVersionZero(t *testing.T) {
	r := newRig(t, rigOptions{})
	if v := r.snap(t).RoomVersion("!none:example.com"); v != "0" {
		t.Errorf("version = %q", v)
	}
}

func TestOpen_RefusesWhatItCannotWorkWithout(t *testing.T) {
	r := newRig(t, rigOptions{})
	for name, mod := range map[string]func(*Options){
		"config":    func(o *Options) { o.Config = nil },
		"namespace": func(o *Options) { o.Namespace = "" },
		"instance":  func(o *Options) { o.Instance = "" },
		"pool":      func(o *Options) { o.Pool = nil },
	} {
		o := Options{Config: r.c.Config, Namespace: r.c.Namespace, Instance: instance, Pool: storetest.New(t)}
		mod(&o)
		if s, err := Open(t.Context(), o); err == nil {
			s.Close()
			t.Errorf("%s: no error", name)
		}
	}
}

// The time limit of a single call must not cut the watches of the cache: they are meant to stay
// open, and reopening them every few seconds costs the API server.
func TestRead_TheCallTimeoutDoesNotCutTheWatches(t *testing.T) {
	r := newRig(t, rigOptions{mod: func(o *Options) { o.CallTimeout = 400 * time.Millisecond }})
	time.Sleep(300 * time.Millisecond)
	before := r.link.watches.Load()
	time.Sleep(2500 * time.Millisecond)
	if got := r.link.watches.Load() - before; got > 1 {
		t.Errorf("%d watch requests in 2.5 s with a call timeout of 400 ms", got)
	}
}

// An object that is being deleted but waits for a finalizer: an allow rule stops letting people in
// at once, a deny rule goes on refusing until the object is gone.
func TestRead_ARuleThatIsBeingDeletedAllowsNoMoreButDeniesUntilGone(t *testing.T) {
	r := newRig(t, rigOptions{})
	allow := ruleObject("rule-allow", v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com")
	deny := ruleObject("rule-deny", v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com")
	allow.Finalizers, deny.Finalizers = []string{"example.com/hold"}, []string{"example.com/hold"}
	r.create(t, allow)
	r.create(t, deny)
	eventually(t, "both rules", func() bool { return len(r.snap(t).Rules()) == 2 })
	for _, o := range []*v1alpha1.MatrixAccessRule{allow, deny} {
		if err := r.c.Client.Delete(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the allow rule not counting", func() bool {
		rules := r.snap(t).Rules()
		return len(rules) == 1 && rules[0].List == "deny"
	})
	time.Sleep(300 * time.Millisecond)
	if rules := r.snap(t).Rules(); len(rules) != 1 || rules[0].List != "deny" {
		t.Fatalf("rules = %+v, want the deny rule to count until it is gone", rules)
	}
	var cur v1alpha1.MatrixAccessRule
	if err := r.c.Client.Get(t.Context(), client.ObjectKeyFromObject(deny), &cur); err != nil {
		t.Fatal(err)
	}
	cur.Finalizers = nil
	if err := r.c.Client.Update(t.Context(), &cur); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the deny rule gone", func() bool { return len(r.snap(t).Rules()) == 0 })
}

// Close returns only when the goroutine of the cache has ended too, not when it has been told to.
func TestOpen_CloseWaitsForTheCache(t *testing.T) {
	r := newRig(t, rigOptions{})
	r.Close()
	select {
	case <-r.cacheDone:
	default:
		t.Error("the cache goroutine was still running when Close returned")
	}
}
