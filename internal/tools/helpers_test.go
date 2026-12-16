package tools_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/tools"
)

const (
	roomA  = "!a:example.com"
	roomB  = "!b:example.com"
	roomC  = "!c:example.com"
	roomD  = "!d:example.com"
	agentX = "ns/agent-x"
)

// fakeAuth maps a bearer token to a caller and remembers the Authorization value it saw.
type fakeAuth struct {
	mu      sync.Mutex
	callers map[string]contract.Caller
	seen    []string
	down    bool
}

func (a *fakeAuth) Authenticate(r *http.Request) (contract.Caller, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	h := r.Header.Get("Authorization")
	a.seen = append(a.seen, h)
	if a.down {
		return contract.Caller{}, contract.ErrUnavailable
	}
	c, ok := a.callers[strings.TrimPrefix(h, "Bearer ")]
	if !ok {
		return contract.Caller{}, contract.ErrUnauthenticated
	}
	return c, nil
}

// fakePolicy answers as the real rule: unknown and denied rooms are refused, a paused room too
// unless a run of it is open.
type fakePolicy struct {
	db   *pgxpool.Pool
	mu   sync.Mutex
	deny map[string]bool
}

func (p *fakePolicy) AgentMaySend(ctx context.Context, db store.DB, snap *settings.Snapshot, roomID string) (string, error) {
	p.mu.Lock()
	denied := p.deny[roomID]
	p.mu.Unlock()
	if denied {
		return "denied: room", nil
	}
	if _, err := store.RoomByID(ctx, db, roomID); err != nil {
		return "room_not_allowed", nil
	}
	if snap.Room(roomID).Paused {
		run, err := store.OpenRun(ctx, db, roomID)
		if err != nil {
			return "policy_error", err
		}
		if run == nil {
			return "room_paused", nil
		}
	}
	return "", nil
}

// fakeFiles claims the uploads a test made: it stores the send_files rows the real claim stores.
type fakeFiles struct {
	mu      sync.Mutex
	uploads map[uuid.UUID]store.SendFile // by upload id
	owner   map[uuid.UUID]uuid.UUID      // session of an upload
	claimed int
}

func (f *fakeFiles) Claim(ctx context.Context, tx pgx.Tx, _ *settings.Snapshot, c contract.Caller, _ string, sendID int64, ids []uuid.UUID) ([]store.SendFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.SendFile
	for n, id := range ids {
		up, ok := f.uploads[id]
		if !ok || f.owner[id] != c.SessionID {
			return nil, &contract.ToolError{Code: "file_not_found", Message: "no such file of this session"}
		}
		up.SendID, up.Position, up.UploadID = sendID, n, id
		if _, err := tx.Exec(ctx, `INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256, data)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, sendID, n, id, up.Name, up.Mime, up.Msgtype, up.Size, up.SHA256, up.Data); err != nil {
			return nil, err
		}
		out = append(out, up)
	}
	f.claimed += len(out)
	return out, nil
}

type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	auth   *fakeAuth
	policy *fakePolicy
	files  *fakeFiles
	wake   contract.Wake
	cfg    config.Tools
	sets   *settings.Tables
	srv    *httptest.Server
	agents map[string]contract.Caller
}

func testTools() config.Tools {
	return config.Tools{Identity: config.Identity{UserID: "@bot:example.com"}}
}

func testValues() settings.Values {
	v := settings.DefaultValues()
	v.Limits.Turns.ReplyChunkChars = 100
	v.Limits.Agent.SendsPerMinute = 20
	v.Limits.Agent.RoomChunksPerHour = 60
	v.Limits.Notes.MaxChars = 20000
	v.Limits.Notes.SectionMaxChars = 4000
	return v
}

func newWorld(t *testing.T, mutate ...func(*settings.Values)) *world {
	t.Helper()
	return newWorldWith(t, testTools(), mutate...)
}

func newWorldWith(t *testing.T, cfg config.Tools, mutate ...func(*settings.Values)) *world {
	t.Helper()
	values := testValues()
	for _, m := range mutate {
		m(&values)
	}
	pool := storetest.New(t)
	w := &world{
		t: t, pool: pool, auth: &fakeAuth{callers: map[string]contract.Caller{}},
		policy: &fakePolicy{db: pool, deny: map[string]bool{}},
		files:  &fakeFiles{uploads: map[uuid.UUID]store.SendFile{}, owner: map[uuid.UUID]uuid.UUID{}},
		wake:   contract.NewWake(), cfg: cfg, sets: settingstest.Tables(t, pool, values), agents: map[string]contract.Caller{},
	}
	chat := tools.NewChat(pool, cfg, w.sets, w.policy, w.files, w.wake)
	w.srv = httptest.NewServer(tools.NewServer(w.auth, chat))
	t.Cleanup(w.srv.Close)
	return w
}

// session makes a caller with the token and returns its session id.
func (w *world) session(token string) uuid.UUID {
	w.t.Helper()
	id := uuid.New()
	ref, _ := contract.ParseAgentRef(agentX)
	w.auth.callers[token] = contract.Caller{Agent: ref, SessionID: id}
	return id
}

func (w *world) room(id, kind, name string, p store.RoomSettingsPatch) {
	w.t.Helper()
	info := &store.RoomInfo{Kind: kind, Name: name}
	if err := store.UpsertRoom(w.t.Context(), w.pool, store.RoomUpsert{RoomID: id, Membership: "join", Info: info, At: time.Now()}); err != nil {
		w.t.Fatal(err)
	}
	if err := w.sets.PatchRoom(w.t.Context(), id, p, nil); err != nil {
		w.t.Fatal(err)
	}
}

func on(v bool) store.Opt[bool] { return store.Put(v) }

// bind makes the session the one of the room, as an answered chat does.
func (w *world) bind(roomID string, session uuid.UUID) {
	w.t.Helper()
	_, err := w.pool.Exec(w.t.Context(), "INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ($1, $2, $3, 'inbound', 1)", roomID, session, agentX)
	if err != nil {
		w.t.Fatal(err)
	}
}

// inbound stores a message of a person and returns its reference m<n> and event id.
func (w *world) inbound(roomID string) (ref, eventID string) {
	w.t.Helper()
	eventID = "$" + uuid.NewString()
	_, err := store.InsertInbound(w.t.Context(), w.pool, store.NewInbound{
		Message: store.Message{EventID: eventID, RoomID: roomID, Sender: "@alice:example.com", Body: "hi", At: time.Now()},
		Status:  "new",
	})
	if err != nil {
		w.t.Fatal(err)
	}
	var id int64
	if err := w.pool.QueryRow(w.t.Context(), "SELECT id FROM inbound WHERE event_id = $1", eventID).Scan(&id); err != nil {
		w.t.Fatal(err)
	}
	return "m" + itoa(id), eventID
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// run stores a run of the session in the room.
func (w *world) run(roomID string, session uuid.UUID, status, reason string) {
	w.t.Helper()
	var r any
	if reason != "" {
		r = reason
	}
	_, err := w.pool.Exec(w.t.Context(), `INSERT INTO runs (room_id, agent, kind, status, reason, session_id, finished_at)
		VALUES ($1, $2, 'first', $3, $4, $5, CASE WHEN $3 IN ('done', 'failed') THEN now() END)`, roomID, agentX, status, r, session)
	if err != nil {
		w.t.Fatal(err)
	}
}

// sentSend stores a sent send of the session and returns its reference.
func (w *world) sentSend(roomID string, session uuid.UUID) (ref, eventID string) {
	w.t.Helper()
	eventID = "$" + uuid.NewString()
	var id int64
	err := w.pool.QueryRow(w.t.Context(), `INSERT INTO sends (session_id, agent, kind, room_id, text, event_id, status, sent_at)
		VALUES ($1, $2, 'message', $3, 'earlier', $4, 'sent', now()) RETURNING id`, session, agentX, roomID, eventID).Scan(&id)
	if err != nil {
		w.t.Fatal(err)
	}
	return "s" + itoa(id), eventID
}

type answer struct {
	IsError bool
	Code    string
	Message string
	Data    map[string]any
	Text    string
}

// call runs a tool as the holder of the token.
func (w *world) call(token, tool string, args map[string]any) answer {
	w.t.Helper()
	res, err := w.rawCall(token, tool, args)
	if err != nil {
		w.t.Fatalf("%s: %v", tool, err)
	}
	a := answer{IsError: res.IsError}
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok {
			a.Text = tc.Text
		}
	}
	a.Data = map[string]any{}
	if res.IsError {
		_ = json.Unmarshal([]byte(a.Text), &a.Data)
		a.Code, _ = a.Data["code"].(string)
		a.Message, _ = a.Data["message"].(string)
		return a
	}
	_ = json.Unmarshal([]byte(a.Text), &a.Data) // plain numbers: float64
	return a
}

func (w *world) rawCall(token, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	return w.rawCallCtx(w.t.Context(), token, tool, args)
}

func (w *world) rawCallCtx(ctx context.Context, token, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	client := &http.Client{Transport: bearer{token, http.DefaultTransport}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: w.srv.URL + "/mcp", HTTPClient: client, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cs.Close() }()
	return cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.next.RoundTrip(r)
}

func (w *world) count(table string) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *world) stored(query string, args ...any) []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), query, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func str(m map[string]any, key string) string { s, _ := m[key].(string); return s }

type configTools = settings.Values

// upload registers a file of the session for the fake claim and returns its id.
func (w *world) upload(session uuid.UUID, name string) string {
	w.t.Helper()
	id := uuid.New()
	w.files.uploads[id] = store.SendFile{Name: name, Mime: "text/plain", Msgtype: "m.file", Size: 5, SHA256: strings.Repeat("0", 64), Data: []byte("hello")}
	w.files.owner[id] = session
	return id.String()
}
