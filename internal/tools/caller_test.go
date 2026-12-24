package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract/contracttest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator/fakeoperator"
)

const (
	ns      = "sessions"
	bot     = "@bot:example.com"
	alice   = "@alice:example.com"
	mallory = "@mallory:example.com"
	roomA   = "!a:example.com"
	roomB   = "!b:example.com"
	token   = "tools-token"
)

type noMetrics struct{}

func (noMetrics) Synced(string, time.Time) {}
func (noMetrics) Inbound(string, string)   {}
func (noMetrics) Sent(string, string)      {}

type oneClient struct {
	m   contract.Matrix
	con contract.Connector
}

func (c oneClient) Matrix(string, string) (contract.Matrix, contract.Connector, bool) {
	return c.m, c.con, true
}

// clock is the time the chat tools see.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type world struct {
	t     *testing.T
	hs    *fakesynapse.Server
	op    *fakeoperator.Server
	dir   *contracttest.Directory
	clock *clock
	url   string
}

// newWorld has rooms a and b with sessions sa and sb in the pools pa and pb.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, hs: fakesynapse.New(t), op: fakeoperator.New(t), dir: &contracttest.Directory{},
		clock: &clock{at: time.Unix(1_700_000_099, 0)}}
	for _, r := range []struct{ name, roomID string }{{"a", roomA}, {"b", roomB}} {
		w.hs.AddRoom(r.roomID, nil, map[string]string{bot: "Bot", alice: "Alice Example", mallory: "Mallory Example"})
		w.dir.Put(contract.Room{Namespace: ns, Name: r.name, Connector: "c", RoomID: r.roomID, PoolRef: "p" + r.name})
		w.dir.SetToken(ns, "p"+r.name, "token-"+r.name)
		w.op.AddPool(ns, "p"+r.name, "token-"+r.name)
		w.op.AddSession(ns, "s"+r.name, "uid-"+r.name, "p"+r.name, "matrix/"+r.name)
	}
	con := contract.Connector{Namespace: ns, Name: "c", HomeserverURL: w.hs.URL, UserID: bot, AccessToken: config.Secret(w.hs.Token)}
	client, err := matrix.New(con)
	if err != nil {
		t.Fatal(err)
	}
	client.SetBackoff(time.Millisecond)
	module := NewChat(noMetrics{})
	module.(*chat).now = w.clock.now
	resolver := &Resolver{Directory: w.dir, Operator: operator.New(w.op.URL), Clients: oneClient{client, con}}
	srv := httptest.NewServer(NewServer(config.Secret(token), resolver, module))
	t.Cleanup(srv.Close)
	w.url = srv.URL + "/mcp"
	return w
}

type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (w *world) connect(h headers) *mcp.ClientSession {
	w.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := client.Connect(w.t.Context(), &mcp.StreamableClientTransport{
		Endpoint: w.url, HTTPClient: &http.Client{Transport: h}, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = s.Close() })
	return s
}

func login(session, uid string) headers {
	return headers{"Authorization": "Bearer " + token,
		"X-Aaso-Namespace": ns, "X-Aaso-Session": session, "X-Aaso-Session-Uid": uid}
}

func (w *world) as(name string) *mcp.ClientSession {
	return w.connect(login("s"+name, "uid-"+name))
}

func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// ok calls the tool, which must succeed, and reads its structured answer into out.
func ok(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res := call(t, s, tool, args)
	if res.IsError {
		t.Fatalf("%s: %s", tool, res.Content[0].(*mcp.TextContent).Text)
	}
	if out != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err == nil {
			err = json.Unmarshal(b, out)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return res
}

// refused calls the tool, which must be refused with the code, and returns the answer.
func refused(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any, code string) map[string]any {
	t.Helper()
	res := call(t, s, tool, args)
	text := res.Content[0].(*mcp.TextContent).Text
	var out map[string]any
	if !res.IsError || json.Unmarshal([]byte(text), &out) != nil || out["code"] != code {
		t.Fatalf("%s %v: got error=%v %.200s, want %s", tool, args, res.IsError, text, code)
	}
	return out
}

func text(body string) map[string]any { return map[string]any{"msgtype": "m.text", "body": body} }

func TestRoomsAreSeparate(t *testing.T) {
	w := newWorld(t)
	inA := w.hs.Post(roomA, alice, text("in a"))
	inB := w.hs.Post(roomB, alice, text("secret of b"))
	fileB := w.hs.Post(roomB, alice, map[string]any{"msgtype": "m.file", "body": "b.txt",
		"url": w.hs.PutMedia("example.com", "fileb", []byte("secret file of b"))})
	a := w.as("a")

	var sent struct{ EventIDs []string }
	ok(t, a, "matrix_send", map[string]any{"text": "from sa"}, &sent)
	var history historyOut
	ok(t, a, "matrix_history", nil, &history)
	var bodies []string
	for _, m := range history.Messages {
		bodies = append(bodies, m.Text)
	}
	if !slices.Equal(bodies, []string{"in a", "from sa"}) {
		t.Fatalf("history of a: %v", bodies)
	}

	ok(t, a, "matrix_react", map[string]any{"eventId": inA, "key": "👍"}, nil)
	fileA := w.hs.Post(roomA, alice, map[string]any{"msgtype": "m.file", "body": "a.txt",
		"url": w.hs.PutMedia("example.com", "filea", []byte("file of a"))})
	ok(t, a, "matrix_attachment", map[string]any{"eventId": fileA}, nil)

	refused(t, a, "matrix_send", map[string]any{"text": "x", "replyTo": inB}, "unknown_event")
	refused(t, a, "matrix_react", map[string]any{"eventId": inB, "key": "👍"}, "unknown_event")
	refused(t, a, "matrix_attachment", map[string]any{"eventId": fileB}, "unknown_event")
	refused(t, a, "matrix_history", map[string]any{"before": inB}, "unknown_event")

	w.op.AddSession(ns, "sx", "uid-x", "pa", "matrix/b")
	noUID := login("sa", "uid-a")
	delete(noUID, "X-Aaso-Session-Uid")
	for name, h := range map[string]headers{
		"the name of sb with the uid of sa": login("sb", "uid-a"),
		"no uid":                            noUID,
		"a key of b from the pool of a":     login("sx", "uid-x"),
	} {
		s := w.connect(h)
		t.Run(name, func(t *testing.T) {
			refused(t, s, "matrix_send", map[string]any{"text": "x"}, "unknown_session")
			refused(t, s, "matrix_history", nil, "unknown_session")
		})
	}

	w.op.AddSession(ns, "sc", "uid-c", "pa", "matrix/c")
	refused(t, w.as("c"), "matrix_send", map[string]any{"text": "x"}, "room_gone")
	w.op.Fail(http.StatusServiceUnavailable, 1)
	refused(t, a, "matrix_send", map[string]any{"text": "x"}, "unavailable")

	if got := w.hs.Sent(roomB); len(got) != 0 {
		t.Fatalf("sent into b: %v", got)
	}
	if got := w.hs.MediaDownloads(); !slices.Equal(got, []string{"filea"}) {
		t.Fatalf("downloaded: %v", got)
	}
}

func TestToolsAreListedWithoutASession(t *testing.T) {
	w := newWorld(t)
	res, err := w.connect(headers{"Authorization": "Bearer " + token}).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if want := []string{"matrix_attachment", "matrix_history", "matrix_react", "matrix_send"}; !slices.Equal(names, want) {
		t.Fatalf("tools %v", names)
	}

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, auth := range []string{"", "Bearer wrong", token} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, w.url, bytes.NewReader([]byte(body)))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%q: %d", strings.TrimPrefix(auth, "Bearer "), resp.StatusCode)
		}
	}
}
