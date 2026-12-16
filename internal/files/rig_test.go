package files

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"math/rand"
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
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/tools"
)

const (
	botID  = "@bot:example.com"
	roomA  = "!a:example.com"
	roomB  = "!b:example.com"
	alice  = "@alice:example.com"
	public = "https://tools.example.com"
)

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// clock is a settable time.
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

type logs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.Write(p) }
func (l *logs) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.buf.String() }

type rig struct {
	t     *testing.T
	db    *pgxpool.Pool
	hs    *fakesynapse.Server
	f     *Files
	clock *clock
	logs  *logs
	cfg   config.Files
	vals  settings.Values
	sets  *settings.Tables
	http  *httptest.Server
}

// fakeAuth is the Authenticator of the tests: the bearer is the session id.
type fakeAuth struct{}

func (fakeAuth) Authenticate(r *http.Request) (contract.Caller, error) {
	id, err := uuid.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if err != nil {
		return contract.Caller{}, contract.ErrUnauthenticated
	}
	return contract.Caller{Agent: contract.AgentRef{Namespace: "kagent", Name: "chat"}, SessionID: id}, nil
}

// bearerTransport sends the session as the bearer of every request.
type bearerTransport struct{ session uuid.UUID }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.session.String())
	return http.DefaultTransport.RoundTrip(r)
}

func defaultConfig() config.Files {
	return config.Files{Identity: config.Identity{UserID: botID}, PublicURL: public, InlineMaxBytes: 5242880}
}

func defaultValues() settings.Values {
	v := settings.DefaultValues()
	v.Limits.InboundMedia = settings.InboundMediaLimits{MaxBytes: 26214400, ImageMaxEdge: 2576, ImageMaxPixels: 16000000, AttachMaxBytes: 6291456}
	v.Limits.Agent.FilesPerSend, v.Limits.Agent.ImageMaxBytes, v.Limits.Agent.FileMaxBytes = 4, 8000000, 25000000
	v.Limits.Agent.RoomFileBytesPerHour, v.Limits.Agent.AttachmentRequestsPer10Minutes = 209715200, 10
	return v
}

// tune changes the settings of a rig: the file settings of the service and the values of the
// connector.
type tune func(*config.Files, *settings.Values)

func newRig(t *testing.T, edit ...tune) *rig {
	t.Helper()
	cfg, vals := defaultConfig(), defaultValues()
	for _, e := range edit {
		e(&cfg, &vals)
	}
	hs := fakesynapse.New(t)
	hs.UserID = botID
	mcfg := config.Matrix{Identity: cfg.Identity, HomeserverURL: hs.URL, AccessToken: config.Secret(hs.Token), DeviceID: hs.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500}
	mx, err := matrix.New(mcfg)
	if err != nil {
		t.Fatal(err)
	}
	mx.SetBackoff(time.Millisecond)
	db := storetest.New(t)
	r := &rig{t: t, db: db, hs: hs, clock: &clock{at: t0}, logs: &logs{}, cfg: cfg, vals: vals, sets: settingstest.Tables(t, db, vals)}
	r.f = New(db, mx, cfg, r.sets)
	r.f.now = r.clock.now
	r.f.log = slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.http = httptest.NewServer(tools.NewServer(fakeAuth{}, r.f))
	t.Cleanup(r.http.Close)
	return r
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(r.t.Context(), sql, args...); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
}

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// session binds a new session to the room; the room may take files.
func (r *rig) session(roomID string, mayFiles bool) uuid.UUID {
	r.t.Helper()
	id := uuid.New()
	r.exec("INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, $2, 'kagent/chat', 'agent', 1)", roomID, id)
	r.patch(roomID, store.RoomSettingsPatch{AgentsMaySendFiles: store.Put(mayFiles)})
	return id
}

// patch changes the settings of a room.
func (r *rig) patch(roomID string, p store.RoomSettingsPatch) {
	r.t.Helper()
	if err := r.sets.PatchRoom(r.t.Context(), roomID, p, nil); err != nil {
		r.t.Fatal(err)
	}
}

// agent connects an MCP client of the session to the tool server, the way an agent reaches it.
func (r *rig) agent(session uuid.UUID) *mcp.ClientSession {
	r.t.Helper()
	transport := &mcp.StreamableClientTransport{Endpoint: r.http.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport{session}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client"}, nil).Connect(r.t.Context(), transport, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			return tc.Text
		}
	}
	return ""
}

// ok decodes the answer of a successful call.
func ok(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool refused: %s", text(res))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text(res)), &out); err != nil {
		t.Fatalf("answer is not JSON: %q", text(res))
	}
	return out
}

// refusal returns the code and the details of a refused call.
func refusal(t *testing.T, res *mcp.CallToolResult) (string, map[string]any) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("tool did not refuse: %s", text(res))
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text(res)), &out); err != nil {
		t.Fatalf("refusal is not JSON: %q", text(res))
	}
	code, _ := out["code"].(string)
	return code, out
}

func (r *rig) do(method, url, bearer string, body io.Reader) *http.Response {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), method, url, body)
	if err != nil {
		r.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// local turns the public address of an answer into the one of the test server.
func (r *rig) local(url string) string {
	r.t.Helper()
	path, ok := strings.CutPrefix(url, public)
	if !ok {
		r.t.Fatalf("address %q is not under the public url", url)
	}
	return r.http.URL + path
}

func (r *rig) put(url string, session uuid.UUID, body []byte) *http.Response {
	return r.do(http.MethodPut, r.local(url), session.String(), bytes.NewReader(body))
}

func (r *rig) get(url string, session uuid.UUID) *http.Response {
	return r.do(http.MethodGet, r.local(url), session.String(), nil)
}

func readAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// upload asks chat_upload for an address.
func (r *rig) upload(cs *mcp.ClientSession, name string, size int) (id, url string) {
	r.t.Helper()
	out := ok(r.t, call(r.t, cs, "chat_upload", map[string]any{"name": name, "size": size}))
	return out["file_id"].(string), out["url"].(string)
}

// Test files. They are made in memory.

func noiseJPEG(w, h, quality int, seed int64) []byte {
	rng := rand.New(rand.NewSource(seed))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(rng.Intn(256)), byte(rng.Intn(256)), byte(rng.Intn(256)), 255
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func gradientJPEG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{byte(x * 255 / w), byte(y * 255 / h), 90, 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, nil); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// withExif puts an APP1 Exif segment after the SOI marker of a JPEG.
func withExif(jpg []byte) []byte {
	payload := append([]byte("Exif\x00\x00"), []byte("SECRET-GPS-MARKER")...)
	seg := append([]byte{0xff, 0xe1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}, payload...)
	return append(append(append([]byte{}, jpg[:2]...), seg...), jpg[2:]...)
}

func pdf(n int) []byte { return append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("0"), n)...) }

// Inbound rows.

type row struct {
	room, sender, kind, mime, name, reason string
	url                                    *string
	size                                   int64
}

func (r *rig) message(o row) int64 {
	r.t.Helper()
	if o.room == "" {
		o.room = roomA
	}
	if o.sender == "" {
		o.sender = alice
	}
	status := "handled"
	var reason *string
	if o.reason != "" {
		status, reason = "ignored", &o.reason
	}
	var kind, mime, name *string
	var size *int64
	if o.kind != "" {
		kind, mime, name = &o.kind, &o.mime, &o.name
		if o.size != 0 {
			size = &o.size
		}
	}
	return scalar[int64](r.t, r.db, `INSERT INTO inbound (event_id, room_id, sender, body, status, reason, origin_ts, media_kind, media_url, media_mime, media_size, media_name)
		VALUES ($1, $2, $3, 'caption', $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		"$"+uuid.NewString(), o.room, o.sender, status, reason, t0, kind, o.url, mime, size, name)
}

func (r *rig) mediaRow(data []byte, kind, mime, name string) int64 {
	r.t.Helper()
	mxc := r.hs.PutMedia("example.com", "m"+strings.ReplaceAll(uuid.NewString(), "-", ""), data)
	return r.message(row{kind: kind, mime: mime, name: name, url: &mxc})
}

func claim(t *testing.T, r *rig, session uuid.UUID, roomID string, sendID int64, ids ...string) ([]store.SendFile, error) {
	t.Helper()
	var parsed []uuid.UUID
	for _, s := range ids {
		parsed = append(parsed, uuid.MustParse(s))
	}
	var out []store.SendFile
	snap, err := r.sets.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(t.Context(), r.db, func(tx pgx.Tx) error {
		var err error
		out, err = r.f.Claim(t.Context(), tx, snap, contract.Caller{SessionID: session}, roomID, sendID, parsed)
		return err
	})
	return out, err
}

func (r *rig) newSend(session uuid.UUID, roomID string) int64 {
	r.t.Helper()
	return scalar[int64](r.t, r.db, "INSERT INTO sends (session_id, kind, room_id, text, status) VALUES ($1, 'message', $2, 'x', 'queued') RETURNING id", session, roomID)
}
