package roomreq

import (
	"context"
	"encoding/json"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge/fakebridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const (
	bot       = "@bot:example.com"
	botBridge = "@bridgebot:example.com"
	ghost     = "@facebook_100:example.com"
	ownerRoom = "!owner:example.com"
	agentName = "ns/agent"
	pageURL   = "https://kagent.example.com/matrix/"
)

// spyMatrix counts the calls of the changing kind and every Send, and delegates to the client.
type spyMatrix struct {
	contract.Matrix
	sends, joins, invites, creates atomic.Int32
}

func (s *spyMatrix) Send(ctx context.Context, roomID, eventType, txnID string, content json.RawMessage) (string, error) {
	s.sends.Add(1)
	return s.Matrix.Send(ctx, roomID, eventType, txnID, content)
}

func (s *spyMatrix) Join(ctx context.Context, roomID string) error {
	s.joins.Add(1)
	return s.Matrix.Join(ctx, roomID)
}

func (s *spyMatrix) Invite(ctx context.Context, roomID, userID string) error {
	s.invites.Add(1)
	return s.Matrix.Invite(ctx, roomID, userID)
}

func (s *spyMatrix) CreateDM(ctx context.Context, userID string) (string, error) {
	s.creates.Add(1)
	return s.Matrix.CreateDM(ctx, userID)
}

func (s *spyMatrix) changed() int32 {
	return s.sends.Load() + s.joins.Load() + s.invites.Load() + s.creates.Load()
}

type rig struct {
	t      *testing.T
	p      *pgxpool.Pool
	syn    *fakesynapse.Server
	br     *fakebridge.Bridge
	m      *spyMatrix
	cfg    config.RoomRequests
	sets   *settings.Memory
	tool   *tool
	worker *Worker
	policy *fakePolicy
}

// fakePolicy refuses the rooms in deny, as a deny rule does.
type fakePolicy struct{ deny map[string]bool }

func (p *fakePolicy) AgentMaySend(_ context.Context, _ store.DB, _ *settings.Snapshot, roomID string) (string, error) {
	if p.deny[roomID] {
		return "denied: room", nil
	}
	return "", nil
}

func identity() config.Identity {
	return config.Identity{
		UserID: bot, BridgeBots: []string{botBridge},
		PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`),
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	syn := fakesynapse.New(t)
	syn.UserID = bot
	mc, err := matrix.New(config.Matrix{
		Identity: identity(), HomeserverURL: syn.URL, AccessToken: config.Secret(syn.Token),
		DeviceID: syn.DeviceID, SyncTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	mc.SetBackoff(time.Millisecond)
	br := fakebridge.New(t, bot, syn.Token)
	r := &rig{
		t: t, p: storetest.New(t), syn: syn, br: br, m: &spyMatrix{Matrix: mc},
		cfg:  config.RoomRequests{Identity: identity(), PagePublicURL: pageURL},
		sets: settings.NewMemory(settings.Values{OwnerRoom: ownerRoom, Limits: settings.Limits{Agent: settings.AgentLimits{RoomRequestsPerHour: 10}}}),
	}
	r.policy = &fakePolicy{deny: map[string]bool{}}
	r.tool = NewTool(r.p, r.cfg, r.sets, r.policy).(*tool)
	r.worker = r.newWorker()
	return r
}

func (r *rig) newWorker() *Worker {
	b := bridge.New(config.Bridge{ProvisioningURL: r.br.URL, UserID: bot, AccessToken: config.Secret(r.syn.Token)})
	return NewWorker(r.p, b, r.m, r.cfg, r.sets)
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.p.Exec(r.t.Context(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) room(id, kind, membership string, messageRequest bool) {
	r.t.Helper()
	r.exec("INSERT INTO rooms (room_id, kind, membership, message_request) VALUES ($1, $2, $3, $4)", id, kind, membership, messageRequest)
}

func (r *rig) permit(agent string) {
	r.t.Helper()
	if err := r.sets.SetAgentRight(r.t.Context(), agent, true); err != nil {
		r.t.Fatal(err)
	}
}

func caller(agent string, session uuid.UUID) context.Context {
	ref, err := contract.ParseAgentRef(agent)
	if err != nil {
		panic(err)
	}
	return contract.WithCaller(context.Background(), contract.Caller{Agent: ref, SessionID: session})
}

// ask runs the tool as the permitted default agent in a fresh session.
func (r *rig) ask(in Input) (Output, error) {
	r.t.Helper()
	return r.tool.request(caller(agentName, uuid.New()), in)
}

// mustAsk is ask with an answer that must not be a refusal.
func (r *rig) mustAsk(in Input) Output {
	r.t.Helper()
	out, err := r.ask(in)
	if err != nil {
		r.t.Fatalf("%+v: %v", in, err)
	}
	return out
}

// add stores a request in a status without the tool, for the tests of the worker.
func (r *rig) add(n store.NewRoomRequest) store.RoomRequest {
	r.t.Helper()
	if n.Action == "" {
		n.Action = "open"
	}
	row, err := store.AddRoomRequest(r.t.Context(), r.p, n)
	if err != nil {
		r.t.Fatal(err)
	}
	return row
}

func (r *rig) get(id int64) store.RoomRequest {
	r.t.Helper()
	row, err := store.RoomRequestByID(r.t.Context(), r.p, id)
	if err != nil || row == nil {
		r.t.Fatalf("request %d: %v %v", id, row, err)
	}
	return *row
}

func (r *rig) tick() {
	r.t.Helper()
	if err := r.worker.tick(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) outbound() []store.Outbound {
	r.t.Helper()
	rows, err := r.p.Query(r.t.Context(), "SELECT * FROM outbound ORDER BY id")
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByName[store.Outbound])
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) requestCount() int {
	r.t.Helper()
	rows, err := store.RoomRequests(r.t.Context(), r.p, "")
	if err != nil {
		r.t.Fatal(err)
	}
	return len(rows)
}

func str(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
