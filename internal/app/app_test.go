package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/app"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator/fakeoperator"
)

const (
	bot       = "@bot:example.com"
	secondBot = "@bot:example.org"
	alice     = "@alice:example.com"
	wait      = 20 * time.Second
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

func TestMessageToAnswer(t *testing.T) {
	c := crdtest.New(t)
	op := fakeoperator.New(t)
	op.AddPool(c.Namespace, "chat", "chat-token")
	op.AddSession(c.Namespace, "s1", "uid-1", "chat", "matrix/owner")

	first := fakesynapse.New(t)
	first.AddRoom("!owner:example.com", nil, map[string]string{bot: "Bot", alice: "Alice Example"})
	second := fakesynapse.New(t)
	second.UserID = secondBot // another server name: the event ids of the two must differ
	second.AddRoom("!other:example.com", nil, map[string]string{secondBot: "Bot", alice: "Alice Example"})
	rotating := newRotatingToken(t, second, "bot-1")

	create(t, c,
		secret(c, "chat-token", "chat-token"),
		secret(c, "first-token", first.Token),
		owned(connector(c, "first", bot, first.URL), alice),
		room(c, "owner", "first", "!owner:example.com"),
	)

	toolsAddr, filesAddr, metricsAddr := freeAddr(t), freeAddr(t), freeAddr(t)
	cfg := config.Config{
		ShutdownGrace: 5 * time.Second, OperatorURL: op.URL, Namespaces: []string{c.Namespace},
		ToolsToken: "tools-token", FilesURL: "http://" + filesAddr,
		ToolsAddr: toolsAddr, FilesAddr: filesAddr, MetricsAddr: metricsAddr,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg, c.Config) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(wait):
			t.Error("Run did not end")
		}
	})
	eventually(t, "readyz", func() bool {
		status, _ := get("http://" + metricsAddr + "/readyz")
		return status == http.StatusOK
	})

	say(first, "!owner:example.com", "hello")
	eventually(t, "the message of an owner at the pool", func() bool {
		return posted(op, c.Namespace, "hello") && posted(op, c.Namespace, "Message of an owner: ")
	})

	session := connect(t, "http://"+toolsAddr+"/mcp", headers{
		"Authorization": "Bearer tools-token", "X-Aaso-Namespace": c.Namespace,
		"X-Aaso-Session": "s1", "X-Aaso-Session-Uid": "uid-1",
	})
	call(t, session, "matrix_send", map[string]any{"text": "done"})
	if !inRoom(first, "!owner:example.com", "m.text", "done") {
		t.Fatal("the answer is not in the room")
	}

	var file struct{ Command string }
	if err := json.Unmarshal([]byte(call(t, session, "matrix_send_file", map[string]any{"name": "a.txt"})), &file); err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(file.Command)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, words[len(words)-1], strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !inRoom(first, "!owner:example.com", "m.file", "a.txt") {
		t.Fatalf("upload: %d", res.StatusCode)
	}

	tok := secret(c, "second-token", "bot-1")
	other := room(c, "other", "second", "!other:example.com")
	create(t, c, tok, connector(c, "second", secondBot, rotating.url), other)
	say(second, "!other:example.com", "from the second")
	eventually(t, "the message of the second connector", func() bool {
		return posted(op, c.Namespace, "from the second") && posted(op, c.Namespace, "Message, not from an owner: ")
	})

	rotating.token.Store("bot-2")
	tok.Data["token"] = []byte("bot-2")
	if err := c.Client.Update(t.Context(), tok); err != nil {
		t.Fatal(err)
	}
	// Secrets are not watched: a change of an object makes the store read them now, not in 30 s.
	if err := c.Client.Patch(t.Context(), other, client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"trigger":"All","allowedSenders":["`+alice+`"]}}`))); err != nil {
		t.Fatal(err)
	}
	say(second, "!other:example.com", "after the new token")
	eventually(t, "the message after the new token", func() bool { return posted(op, c.Namespace, "after the new token") })

	series := `amc_sync_last_success_timestamp_seconds{connector="` + c.Namespace + `/second"}`
	synced := func() bool {
		_, body := get("http://" + metricsAddr + "/metrics")
		return strings.Contains(body, series)
	}
	eventually(t, series, synced)
	if err := c.Client.Delete(t.Context(), connector(c, "second", secondBot, rotating.url)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second connector to go", func() bool { return !synced() })

	// Changes of rooms and of other connectors left the loop of the first one alone.
	starts := 0
	for _, r := range first.Requests() {
		if strings.HasSuffix(r.Path, "/account/whoami") {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("the first loop started %d times", starts)
	}
}

// rotating is a homeserver whose only valid token can be replaced.
type rotating struct {
	url   string
	token atomic.Value
}

func newRotatingToken(t *testing.T, hs *fakesynapse.Server, token string) *rotating {
	t.Helper()
	target, err := url.Parse(hs.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := &rotating{}
	r.token.Store(token)
	proxy := &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		if p.In.Header.Get("Authorization") == "Bearer "+r.token.Load().(string) {
			p.Out.Header.Set("Authorization", "Bearer "+hs.Token)
		} else {
			p.Out.Header.Set("Authorization", "Bearer refused")
		}
	}}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	r.url = srv.URL
	return r
}

func meta(c *crdtest.Cluster, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: c.Namespace, Name: name}
}

func secret(c *crdtest.Cluster, name, token string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: meta(c, name), Data: map[string][]byte{"token": []byte(token)}}
}

func connector(c *crdtest.Cluster, name, userID, homeserver string) *v1alpha1.AgentMatrixConnector {
	return &v1alpha1.AgentMatrixConnector{ObjectMeta: meta(c, name), Spec: v1alpha1.AgentMatrixConnectorSpec{
		HomeserverURL: homeserver, UserID: userID,
		AccessTokenSecretRef: v1alpha1.SecretKeyRef{Name: name + "-token", Key: "token"},
	}}
}

func owned(c *v1alpha1.AgentMatrixConnector, owners ...string) *v1alpha1.AgentMatrixConnector {
	c.Spec.Owners = owners
	return c
}

func room(c *crdtest.Cluster, name, connector, roomID string) *v1alpha1.AgentMatrixRoom {
	return &v1alpha1.AgentMatrixRoom{ObjectMeta: meta(c, name), Spec: v1alpha1.AgentMatrixRoomSpec{
		ConnectorRef: v1alpha1.ObjectName(connector), PoolRef: "chat", RoomID: roomID,
	}}
}

func create(t *testing.T, c *crdtest.Cluster, objs ...client.Object) {
	t.Helper()
	for _, o := range objs {
		if err := c.Client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(wait); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("waited %s for %s", wait, what)
		}
	}
}

func get(address string) (int, string) {
	res, err := http.Get(address)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = res.Body.Close() }()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

// say posts a message that is newer than every object of the test.
func say(hs *fakesynapse.Server, roomID, body string) {
	hs.PostType(roomID, alice, "m.room.message", map[string]any{"msgtype": "m.text", "body": body}, time.Now().UnixMilli())
}

func posted(op *fakeoperator.Server, namespace, text string) bool {
	messages := op.Messages(namespace, "chat")
	return len(messages) > 0 && strings.Contains(messages[len(messages)-1].Text, text)
}

func inRoom(hs *fakesynapse.Server, roomID, msgtype, body string) bool {
	return slices.ContainsFunc(hs.Events(roomID), func(e fakesynapse.Event) bool {
		return e.Content["msgtype"] == msgtype && e.Content["body"] == body
	})
}

type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, endpoint string, h headers) *mcp.ClientSession {
	t.Helper()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: h}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// call runs a tool, which must succeed, and returns its text.
func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	if len(res.Content) > 0 {
		if c, ok := res.Content[0].(*mcp.TextContent); ok {
			text = c.Text
		}
	}
	if res.IsError {
		t.Fatalf("%s: %s", tool, text)
	}
	return text
}
