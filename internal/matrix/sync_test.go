package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract/contracttest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator/fakeoperator"
)

const (
	ns       = "agents"
	conName  = "bot"
	position = "io.any-agents.matrix-connector." + ns + "." + conName
)

type statusSpy struct {
	contracttest.Status
	events   []string
	messages map[string]string // room object to the message of its last SetRoom
}

func (s *statusSpy) SetRoom(ctx context.Context, namespace, name, reason, message string) error {
	if s.messages == nil {
		s.messages = map[string]string{}
	}
	s.messages[name] = message
	return s.Status.SetRoom(ctx, namespace, name, reason, message)
}

func (s *statusSpy) RoomEvent(_, name string, _ time.Time) { s.events = append(s.events, name) }

type inbound map[string]int

func (inbound) Synced(string, time.Time) {}
func (i inbound) Inbound(_, r string)    { i[r]++ }
func (inbound) Sent(string, string)      {}

type rig struct {
	t     *testing.T
	f     *fakesynapse.Server
	op    *fakeoperator.Server
	dir   *contracttest.Directory
	st    *statusSpy
	m     inbound
	con   contract.Connector
	clock time.Time
	waits []time.Duration
	loop  *Loop
}

// newRig is a homeserver with roomA, an operator with the pool "chat" and no room object.
func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, f: fakesynapse.New(t), op: fakeoperator.New(t), dir: &contracttest.Directory{},
		st: &statusSpy{}, m: inbound{}, clock: time.Unix(1_800_000_000, 0)}
	r.con = contract.Connector{Namespace: ns, Name: conName, HomeserverURL: r.f.URL, UserID: bot, AccessToken: config.Secret(r.f.Token)}
	r.f.AddRoom(roomA, nil, map[string]string{bot: "Bot", alice: "Alice Example"})
	r.pool("chat", "chat-token")
	r.restart()
	return r
}

func (r *rig) pool(name, token string) {
	r.op.AddPool(ns, name, token)
	r.dir.SetToken(ns, name, token)
}

// object adds a room object that is older than every event of the fake.
func (r *rig) object(name, roomID, pool string, change ...func(*contract.Room)) {
	room := contract.Room{Namespace: ns, Name: name, Connector: conName, RoomID: roomID, PoolRef: pool, Created: time.UnixMilli(1)}
	for _, c := range change {
		c(&room)
	}
	r.dir.Put(room)
}

// restart makes a new loop, as a new process has.
func (r *rig) restart() {
	r.t.Helper()
	c := newClient(r.t, r.f)
	c.con = r.con
	r.loop = NewLoop(c, r.con, r.dir, operator.New(r.op.URL), r.st, r.m, nil)
	r.loop.poll = 0
	r.loop.now = func() time.Time { return r.clock }
	r.loop.sleep = func(ctx context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		return ctx.Err()
	}
}

func (r *rig) once() {
	r.t.Helper()
	if err := r.loop.once(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) say(body string) string { return r.f.Post(roomA, alice, text(body)) }

func (r *rig) posted(pool string) []contract.PoolMessage { return r.op.Messages(ns, pool) }

// bodies are the said texts that reached the pool, in order: the second line of the default prompt,
// a JSON string.
func (r *rig) bodies(pool string) string {
	var out []string
	for _, m := range r.posted(pool) {
		lines := strings.Split(m.Text, "\n")
		var body string
		if err := json.Unmarshal([]byte(lines[1]), &body); err != nil {
			r.t.Fatalf("%q: %v", m.Text, err)
		}
		out = append(out, body)
	}
	return strings.Join(out, ",")
}

func (r *rig) want(pool, bodies string) {
	r.t.Helper()
	if got := r.bodies(pool); got != bodies {
		r.t.Errorf("pool %s has %q, want %q", pool, got, bodies)
	}
}

func TestMessageIsPosted(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat", func(o *contract.Room) {
		o.StartPrompt = "start {{ .room.name }} {{ .sender.name }} {{ .text }}"
		o.FollowupPrompt = "more {{ .eventId }} {{ .text }}"
	})
	r.once()
	id := r.say("hello")
	r.once()
	got := r.posted("chat")
	if len(got) != 1 {
		t.Fatalf("posted %d messages", len(got))
	}
	want := contract.PoolMessage{
		ID: MessageID(id), Namespace: ns, Pool: "chat", Key: "matrix/owner",
		Text:         "start Alice Example Alice Example hello",
		FollowupText: "more " + id + " hello",
		Trigger:      contract.Trigger{Kind: "matrix", Name: "owner", ID: id, From: alice},
	}
	if got[0] != want {
		t.Errorf("message = %+v\nwant %+v", got[0], want)
	}
	if receipts := r.f.Receipts(roomA); !slices.Equal(receipts, []string{id}) {
		t.Errorf("receipts = %v", receipts)
	}
	if !slices.Equal(r.st.events, []string{"owner"}) || r.m["posted"] != 1 {
		t.Errorf("events = %v, counts = %v", r.st.events, r.m)
	}
}

func TestRestartBetweenPostAndPosition(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.say("one")
	r.f.FailNext("/account_data/", 500, 0)
	if err := r.loop.once(t.Context()); err == nil {
		t.Fatal("the failed save is not an error")
	}
	r.say("two")
	r.restart()
	r.once()
	r.want("chat", "one,two")
	if r.op.Duplicates() != 1 {
		t.Errorf("duplicates = %d", r.op.Duplicates())
	}
}

func TestOperatorBackAfterAnOutage(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.say("one")
	r.say("two")
	r.op.Fail(503, 3)
	r.once()
	r.want("chat", "one,two")
	if r.op.Duplicates() != 0 {
		t.Errorf("duplicates = %d", r.op.Duplicates())
	}
	// 1, 2 and 4 seconds, slept a second at a time.
	if len(r.waits) != 7 {
		t.Errorf("waits = %v", r.waits)
	}
}

func TestCancelledWaitSavesNoPosition(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	before := r.f.AccountData(position)["next_batch"]
	r.say("one")
	r.op.Fail(503, 100)
	ctx, cancel := context.WithCancel(t.Context())
	r.loop.sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return ctx.Err() }
	if err := r.loop.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.f.AccountData(position)["next_batch"]; got != before {
		t.Errorf("position moved from %v to %v", before, got)
	}
	r.op.Fail(503, 0)
	r.restart()
	r.once()
	r.want("chat", "one")
}

func TestRunEndsOnAnotherUser(t *testing.T) {
	r := newRig(t)
	r.f.UserID = "@other:example.com"
	if err := r.loop.Run(t.Context()); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("Run = %v", err)
	}
	if got := r.st.Connected(ns, conName); got != contract.ReasonTokenRefused {
		t.Errorf("connected = %q", got)
	}
}

func TestMessageAfterARefusedOneArrives(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.op.RefuseText("/exit")
	r.say("/exit")
	r.say("after")
	r.once()
	r.want("chat", "after")
	if r.m["refused"] != 1 {
		t.Errorf("counts = %v", r.m)
	}
}

func TestNewPoolTokenIsReadAgain(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.say("one")
	r.once()
	r.pool("chat", "new-token")
	r.say("two")
	r.once()
	r.want("chat", "one,two")
	if got := r.st.Reason(ns, "owner"); got != "" {
		t.Errorf("reason = %q", got)
	}
}

func TestInviteIsJoined(t *testing.T) {
	for name, objectFirst := range map[string]bool{"invite then object": false, "object then invite": true} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.f.AddRoom(roomB, nil, map[string]string{alice: "Alice Example"})
			if objectFirst {
				r.object("new", roomB, "chat")
				r.once()
				if got := r.st.Reason(ns, "new"); got != contract.ReasonNotJoined {
					t.Fatalf("reason = %q", got)
				}
				r.f.Invite(roomB, alice)
				r.once()
			} else {
				r.f.Invite(roomB, alice)
				r.once()
				r.object("new", roomB, "chat")
				r.once()
			}
			if got := r.f.Membership(roomB, bot); got != "join" {
				t.Fatalf("membership = %q", got)
			}
			r.f.Post(roomB, alice, text("hello"))
			r.once()
			r.want("chat", "hello")
			if got := r.st.Reason(ns, "new"); got != "" {
				t.Errorf("reason = %q", got)
			}
		})
	}
}

func TestRoomDeletedWhileItsMessageWaits(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice Example"})
	r.pool("other", "other-token")
	r.object("gone", roomA, "chat")
	r.object("open", roomB, "other")
	r.once()
	r.say("never")
	r.f.Post(roomB, alice, text("there"))
	r.op.Fail(503, 1000)
	r.loop.sleep = func(ctx context.Context, d time.Duration) error {
		r.waits = append(r.waits, d)
		switch len(r.waits) {
		case 4: // in the wait of 4 seconds
			r.dir.Delete(ns, "gone")
		case 5: // the first wait of the other room
			r.op.Fail(503, 0)
		}
		return ctx.Err()
	}
	r.once()
	r.want("chat", "")
	r.want("other", "there")
	if len(r.waits) != 5 || slices.Max(r.waits) > time.Second {
		t.Errorf("waits = %v: the wait outlived the object", r.waits)
	}
}

func TestRefusedSyncIsNotConnected(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.f.SetAccountData(position, map[string]any{"next_batch": "from-another-server"})
	r.restart()
	err := r.loop.once(t.Context())
	if got := errkind.Of(err); got != "matrix_refused" {
		t.Errorf("kind = %q", got)
	}
	if got := r.st.Connected(ns, conName); got != contract.ReasonUnreachable {
		t.Errorf("connected = %q", got)
	}
}

func TestRemadeRoomObjectIsToldItsState(t *testing.T) {
	r := newRig(t)
	r.f.Encrypt(roomA)
	r.object("owner", roomA, "chat")
	r.once()
	delete(r.st.messages, "owner")
	// Deleted and made again within one long poll: the loop never sees it gone.
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.Created = time.UnixMilli(5000) })
	r.once()
	if r.st.messages["owner"] == "" {
		t.Error("the new object was not told that its room is encrypted")
	}
}
