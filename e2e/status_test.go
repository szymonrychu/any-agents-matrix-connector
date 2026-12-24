package e2e

import (
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// apiProxy forwards to the API server and can be taken away and brought back on the same address.
type apiProxy struct {
	addr, target string
	mu           sync.Mutex
	ln           net.Listener
	conns        []net.Conn
}

func (r *rig) proxy() *apiProxy {
	r.t.Helper()
	u, err := url.Parse(r.cl.Config.Host)
	if err != nil {
		r.t.Fatal(err)
	}
	p := &apiProxy{target: u.Host, addr: "127.0.0.1:" + itoa(freePort(r.t))}
	p.up()
	r.t.Cleanup(p.down)
	r.env["KUBECONFIG"] = r.cl.KubeconfigVia(r.t, "https://"+p.addr)
	return p
}

func itoa(n int) string { return fmtInt(n) }

func fmtInt(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}

func (p *apiProxy) up() {
	ln, err := net.Listen("tcp", p.addr)
	if err != nil {
		panic(err)
	}
	p.mu.Lock()
	p.ln = ln
	p.mu.Unlock()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d, err := net.Dial("tcp", p.target)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, d)
			p.mu.Unlock()
			go func() { _, _ = io.Copy(d, c); _ = d.Close() }()
			go func() { _, _ = io.Copy(c, d); _ = c.Close() }()
		}
	}()
}

func (p *apiProxy) down() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		_ = p.ln.Close()
		p.ln = nil
	}
	for _, c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

// roomObject returns the MatrixRoom that counts for the room id (the oldest).
func (r *rig) roomObject(roomID string) *v1alpha1.MatrixRoom {
	var list v1alpha1.MatrixRoomList
	if err := r.cl.Client.List(context.Background(), &list, client.InNamespace(r.cl.Namespace)); err != nil {
		return nil
	}
	var best *v1alpha1.MatrixRoom
	for i := range list.Items {
		o := &list.Items[i]
		if o.Spec.RoomID == roomID && (best == nil || o.CreationTimestamp.Before(&best.CreationTimestamp)) {
			best = o
		}
	}
	return best
}

func condition(conds []metav1.Condition, typ string) (metav1.Condition, bool) {
	for _, c := range conds {
		if c.Type == typ {
			return c, true
		}
	}
	return metav1.Condition{}, false
}

// waitReason waits until the condition of the room's object has the status and reason.
func (r *rig) waitReason(roomID, typ string, status metav1.ConditionStatus, reason string) {
	r.t.Helper()
	waitFor(r.t, roomID+" "+typ+"="+reason, func() bool {
		o := r.roomObject(roomID)
		if o == nil || o.Status.ObservedGeneration != o.Generation {
			return false
		}
		c, ok := condition(o.Status.Conditions, typ)
		return ok && c.Status == status && c.Reason == reason
	})
}

func (r *rig) events(reason string) int {
	var list eventsv1.EventList
	if err := r.cl.Client.List(context.Background(), &list, client.InNamespace(r.cl.Namespace)); err != nil {
		return -1
	}
	n := 0
	for _, e := range list.Items {
		if e.Reason == reason {
			n++
		}
	}
	return n
}

func (r *rig) patchRoom(roomID string, p store.RoomSettingsPatch) {
	r.t.Helper()
	if err := r.sets.PatchRoom(r.t.Context(), roomID, p, nil); err != nil {
		r.t.Fatal(err)
	}
}

// Without a snapshot nothing is answered, whatever else is stored; with the API server away during
// the handling of messages they are still answered, and the status catches up afterwards.
func TestE2E_APIServerAwayAndBack(t *testing.T) {
	r := newRig(t)
	r.dm(roomA, alice, "Alice")
	r.allow(roomA)
	r.fk.OnTurn(func(tn fakekagent.Turn) { answerEach(tn) })
	px := r.proxy()
	px.down()
	p := r.serve(nil)
	r.hs.Post(roomA, alice, text("before the snapshot"))
	time.Sleep(3 * time.Second)
	if got := status(r.mtr + "/readyz"); got != 503 {
		t.Fatalf("readyz without a snapshot = %d, want 503", got)
	}
	if n := r.syncCalls(); n != 0 || len(r.fk.Sessions()) != 0 {
		t.Fatalf("without a snapshot: %d sync calls, %d sessions, want none", n, len(r.fk.Sessions()))
	}
	px.up()
	r.waitReady(p)
	first := r.hs.Post(roomA, alice, text("with the snapshot"))
	waitFor(t, "the first answer", func() bool { return r.repliesTo(roomA, first) == 1 && r.settled() })

	px.down()
	second := r.hs.Post(roomA, alice, text("while the API server is away"))
	waitFor(t, "the answer with the last snapshot", func() bool { return r.repliesTo(roomA, second) == 1 && r.settled() })
	px.up()
	waitFor(t, "the status to catch up", func() bool {
		var c v1alpha1.MatrixConnector
		if r.cl.Client.Get(context.Background(), client.ObjectKey{Namespace: r.cl.Namespace, Name: connectorName}, &c) != nil {
			return false
		}
		ready, ok := condition(c.Status.Conditions, v1alpha1.ConditionReady)
		return ok && ready.Status == metav1.ConditionTrue && c.Status.ObservedGeneration == c.Generation
	})
}

// A pause is stored at once, but no message changes until the working process has the new spec.
func TestE2E_PauseWaitsForTheWorkingProcess(t *testing.T) {
	r := newRig(t)
	r.dm(roomA, alice, "Alice")
	ctx := context.Background()
	if err := store.UpsertRoom(ctx, r.pool, store.RoomUpsert{RoomID: roomA, Membership: "join", Info: &store.RoomInfo{Kind: "dm", MemberCount: 2}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `INSERT INTO inbound (event_id, room_id, sender, body, status, received_at) VALUES ('$waiting', $1, $2, 'x', 'new', now())`, roomA, alice); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, errOut, code := r.run("", "room", "pause", "--room", roomA)
	if code == 0 || !strings.Contains(errOut+out, "did not confirm") || time.Since(start) < 9*time.Second {
		t.Fatalf("pause without a working process = %d after %s: %s %s", code, time.Since(start), out, errOut)
	}
	if st := scalar[string](t, r.pool, "SELECT status FROM inbound WHERE event_id = '$waiting'"); st != "new" {
		t.Fatalf("a message was changed without the confirmation: %s", st)
	}
	if o := r.roomObject(roomA); o == nil || !o.Spec.Paused {
		t.Fatal("the pause was not stored")
	}
	r.waitReady(r.serve(nil))
	if _, errOut, code := r.run("", "room", "pause", "--room", roomA); code != 0 {
		t.Fatalf("pause with the working process = %d: %s", code, errOut)
	}
}

// The time limit of a turn is the room's, else the agent's, else the connector's, all from the objects.
func TestE2E_RunTimeoutFromTheObjects(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.dm(roomA, alice, "Alice")
	r.dm(roomB, bob, "Bob")
	r.allow(roomA)
	r.allow(roomB)
	var c v1alpha1.MatrixConnector
	if err := r.cl.Client.Get(ctx, client.ObjectKey{Namespace: r.cl.Namespace, Name: connectorName}, &c); err != nil {
		t.Fatal(err)
	}
	c.Spec.Agents = []v1alpha1.AgentSpec{{AgentRef: v1alpha1.AgentRef{Namespace: agent.Namespace, Name: agent.Name}, RunTimeout: &metav1.Duration{Duration: 2 * time.Hour}}}
	c.Spec.Turns = &v1alpha1.TurnsSpec{RunTimeout: &metav1.Duration{Duration: 3 * time.Hour}}
	if err := r.cl.Client.Update(ctx, &c); err != nil {
		t.Fatal(err)
	}
	r.patchRoom(roomB, store.RoomSettingsPatch{Agent: store.Put(agent.String())})
	own := r.roomObject(roomB)
	own.Spec.RunTimeout = &metav1.Duration{Duration: 4 * time.Hour}
	if err := r.cl.Client.Update(ctx, own); err != nil {
		t.Fatal(err)
	}
	r.fk.OnTurn(func(tn fakekagent.Turn) { answerEach(tn) })
	r.waitReady(r.serve(nil))
	for room, person := range map[string]string{roomA: alice, roomB: bob} {
		r.waitStored(r.hs.Post(room, person, text("hello")))
	}
	waitFor(t, "both turns", func() bool { return r.settled() && len(r.fk.Sessions()) == 2 })
	for room, want := range map[string]int{roomA: 7200, roomB: 14400} {
		got := scalar[int](t, r.pool, "SELECT EXTRACT(EPOCH FROM deadline_at - accepted_at)::int FROM runs WHERE room_id = $1", room)
		if got < want-5 || got > want+5 {
			t.Errorf("limit of %s = %ds, want %ds", room, got, want)
		}
	}
}

const (
	roomD = "!delta:example.com"
	roomE = "!echo:example.com"
)

// The status of the objects names why a chat is or is not answered, events come from changes only,
// a restart repeats none, and nothing is written when nothing changed.
func TestE2E_StatusOfTheObjects(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.dm(roomA, alice, "Alice")
	r.dm(roomB, bob, "Bob")
	r.dm(roomC, carol, "Carol")
	r.dm(roomD, alice, "Alice")
	r.dm(roomE, bob, "Bob")
	for _, room := range []string{roomA, roomB, roomC, roomD, roomE} {
		r.allow(room)
		if room == roomE {
			r.patchRoom(room, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
		} else {
			r.patchRoom(room, store.RoomSettingsPatch{Agent: store.Put(agent.String())})
		}
	}
	if err := r.sets.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("")}); err != nil {
		t.Fatal(err)
	}
	r.fk.OnTurn(func(tn fakekagent.Turn) { tn.Fail("boom") })
	p := r.serve(nil)
	r.waitReady(p)
	for _, room := range []string{roomA, roomB, roomC, roomD, roomE} {
		r.waitRoom(room)
	}
	for _, room := range []string{roomA, roomB, roomC, roomD} {
		r.waitReason(room, v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonReady)
	}
	r.waitReason(roomE, v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonNoAgent)

	r.waitStored(r.hs.Post(roomA, alice, text("this turn fails")))
	r.waitReason(roomA, v1alpha1.ConditionLastTurnSucceeded, metav1.ConditionFalse, v1alpha1.ReasonTurnFailed)
	waitFor(t, "the TurnFailed event", func() bool { return r.events("TurnFailed") == 1 })

	dup := &v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: "second-a", Namespace: r.cl.Namespace}, Spec: r.roomObject(roomA).Spec}
	if err := r.cl.Client.Create(ctx, dup); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Duplicate", func() bool {
		var o v1alpha1.MatrixRoom
		if r.cl.Client.Get(ctx, client.ObjectKeyFromObject(dup), &o) != nil {
			return false
		}
		c, ok := condition(o.Status.Conditions, v1alpha1.ConditionReady)
		return ok && c.Reason == v1alpha1.ReasonDuplicate
	})

	r.patchRoom(roomB, store.RoomSettingsPatch{Paused: store.Put(true)})
	r.waitReason(roomB, v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonPaused)
	waitFor(t, "the Paused event", func() bool { return r.events("Paused") == 1 })
	r.patchRoom(roomB, store.RoomSettingsPatch{Paused: store.Put(false)})
	r.waitReason(roomB, v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonReady)
	waitFor(t, "the Resumed event", func() bool { return r.events("Resumed") == 1 })

	rule, err := r.sets.AddRule(ctx, store.AccessRule{List: "deny", Kind: "room", Value: roomC})
	if err != nil {
		t.Fatal(err)
	}
	r.waitReason(roomC, v1alpha1.ConditionAccessAllowed, metav1.ConditionFalse, v1alpha1.ReasonRuleDenies)
	r.waitReason(roomC, v1alpha1.ConditionReady, metav1.ConditionFalse, v1alpha1.ReasonAccessDenied)
	waitFor(t, "the AccessDenied event", func() bool { return r.events("AccessDenied") == 1 })
	waitFor(t, "the rule number in the status", func() bool {
		var list v1alpha1.MatrixAccessRuleList
		_ = r.cl.Client.List(ctx, &list, client.InNamespace(r.cl.Namespace))
		for _, o := range list.Items {
			if o.Spec.Value == roomC && o.Status.RuleID == rule.ID && rule.ID > 0 {
				return true
			}
		}
		return false
	})

	r.patchRoom(roomD, store.RoomSettingsPatch{Agent: store.Put("kagent/ghost")})
	r.waitReason(roomD, v1alpha1.ConditionAgentReady, metav1.ConditionFalse, v1alpha1.ReasonAgentMissing)
	waitFor(t, "the AgentMissing event", func() bool { return r.events("AgentMissing") == 1 })

	versions := func() map[string]string {
		var list v1alpha1.MatrixRoomList
		_ = r.cl.Client.List(ctx, &list, client.InNamespace(r.cl.Namespace))
		out := map[string]string{}
		for _, o := range list.Items {
			out[o.Name] = o.ResourceVersion
		}
		return out
	}
	counts := func() [6]int {
		return [6]int{r.events("TurnFailed"), r.events("Paused"), r.events("Resumed"), r.events("AccessDenied"), r.events("AgentMissing"), r.events("TurnTimedOut")}
	}
	time.Sleep(2 * time.Second)
	before, beforeEvents := versions(), counts()
	time.Sleep(3 * time.Second)
	if got := versions(); !sameMap(got, before) {
		t.Errorf("status was written again with nothing changed:\n%v\n%v", before, got)
	}
	p.stop()
	r.waitReady(r.serve(nil))
	time.Sleep(4 * time.Second)
	if got := versions(); !sameMap(got, before) {
		t.Errorf("a restart rewrote the status:\n%v\n%v", before, got)
	}
	if got := counts(); got != beforeEvents {
		t.Errorf("a restart repeated events: %v, was %v", got, beforeEvents)
	}
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
