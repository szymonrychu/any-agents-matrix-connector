package history

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/tools"
)

const (
	bot      = "@bot:example.com"
	selfFB   = "@facebook_999:example.com"
	bridge   = "@facebookbot:example.com"
	alice    = "@facebook_1:example.com"
	bob      = "@facebook_2:example.com"
	dm       = "!dm:example.com"
	otherDM  = "!other:example.com"
	roomR    = "!r:example.com"
	botToken = "syt_crawl_test_token"
)

var t0 = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

func testIdentity() config.Identity {
	return config.Identity{
		UserID: bot, SelfIdentities: []string{selfFB}, BridgeBots: []string{bridge},
		PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`),
	}
}

func testValues() settings.Values {
	v := settings.DefaultValues()
	v.DefaultPolicy, v.GroupTrigger = "deny", "mention"
	v.Limits.History.CrawlMaxEvents, v.Limits.Turns.MaxInboundChars, v.Limits.History.RetentionDays = 2000, 8000, 30
	return v
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

type logbuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logbuf) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }
func (l *logbuf) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func exec(t *testing.T, db store.DB, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// failing makes Messages fail with the error set, and counts the calls.
type failing struct {
	contract.Matrix
	mu          sync.Mutex
	messagesErr error
	during      func() // runs while a call of Messages is on its way, after the page was read
	calls       []string
}

func (f *failing) Messages(ctx context.Context, roomID, from, dir string, limit int, types []string) (contract.Page, error) {
	f.mu.Lock()
	f.calls = append(f.calls, "messages "+roomID)
	err := f.messagesErr
	f.mu.Unlock()
	if err != nil {
		return contract.Page{}, err
	}
	page, err := f.Matrix.Messages(ctx, roomID, from, dir, limit, types)
	f.mu.Lock()
	during := f.during
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return page, err
}

func (f *failing) set(messages error) { f.mu.Lock(); f.messagesErr = messages; f.mu.Unlock() }

type crawlRig struct {
	t     *testing.T
	db    *pgxpool.Pool
	hs    *fakesynapse.Server
	mx    *failing
	c     *Crawler
	clock *clock
	logs  *logbuf
	id    config.Identity
	sets  *settings.Tables
}

func newCrawlRig(t *testing.T, edit ...func(*settings.Values)) *crawlRig {
	t.Helper()
	id, values := testIdentity(), testValues()
	for _, e := range edit {
		e(&values)
	}
	hs := fakesynapse.New(t)
	hs.UserID, hs.Token = bot, botToken
	cl, err := matrix.New(config.Matrix{Identity: id, HomeserverURL: hs.URL, AccessToken: config.Secret(botToken), DeviceID: hs.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500})
	if err != nil {
		t.Fatal(err)
	}
	cl.SetBackoff(time.Millisecond)
	r := &crawlRig{t: t, db: storetest.New(t), hs: hs, mx: &failing{Matrix: cl}, clock: &clock{at: t0}, logs: &logbuf{}, id: id}
	exec(t, r.db, "UPDATE sync_state SET next_batch = $1", "s1000000") // the sync has run
	r.sets = settingstest.Tables(t, r.db, values)
	r.c = NewCrawler(r.db, r.mx, id, r.sets)
	r.c.now = r.clock.now
	r.c.log = slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return r
}

func bridgeState() fakesynapse.Event {
	return fakesynapse.State("m.bridge", "fb-thread", "", map[string]any{"com.beeper.room_type.v2": "dm", "channel": map[string]any{"id": "t", "displayname": "A"}})
}

func text(body string) map[string]any { return map[string]any{"msgtype": "m.text", "body": body} }

// room makes a DM that the bot joined after the messages were posted, stores the room and binds it.
func (r *crawlRig) room(roomID string, senders map[string]string, bodies ...string) []string {
	r.t.Helper()
	r.hs.AddRoom(roomID, []fakesynapse.Event{bridgeState()}, map[string]string{bridge: "Facebook bridge", alice: "Alice", bob: "Bob"})
	var ids []string
	for _, b := range bodies {
		sender := alice
		if s, ok := senders[b]; ok {
			sender = s
		}
		ids = append(ids, r.hs.Post(roomID, sender, text(b)))
	}
	r.hs.SetMember(roomID, bot, "join", "bot")
	exec(r.t, r.db, "INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, 'dm', 'join', 2)", roomID)
	exec(r.t, r.db, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, $2, 'kagent/chat', 'agent', 1)", roomID, uuid.New())
	return ids
}

func (r *crawlRig) allow(roomID string) {
	r.t.Helper()
	if _, err := r.sets.AddRule(r.t.Context(), store.AccessRule{List: "allow", Kind: "room", Value: roomID}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *crawlRig) tick() error { r.t.Helper(); return r.c.tick(r.t.Context()) }

func (r *crawlRig) crawl(ticks ...int) {
	r.t.Helper()
	n := 20
	if len(ticks) > 0 {
		n = ticks[0]
	}
	for range n {
		if err := r.tick(); err != nil {
			r.t.Fatal(err)
		}
		if st := scalar[string](r.t, r.db, "SELECT status FROM history_crawls ORDER BY id LIMIT 1"); st == "done" || st == "failed" {
			return
		}
	}
	r.t.Fatal("crawl did not end")
}

type crawlState struct {
	Status, Reason string
	Events, Ins    int
	NotBefore      *time.Time
}

func (r *crawlRig) state() crawlState {
	r.t.Helper()
	var s crawlState
	var reason *string
	if err := r.db.QueryRow(r.t.Context(), "SELECT status, reason, events, inserted, not_before FROM history_crawls").Scan(&s.Status, &reason, &s.Events, &s.Ins, &s.NotBefore); err != nil {
		r.t.Fatal(err)
	}
	if reason != nil {
		s.Reason = *reason
	}
	return s
}

// rows lists "body|status|reason|source" of every inbound row, oldest event first.
func (r *crawlRig) rows() []string {
	r.t.Helper()
	rows, err := r.db.Query(r.t.Context(), "SELECT COALESCE(body, '<null>'), status, COALESCE(reason, ''), source FROM inbound ORDER BY origin_ts, id")
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b, st, re, so string
		if err := rows.Scan(&b, &st, &re, &so); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, strings.Join([]string{b, st, re, so}, "|"))
	}
	return out
}

// messageRequests lists the query strings of the /messages calls the server saw.
func (r *crawlRig) messageRequests() []string {
	var out []string
	for _, q := range r.hs.Requests() {
		if strings.HasSuffix(q.Path, "/messages") {
			out = append(out, q.Query)
		}
	}
	return out
}

// An agent client for tool tests: it reaches the real tool server, with the session as its bearer.

type fakeAuth struct{}

func (fakeAuth) Authenticate(r *http.Request) (contract.Caller, error) {
	id, err := uuid.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return contract.Caller{}, contract.ErrUnauthenticated
	}
	return contract.Caller{Agent: contract.AgentRef{Namespace: "kagent", Name: "chat"}, SessionID: id}, nil
}

type bearerTransport struct{ session uuid.UUID }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.session.String())
	return http.DefaultTransport.RoundTrip(r)
}

func agent(t *testing.T, mod contract.ToolModule, session uuid.UUID) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(tools.NewServer(fakeAuth{}, mod))
	t.Cleanup(srv.Close)
	transport := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{session}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client"}, nil).Connect(t.Context(), transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "chat_history", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func body(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

func decodePage(t *testing.T, res *mcp.CallToolResult) Page {
	t.Helper()
	if res.IsError {
		t.Fatalf("refused: %s", body(res))
	}
	var p Page
	if err := json.Unmarshal([]byte(body(res)), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func code(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("not refused: %s", body(res))
	}
	var out struct{ Code string }
	if err := json.Unmarshal([]byte(body(res)), &out); err != nil || out.Code == "" {
		t.Fatalf("refusal without a code: %q", body(res))
	}
	return out.Code
}

// Seeds of the three feed sources.

type mOpt struct {
	sender, name, text, status, reason, eventID, replyTo string
	noText                                               bool
	media                                                []any // kind, mime, size, name
}

func addM(t *testing.T, db store.DB, roomID string, at time.Time, o mOpt) int64 {
	t.Helper()
	if o.sender == "" {
		o.sender = alice
	}
	if o.status == "" {
		o.status = "handled"
	}
	if o.eventID == "" {
		o.eventID = "$in-" + uuid.NewString()
	}
	var text *string
	if !o.noText {
		s := o.text
		if s == "" {
			s = "hello"
		}
		text = &s
	}
	var kind, mime, mediaName, url *string
	var size *int64
	if o.media != nil {
		k, mi, n := o.media[0].(string), o.media[1].(string), o.media[3].(string)
		sz := int64(o.media[2].(int))
		kind, mime, mediaName, size = &k, &mi, &n, &sz
		u := "mxc://example.com/secret-media"
		url = &u
	}
	name := o.name
	if name == "" {
		name = "Alice A"
	}
	var reason, replyTo *string
	if o.reason != "" {
		reason = &o.reason
	}
	if o.replyTo != "" {
		replyTo = &o.replyTo
	}
	return scalar[int64](t, db, `INSERT INTO inbound (event_id, room_id, sender, sender_name, body, status, reason, origin_ts,
		reply_to_event_id, media_kind, media_url, media_mime, media_size, media_name)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id`,
		o.eventID, roomID, o.sender, name, text, o.status, reason, at, replyTo, kind, url, mime, size, mediaName)
}

func addS(t *testing.T, db store.DB, roomID string, at time.Time, kind, status string) int64 {
	t.Helper()
	text, key := "from agent", ""
	if kind == "reaction" {
		text, key = "", "+1"
	}
	var tx, ky *string
	if text != "" {
		tx = &text
	}
	if key != "" {
		ky = &key
	}
	return scalar[int64](t, db, `INSERT INTO sends (session_id, kind, room_id, text, key, status, created_at) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		uuid.New(), kind, roomID, tx, ky, status, at)
}

func addO(t *testing.T, db store.DB, roomID string, at time.Time, kind, body string) int64 {
	t.Helper()
	return scalar[int64](t, db, `INSERT INTO outbound (room_id, kind, body, txn_id, status, created_at) VALUES ($1,$2,$3,$4,'sent',$5) RETURNING id`,
		roomID, kind, body, "txn-"+uuid.NewString(), at)
}

func ts(seconds int) time.Time {
	return time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC).Add(time.Duration(seconds) * time.Second)
}

func ref(kind string, id int64) string { return fmt.Sprintf("%s%d", kind, id) }
