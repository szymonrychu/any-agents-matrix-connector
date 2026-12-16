package matrix

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot    = "@bot:example.com"
	alice  = "@alice:example.com"
	bridge = "@bridgebot:example.com"
	roomA  = "!a:example.com"
	roomB  = "!b:example.com"
)

func testConfig(f *fakesynapse.Server) config.Matrix {
	return config.Matrix{
		Identity:      config.Identity{UserID: bot, BridgeBots: []string{bridge}},
		HomeserverURL: f.URL, AccessToken: config.Secret(f.Token), DeviceID: f.DeviceID,
		SyncTimeout: time.Second, BackfillMaxEvents: 500,
	}
}

func newClient(t *testing.T, f *fakesynapse.Server) *Client {
	t.Helper()
	c, err := New(testConfig(f))
	if err != nil {
		t.Fatal(err)
	}
	c.SetBackoff(time.Millisecond)
	return c
}

func text(body string) map[string]any { return map[string]any{"msgtype": "m.text", "body": body} }

// fakeIntake allows the rooms in allow, refuses the senders in deny, and says what the real
// policy would for encrypted and infrastructure rooms and a paused one.
type fakeIntake struct {
	mu     sync.Mutex
	allow  map[string]bool
	deny   map[string]bool
	paused map[string]bool
	join   map[string]bool
	seen   []contract.Message
}

func newIntake(allow ...string) *fakeIntake {
	in := &fakeIntake{allow: map[string]bool{}, deny: map[string]bool{}, paused: map[string]bool{}, join: map[string]bool{}}
	for _, r := range allow {
		in.allow[r] = true
	}
	return in
}

func (i *fakeIntake) Decide(_ context.Context, _ pgx.Tx, _ *settings.Snapshot, room store.Room, m contract.Message) (contract.Verdict, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.seen = append(i.seen, m)
	switch {
	case room.Encrypted:
		return contract.Verdict{Status: "ignored", Reason: policy.RoomEncrypted}, nil
	case room.Kind != nil && *room.Kind == "infrastructure":
		return contract.Verdict{Status: "ignored", Reason: policy.RoomInfrastructure}, nil
	case i.deny[m.Sender]:
		return contract.Verdict{Status: "ignored", Reason: "denied: user"}, nil
	case !i.allow[room.RoomID]:
		return contract.Verdict{Status: "ignored", Reason: "not_allowed"}, nil
	case i.paused[room.RoomID]:
		return contract.Verdict{Status: "ignored", Reason: "paused"}, nil
	}
	return contract.Verdict{Status: "new", Mentioned: true}, nil
}

// AgentMaySend: the bot works in the allowed rooms that are not paused.
func (i *fakeIntake) AgentMaySend(_ context.Context, _ store.DB, _ *settings.Snapshot, roomID string) (string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.allow[roomID] || i.paused[roomID] {
		return "room_not_allowed", nil
	}
	return "", nil
}

func (i *fakeIntake) MayJoin(_ context.Context, _ store.DB, _ *settings.Snapshot, room store.Room) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.join[room.RoomID], nil
}

type metrics struct {
	mu      sync.Mutex
	synced  int
	foreign int
	inbound []string
}

func (m *metrics) Synced(time.Time) { m.mu.Lock(); m.synced++; m.mu.Unlock() }
func (m *metrics) ForeignPost()     { m.mu.Lock(); m.foreign++; m.mu.Unlock() }
func (m *metrics) Inbound(status, reason string) {
	m.mu.Lock()
	m.inbound = append(m.inbound, status+":"+reason)
	m.mu.Unlock()
}

type rig struct {
	t   *testing.T
	f   *fakesynapse.Server
	db  *pgxpool.Pool
	cfg *settings.Tables
	in  *fakeIntake
	met *metrics
	w   contract.Wake
	s   *Syncer
	log *strings.Builder
	slp []time.Duration
}

type lockedBuilder struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuilder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func newRig(t *testing.T, allow ...string) *rig {
	t.Helper()
	f := fakesynapse.New(t)
	db := storetest.New(t)
	values := settings.DefaultValues()
	values.Limits.Turns.MaxInboundChars = 100
	r := &rig{t: t, f: f, db: db, cfg: settingstest.Tables(t, db, values), in: newIntake(allow...), met: &metrics{}, w: contract.NewWake()}
	c := newClient(t, f)
	r.s = NewSyncer(c, db, r.cfg, r.in, r.w, r.met)
	lb := &lockedBuilder{}
	r.s.log = slog.New(slog.NewTextHandler(lb, nil))
	r.log = &lb.b
	r.s.sleep = func(_ context.Context, d time.Duration) error { r.slp = append(r.slp, d); return nil }
	return r
}

func (r *rig) once() {
	r.t.Helper()
	if err := r.s.Once(r.t.Context()); err != nil {
		r.t.Fatalf("Once: %v", err)
	}
}

// start puts the bot into roomA with alice and the first sync behind it.
func (r *rig) start(room string) {
	r.t.Helper()
	r.f.AddRoom(room, nil, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
}

func (r *rig) query(sql string, args ...any) []string {
	r.t.Helper()
	rows, err := r.db.Query(r.t.Context(), sql, args...)
	if err != nil {
		r.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) bodies() []string {
	return r.query("SELECT COALESCE(body, '<null>') FROM inbound ORDER BY id")
}

func contextCancelled() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx, cancel
}
