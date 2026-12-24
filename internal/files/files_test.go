package files

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract/contracttest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/metrics"
)

const (
	alice  = "@alice:example.com"
	roomID = "!a:example.com"
	chunk  = 64 << 10
)

type clients struct {
	m   contract.Matrix
	con contract.Connector
}

func (c clients) Matrix(string, string) (contract.Matrix, contract.Connector, bool) {
	return c.m, c.con, true
}

type env struct {
	f      *Files
	fake   *fakesynapse.Server
	dir    *contracttest.Directory
	room   contract.Room
	cl     clients
	url    string // of the upload port
	asked  string // the event a reply answers
	client *mcp.ClientSession
}

func newEnv(t *testing.T) *env {
	t.Helper()
	fake := fakesynapse.New(t)
	fake.AddRoom(roomID, nil, map[string]string{fake.UserID: "Bot", alice: "Alice Example"})
	con := contract.Connector{Namespace: "ns", Name: "chat", HomeserverURL: fake.URL, UserID: fake.UserID, AccessToken: config.Secret(fake.Token)}
	mx, err := matrix.New(con)
	if err != nil {
		t.Fatal(err)
	}
	mx.SetBackoff(time.Millisecond)
	e := &env{fake: fake, dir: &contracttest.Directory{}, cl: clients{mx, con}}
	e.room = contract.Room{Namespace: "ns", Name: "family", Connector: "chat", RoomID: roomID}
	e.dir.Put(e.room)
	e.asked = fake.Post(roomID, alice, map[string]any{"msgtype": "m.text", "body": "send it"})

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.f = New(srv.URL, e.dir, e.cl, metrics.New())
	mux.Handle("/", e.f.Handler())

	ms := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	ms.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			return next(contract.WithTarget(ctx, contract.Target{Namespace: "ns", Session: "s", UID: "u", Room: e.room, Connector: con, Matrix: mx}), method, req)
		}
	})
	e.f.Register(ms)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := ms.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	e.client, err = mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "0"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.client.Close() })
	return e
}

type toolAnswer struct {
	Command   string    `json:"command"`
	ExpiresAt time.Time `json:"expiresAt"`
	MaxBytes  int64     `json:"maxBytes"`
}

// address calls matrix_send_file and returns the address of its command.
func (e *env) address(t *testing.T, args map[string]any) (string, toolAnswer) {
	t.Helper()
	res, err := e.client.CallTool(t.Context(), &mcp.CallToolParams{Name: "matrix_send_file", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatal(text)
	}
	var out toolAnswer
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	url, ok := strings.CutPrefix(out.Command, "curl -sS --fail-with-body -T <file> ")
	if !ok || !strings.HasPrefix(url, e.url+"/files/") {
		t.Fatalf("command %q", out.Command)
	}
	return url, out
}

type putResult struct {
	EventID  string `json:"eventId"`
	Code     string `json:"code"`
	MaxBytes int64  `json:"maxBytes"`
}

func put(t *testing.T, url string, body io.Reader, size int64) (int, putResult) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = size
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out putResult
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, out
}

func putBytes(t *testing.T, url string, data []byte) (int, putResult) {
	t.Helper()
	return put(t, url, bytes.NewReader(data), int64(len(data)))
}

func pdf(size int) []byte {
	return append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte{'x'}, size-9)...)
}

func (e *env) nothingSent(t *testing.T) {
	t.Helper()
	if sent, up := e.fake.Sent(roomID), e.fake.Uploads(); len(sent) != 0 || len(up) != 0 {
		t.Fatalf("sent %d events, %d uploads", len(sent), len(up))
	}
}

func wait(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timeout: " + what)
		}
	}
}

func TestSendFile(t *testing.T) {
	e := newEnv(t)
	url, tool := e.address(t, map[string]any{"name": "/tmp/bill may.pdf", "text": "the bill", "replyTo": e.asked})
	if tool.MaxBytes != 52428800 || time.Until(tool.ExpiresAt) < 9*time.Minute {
		t.Fatalf("tool answer %+v", tool)
	}
	data := pdf(3 * chunk)
	status, got := putBytes(t, url, data)
	if status != http.StatusOK {
		t.Fatal(status, got)
	}
	sent := e.fake.Sent(roomID)
	if len(sent) != 2 {
		t.Fatalf("sent %+v", sent)
	}
	text, file := sent[0].Content, sent[1].Content
	relates, _ := json.Marshal(text["m.relates_to"])
	if text["body"] != "the bill" || !strings.Contains(string(relates), e.asked) {
		t.Fatalf("text %v", text)
	}
	info := file["info"].(map[string]any)
	if file["msgtype"] != "m.file" || file["body"] != "bill_may.pdf" || info["mimetype"] != "application/pdf" ||
		info["size"] != float64(len(data)) || file["m.relates_to"] != nil || got.EventID != sent[1].EventID {
		t.Fatalf("file %v, answer %v", file, got)
	}
	if up := e.fake.Uploads(); len(up) != 1 || !bytes.Equal(up[0].Data, data) || up[0].ContentType != "application/pdf" {
		t.Fatal("upload differs")
	}
}

func TestUploadIsNotHeld(t *testing.T) {
	e := newEnv(t)
	url, _ := e.address(t, map[string]any{"name": "big.pdf"})
	r, w := io.Pipe()
	status := make(chan int, 1)
	go func() {
		s, _ := put(t, url, r, 4*chunk)
		status <- s
	}()
	data := pdf(4 * chunk)
	for i := range 2 {
		if _, err := w.Write(data[i*chunk : (i+1)*chunk]); err != nil {
			t.Fatal(err)
		}
	}
	wait(t, "bytes at the server before the end", func() bool { return e.fake.UploadedBytes() >= chunk })
	if _, err := w.Write(data[2*chunk:]); err != nil {
		t.Fatal(err)
	}
	if s := <-status; s != http.StatusOK {
		t.Fatal(s)
	}
}

func TestAddressWorksOnce(t *testing.T) {
	e := newEnv(t)
	url, _ := e.address(t, map[string]any{"name": "a.pdf", "text": "once"})
	_, first := putBytes(t, url, pdf(100))
	status, second := putBytes(t, url, pdf(100))
	if status != http.StatusOK || first.EventID == "" || second.EventID != first.EventID {
		t.Fatal(status, first, second)
	}
	if sent, up := e.fake.Sent(roomID), e.fake.Uploads(); len(sent) != 2 || len(up) != 1 {
		t.Fatalf("sent %d events, %d uploads", len(sent), len(up))
	}
}

func TestBadAddresses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(*env, string) string
		status int
		code   string
	}{
		{"11 minutes later", func(e *env, url string) string {
			e.f.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
			return url
		}, http.StatusGone, "expired"},
		{"one changed character", func(_ *env, url string) string {
			i, c := len(url)-10, "A"
			if url[i] == 'A' {
				c = "B"
			}
			return url[:i] + c + url[i+1:]
		}, http.StatusForbidden, "bad_address"},
		{"signed by another Files", func(e *env, url string) string {
			_, token, _ := strings.Cut(url, "/files/")
			a, err := e.f.open(token)
			if err != nil {
				panic(err)
			}
			return e.url + "/files/" + New(e.url, e.dir, e.cl, metrics.New()).sign(a)
		}, http.StatusForbidden, "bad_address"},
		{"room object deleted", func(e *env, url string) string {
			e.dir.Delete("ns", "family")
			return url
		}, http.StatusGone, "room_gone"},
		{"room object names another room", func(e *env, url string) string {
			r := e.room
			r.RoomID = "!b:example.com"
			e.dir.Put(r)
			return url
		}, http.StatusGone, "room_gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			url, _ := e.address(t, map[string]any{"name": "a.pdf", "text": "no"})
			status, got := putBytes(t, tc.break_(e, url), pdf(100))
			if status != tc.status || got.Code != tc.code {
				t.Fatal(status, got)
			}
			e.nothingSent(t)
		})
	}
}

func TestFileAboveTheLimit(t *testing.T) {
	e := newEnv(t)
	e.fake.SetUploadSize(100)
	url, tool := e.address(t, map[string]any{"name": "a.pdf"})
	status, got := putBytes(t, url, pdf(101))
	if status != http.StatusRequestEntityTooLarge || got.Code != "too_large" || got.MaxBytes != 100 || tool.MaxBytes != 100 {
		t.Fatal(status, got, tool)
	}
	e.nothingSent(t)
}

func TestCutUploadPostsNothingAndCanBeRepeated(t *testing.T) {
	e := newEnv(t)
	url, _ := e.address(t, map[string]any{"name": "a.pdf", "text": "whole"})
	data := pdf(4 * chunk)
	host := strings.TrimPrefix(e.url, "http://")
	conn, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\n%s", strings.TrimPrefix(url, e.url), host, len(data), data[:2*chunk])
	if err != nil {
		t.Fatal(err)
	}
	wait(t, "the half at the server", func() bool { return e.fake.UploadedBytes() >= chunk })
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	var status int
	wait(t, "the address to be free", func() bool {
		status, _ = putBytes(t, url, data)
		return status != http.StatusConflict
	})
	if status != http.StatusOK {
		t.Fatal(status)
	}
	if sent, up := e.fake.Sent(roomID), e.fake.Uploads(); len(sent) != 2 || len(up) != 1 || len(up[0].Data) != len(data) {
		t.Fatalf("sent %d events, %d uploads", len(sent), len(up))
	}
}
