package files

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/outbox"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/tools"
)

type allowAll struct{}

func (allowAll) AgentMaySend(context.Context, store.DB, *settings.Snapshot, string) (string, error) {
	return "", nil
}

type noMetrics struct{}

func (noMetrics) Sent(string) {}

type tokenTransport struct{ token string }

func (b tokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// The whole path of a file: the real tool server with the authentication of kagent (fake
// controller), chat_upload, PUT, chat_send with the file id, the outbox, the fake homeserver.
func TestFileFromAgentToRoom(t *testing.T) {
	const audience = "kagent-matrix-connector"
	ctx := t.Context()
	pool := storetest.New(t)
	ref := contract.AgentRef{Namespace: "agents", Name: "chat"}

	fk := fakekagent.New(t)
	kc, err := kagent.New(config.Kagent{URL: fk.URL, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner-1", SendTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.Close() })
	own, err := kc.CreateSession(ctx, ref, uuid.NewString(), "room")
	if err != nil {
		t.Fatal(err)
	}
	other, err := kc.CreateSession(ctx, ref, uuid.NewString(), "room")
	if err != nil {
		t.Fatal(err)
	}
	jwt := func(s uuid.UUID) string { return fk.ActorJWT(s, audience, "kagent-agent-info") }

	hs := fakesynapse.New(t)
	hs.AddRoom(roomA, nil, map[string]string{hs.UserID: "Bot", alice: "Alice"})
	mx, err := matrix.New(config.Matrix{Identity: config.Identity{UserID: hs.UserID}, HomeserverURL: hs.URL, AccessToken: config.Secret(hs.Token),
		DeviceID: hs.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500})
	if err != nil {
		t.Fatal(err)
	}
	mx.SetBackoff(time.Millisecond)

	cfg := defaultConfig()
	cfg.UserID = hs.UserID
	if err := store.UpsertRoom(ctx, pool, store.RoomUpsert{RoomID: roomA, Membership: "join", Info: &store.RoomInfo{Kind: "dm", Name: "A"}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	vals := defaultValues()
	vals.Limits.Turns.ReplyChunkChars, vals.Limits.Agent.SendsPerMinute, vals.Limits.Agent.RoomChunksPerHour = 100, 20, 60
	vals.Limits.Notes.MaxChars, vals.Limits.Notes.SectionMaxChars = 20000, 4000
	sets := settingstest.Tables(t, pool, vals)
	if err := sets.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMaySendFiles: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ($1, $2, 'agents/chat', 'inbound', 1)", roomA, own); err != nil {
		t.Fatal(err)
	}

	f := New(pool, mx, cfg, sets)
	chat := tools.NewChat(pool, config.Tools{Identity: cfg.Identity}, sets,
		allowAll{}, f, contract.NewWake())
	srv := httptest.NewServer(tools.NewServer(kagent.NewAuthenticator(kc, audience), chat, f))
	t.Cleanup(srv.Close)
	cfg.PublicURL = srv.URL
	f.cfg.PublicURL = srv.URL

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: tokenTransport{jwt(own)}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	body := []byte("file of the agent")
	up := ok(t, call(t, cs, "chat_upload", map[string]any{"name": "note.txt", "size": len(body)}))
	address, id := up["url"].(string), up["file_id"].(string)

	put := func(authorization string) int {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(body))
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := put(""); got != http.StatusUnauthorized {
		t.Errorf("PUT without a header = %d, want 401", got)
	}
	if got := put("Bearer " + jwt(other)); got != http.StatusNotFound {
		t.Errorf("PUT with the login of another session = %d, want 404", got)
	}
	if got := put("Bearer " + jwt(own)); got != http.StatusOK {
		t.Fatalf("PUT with the own login = %d, want 200 (the other session must not have used the address)", got)
	}

	ok(t, call(t, cs, "chat_send", map[string]any{"file_ids": []string{id}}))
	for range 2 { // posted once, however often the outbox runs
		ob, err := outbox.New(pool, mx, sets, allowAll{}, contract.NewWake(), noMetrics{}, hs.UserID)
		if err != nil {
			t.Fatal(err)
		}
		if err := ob.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	events := hs.Sent(roomA)
	if len(events) != 1 || events[0].Content["body"] != "note.txt" || events[0].Content["msgtype"] != "m.file" {
		t.Fatalf("sent = %+v, want one m.file named note.txt", events)
	}
	if uploads := hs.Uploads(); len(uploads) != 1 || !bytes.Equal(uploads[0].Data, body) || uploads[0].ContentType != "text/plain" {
		t.Errorf("uploads to the homeserver = %+v", uploads)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM send_files WHERE data IS NOT NULL"); n != 0 {
		t.Errorf("%d files keep their bytes after the send", n)
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM uploads"); n != 0 {
		t.Errorf("%d uploads left", n)
	}
	if st := scalar[string](t, pool, "SELECT status FROM sends"); st != "sent" {
		t.Errorf("send status = %s", st)
	}
}
