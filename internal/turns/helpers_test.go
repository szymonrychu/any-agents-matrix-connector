package turns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	roomA = "!a:example.com"
	roomB = "!b:example.com"
	roomC = "!c:example.com"
	bot   = "@agents:example.com"
	alice = "@facebook_111:example.com"
)

var (
	t0     = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	chat   = contract.AgentRef{Namespace: "agents", Name: "chat"}
	other  = contract.AgentRef{Namespace: "agents", Name: "other"}
	finals = []string{"done", "failed"}
)

// testClock lets the engine run on the clock of the fake.
type testClock struct{ *fakekagent.Clock }

func (c testClock) NewTimer(d time.Duration) (<-chan time.Time, func() bool) {
	tm := c.Clock.NewTimer(d)
	return tm.C(), tm.Stop
}

// probe is the real client, with a count of the calls on their way (time must not pass while one
// is, or it times out) and places to put in answers that the fake controller cannot give.
type probe struct {
	contract.Kagent
	flying  atomic.Int32
	mu      sync.Mutex
	create  func(requestID string) error                               // an error instead of the session
	send    func(session uuid.UUID, messageID string) error            // an error instead of the send
	after   func(task contract.Task, err error) (contract.Task, error) // changes the answer of a send
	active  func(session uuid.UUID) error                              // an error instead of the list
	follow  func(taskID string) error                                  // an error instead of following
	get     func(taskID string) error                                  // an error instead of the task
	answer  func() (send bool, err error)                              // an error instead of, or after, the answer
	cancel  func(taskID string) error                                  // an error instead of the cancel
	answers int
}

func (p *probe) hook(f func()) { p.mu.Lock(); defer p.mu.Unlock(); f() }

func (p *probe) fly() func() { p.flying.Add(1); return func() { p.flying.Add(-1) } }

func (p *probe) CreateSession(ctx context.Context, a contract.AgentRef, requestID, name string) (uuid.UUID, error) {
	defer p.fly()()
	p.mu.Lock()
	hook := p.create
	p.mu.Unlock()
	if hook != nil {
		if err := hook(requestID); err != nil {
			return uuid.Nil, err
		}
	}
	return p.Kagent.CreateSession(ctx, a, requestID, name)
}

func (p *probe) RevertSession(ctx context.Context, s uuid.UUID) error {
	defer p.fly()()
	return p.Kagent.RevertSession(ctx, s)
}

func (p *probe) Send(ctx context.Context, a contract.AgentRef, s uuid.UUID, messageID, text string) (contract.Task, error) {
	defer p.fly()()
	p.mu.Lock()
	send, after := p.send, p.after
	p.mu.Unlock()
	if send != nil {
		if err := send(s, messageID); err != nil {
			return contract.Task{}, err
		}
	}
	task, err := p.Kagent.Send(ctx, a, s, messageID, text)
	if after != nil {
		return after(task, err)
	}
	return task, err
}

func (p *probe) Answer(ctx context.Context, a contract.AgentRef, t contract.Task, messageID string, answers [][]string) (contract.Task, error) {
	defer p.fly()()
	p.mu.Lock()
	p.answers++
	hook := p.answer
	p.mu.Unlock()
	if hook != nil {
		send, err := hook()
		if send {
			// The answer arrives also when the engine ends meanwhile.
			if _, e := p.Kagent.Answer(context.WithoutCancel(ctx), a, t, messageID, answers); e != nil {
				return contract.Task{}, e
			}
		}
		if err != nil {
			return contract.Task{}, err
		}
	}
	return p.Kagent.Answer(ctx, a, t, messageID, answers)
}

func (p *probe) Decline(ctx context.Context, a contract.AgentRef, t contract.Task, messageID, reason string) (contract.Task, error) {
	defer p.fly()()
	return p.Kagent.Decline(ctx, a, t, messageID, reason)
}

func (p *probe) GetTask(ctx context.Context, a contract.AgentRef, s uuid.UUID, taskID string) (contract.Task, error) {
	defer p.fly()()
	p.mu.Lock()
	hook := p.get
	p.mu.Unlock()
	if hook != nil {
		if err := hook(taskID); err != nil {
			return contract.Task{}, err
		}
	}
	return p.Kagent.GetTask(ctx, a, s, taskID)
}

func (p *probe) ActiveTask(ctx context.Context, a contract.AgentRef, s uuid.UUID) (contract.Task, bool, error) {
	defer p.fly()()
	p.mu.Lock()
	hook := p.active
	p.mu.Unlock()
	if hook != nil {
		if err := hook(s); err != nil {
			return contract.Task{}, false, err
		}
	}
	return p.Kagent.ActiveTask(ctx, a, s)
}

func (p *probe) Follow(ctx context.Context, a contract.AgentRef, s uuid.UUID, taskID, answeredAsk string) (contract.Task, error) {
	p.mu.Lock()
	hook := p.follow
	p.mu.Unlock()
	if hook != nil {
		if err := hook(taskID); err != nil {
			return contract.Task{}, err
		}
	}
	return p.Kagent.Follow(ctx, a, s, taskID, answeredAsk)
}

func (p *probe) Cancel(ctx context.Context, a contract.AgentRef, taskID string) error {
	defer p.fly()()
	p.mu.Lock()
	hook := p.cancel
	p.mu.Unlock()
	if hook != nil {
		if err := hook(taskID); err != nil {
			return err
		}
	}
	return p.Kagent.Cancel(ctx, a, taskID)
}

// fakeMatrix keeps typing notices and receipts. Every other call panics: the engine posts through
// the outbox only.
type fakeMatrix struct {
	contract.Matrix
	mu         sync.Mutex
	calls      []string // "typing <room> true", "receipt <room> <event>"
	typing     map[string]bool
	typingErr  error
	receiptErr error
}

func (m *fakeMatrix) Typing(_ context.Context, roomID string, on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, fmt.Sprintf("typing %s %v", roomID, on))
	if m.typingErr != nil {
		return m.typingErr
	}
	m.typing[roomID] = on
	return nil
}

func (m *fakeMatrix) MarkRead(_ context.Context, roomID, eventID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, "receipt "+roomID+" "+eventID)
	return m.receiptErr
}

func (m *fakeMatrix) isTyping(roomID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.typing[roomID]
}

// count returns how many calls start with prefix.
func (m *fakeMatrix) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (m *fakeMatrix) receipts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, c := range m.calls {
		if strings.HasPrefix(c, "receipt ") {
			out = append(out, strings.TrimPrefix(c, "receipt "))
		}
	}
	return out
}

type turnMetrics struct {
	mu      sync.Mutex
	results []string
}

func (m *turnMetrics) Turn(result string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.results = append(m.results, result)
}

func (m *turnMetrics) all() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.results)
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// rig is an engine with the real client, the fake controller, a fake clock and a real database.
type rig struct {
	t             *testing.T
	db            *pgxpool.Pool
	srv           *fakekagent.Server
	clk           *fakekagent.Clock
	k             *probe
	m             *fakeMatrix
	tm            *turnMetrics
	log           *syncBuffer
	cfg           config.Identity
	values        settings.Values
	sets          *settings.Tables
	src           settings.Source // when set, the engine reads this instead of sets
	inbox, outbox contract.Wake
	noOutbox      bool // the questions stay unposted
	noTime        bool // until does not move the clock
	n             int
	cancel        context.CancelFunc
	done          chan struct{}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clk := fakekagent.NewClock(t0)
	srv := fakekagent.New(t)
	srv.SetClock(clk)
	k, err := kagent.New(config.Kagent{URL: srv.URL, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner-1", SendTimeout: 90 * time.Second}, kagent.WithClock(clk))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })
	r := &rig{
		t: t, db: storetest.New(t), srv: srv, clk: clk, k: &probe{Kagent: k}, m: &fakeMatrix{typing: map[string]bool{}},
		tm: &turnMetrics{}, log: &syncBuffer{}, inbox: contract.NewWake(), outbox: contract.NewWake(),
		cfg: config.Identity{UserID: bot, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)},
	}
	r.values = settings.DefaultValues()
	r.values.DefaultPolicy = "allow"
	r.values.Limits.InboundMedia = settings.InboundMediaLimits{MaxBytes: 1000, ImageMaxEdge: 2576, ImageMaxPixels: 16000000, AttachMaxBytes: 1000}
	r.sets = settingstest.Tables(t, r.db, r.values)
	r.connector(settings.ConnectorPatch{DefaultAgent: store.Put(chat.String())})
	for _, id := range []string{roomA, roomB, roomC} {
		r.exec("INSERT INTO rooms (room_id, kind, name, membership, member_count) VALUES ($1, 'dm', 'Alice', 'join', 2)", id)
	}
	t.Cleanup(r.stop)
	return r
}

// start runs a new engine, as a new process does.
func (r *rig) start() {
	r.t.Helper()
	r.stop()
	var src settings.Source = r.sets
	if r.src != nil {
		src = r.src
	}
	e := New(r.db, r.k, r.m, r.cfg, src, r.inbox, r.outbox, r.tm)
	e.clk = testClock{r.clk}
	e.log = slog.New(slog.NewTextHandler(r.log, nil))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.cancel, r.done = cancel, done
	go func() {
		defer close(done)
		if err := e.Run(ctx); err != nil {
			r.t.Errorf("Run: %v", err)
		}
	}()
}

// stop ends the engine and waits for all its goroutines.
func (r *rig) stop() {
	if r.cancel != nil {
		r.cancel()
		<-r.done
		r.cancel = nil
	}
}

// change replaces the connector values and the store that reads them. The engine that starts
// afterwards reads the new ones.
func (r *rig) change(f func(*settings.Values)) {
	r.t.Helper()
	f(&r.values)
	r.sets = settingstest.Tables(r.t, r.db, r.values)
}

func (r *rig) patch(room string, p store.RoomSettingsPatch) {
	r.t.Helper()
	if err := r.sets.PatchRoom(context.Background(), room, p, nil); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) connector(p settings.ConnectorPatch) {
	r.t.Helper()
	if err := r.sets.PatchConnector(context.Background(), p); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) addRule(rule store.AccessRule) store.AccessRule {
	r.t.Helper()
	added, err := r.sets.AddRule(context.Background(), rule)
	if err != nil {
		r.t.Fatal(err)
	}
	return added
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
}

func query[T any](r *rig, sql string, args ...any) []T {
	r.t.Helper()
	rows, err := r.db.Query(context.Background(), sql, args...)
	if err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[T])
	if err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
	return out
}

func (r *rig) runs(roomID string) []store.Run {
	r.t.Helper()
	rows, err := r.db.Query(context.Background(), "SELECT * FROM runs WHERE room_id = $1 ORDER BY id", roomID)
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByName[store.Run])
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

// states are "<body> <status>" of the messages of a room.
func (r *rig) states(roomID string) []string {
	r.t.Helper()
	return query[string](r, "SELECT COALESCE(body, '') || ': ' || status || COALESCE(' ' || reason, '') FROM inbound WHERE room_id = $1 ORDER BY id", roomID)
}

// bindings are "<origin> <active or the release reason>" of a room.
func (r *rig) bindings(roomID string) []string {
	r.t.Helper()
	return query[string](r, "SELECT origin || ' ' || COALESCE(release_reason, 'active') FROM bindings WHERE room_id = $1 ORDER BY id", roomID)
}

// posts are the texts that wait for the outbox or were posted, by kind.
func (r *rig) posts(kind string) []string {
	r.t.Helper()
	return query[string](r, "SELECT body FROM outbound WHERE kind = $1 ORDER BY id", kind)
}

// message stores one message of alice as the sync does and rings the engine.
func (r *rig) message(roomID, body string, change ...func(*store.NewInbound)) string {
	r.t.Helper()
	r.n++
	in := store.NewInbound{Status: "new", Message: store.Message{EventID: fmt.Sprintf("$e%d", r.n), RoomID: roomID, Sender: alice, Body: body, At: t0.Add(time.Duration(r.n) * time.Second)}}
	for _, f := range change {
		f(&in)
	}
	r.exec("INSERT INTO users (user_id, display_name) VALUES ($1, 'Alice A') ON CONFLICT DO NOTHING", in.Sender)
	if _, err := store.InsertInbound(context.Background(), r.db, in); err != nil {
		r.t.Fatal(err)
	}
	r.inbox.Ring()
	return in.EventID
}

// postAll does what the outbox does with a homeserver that takes everything.
func (r *rig) postAll() {
	if !r.noOutbox {
		r.exec("UPDATE outbound SET status = 'sent', first_try_at = now(), sent_at = now(), event_id = '$o' || id WHERE status = 'pending'")
	}
}

// until waits until cond holds. Meanwhile the outbox posts, and the clock runs, but never while
// a call to kagent is on its way: the call would time out.
func (r *rig) until(what string, cond func() bool) {
	r.t.Helper()
	end := time.Now().Add(20 * time.Second)
	for i := 0; ; i++ {
		if cond() {
			return
		}
		if time.Now().After(end) {
			r.t.Fatalf("timed out waiting for %s\nruns a: %+v\nrows a: %v\nlog:\n%s", what, r.runs(roomA), r.states(roomA), r.log)
		}
		time.Sleep(time.Millisecond)
		if i%3 == 2 {
			r.postAll()
			if !r.noTime && r.k.flying.Load() == 0 {
				r.clk.Advance(time.Second)
			}
		}
	}
}

// pass lets d go by on the clock, a second at a time, and gives the engine room to act.
func (r *rig) pass(d time.Duration) {
	r.t.Helper()
	for end := r.clk.Now().Add(d); r.clk.Now().Before(end); {
		time.Sleep(time.Millisecond)
		if r.k.flying.Load() == 0 {
			r.clk.Advance(time.Second)
		}
	}
}

func (r *rig) untilStates(roomID string, want ...string) {
	r.t.Helper()
	r.until(fmt.Sprintf("%s: %v", roomID, want), func() bool { return slices.Equal(r.states(roomID), want) })
}

// untilEnded waits until the room has n runs and none is open.
func (r *rig) untilEnded(roomID string, n int) []store.Run {
	r.t.Helper()
	r.until(fmt.Sprintf("%d ended runs of %s", n, roomID), func() bool {
		runs := r.runs(roomID)
		return len(runs) == n && slices.Contains(finals, runs[n-1].Status)
	})
	return r.runs(roomID)
}

func (r *rig) untilStatus(roomID, status string) store.Run {
	r.t.Helper()
	r.until(roomID+" "+status, func() bool {
		runs := r.runs(roomID)
		return len(runs) > 0 && runs[len(runs)-1].Status == status
	})
	runs := r.runs(roomID)
	return runs[len(runs)-1]
}

// calls counts the calls of a method that reached kagent.
func (r *rig) calls(method string) int {
	n := 0
	for _, c := range r.srv.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

// sentIDs are the message ids of all sends that reached kagent.
func (r *rig) sentIDs() []string {
	r.t.Helper()
	var out []string
	for _, raw := range r.srv.Params("SendMessage") {
		var p struct {
			Message struct {
				MessageID string `json:"messageId"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, p.Message.MessageID)
	}
	return out
}

// turns returns every turn of every session, sent by the engine or not.
func (r *rig) turns() []fakekagent.Turn {
	var out []fakekagent.Turn
	for _, s := range r.srv.Sessions() {
		out = append(out, r.srv.Turns(s.ID)...)
	}
	return out
}

// bindAgent binds a new session of an agent to the room, as its first send does.
func (r *rig) bindAgent(roomID string, a contract.AgentRef) uuid.UUID {
	r.t.Helper()
	session, err := r.k.CreateSession(context.Background(), a, uuid.NewString(), "agent")
	if err != nil {
		r.t.Fatal(err)
	}
	err = store.InTx(context.Background(), r.db, func(tx pgx.Tx) error {
		refusal, err := store.BindForSend(context.Background(), tx, roomID, session, a.String(), 1)
		if refusal != "" {
			err = errors.Join(err, errors.New(refusal))
		}
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return session
}

func equal[T comparable](t *testing.T, what string, got []T, want ...T) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}
