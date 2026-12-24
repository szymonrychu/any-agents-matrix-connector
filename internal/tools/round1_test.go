package tools_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/outbox"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/tools"
)

// A session without a room learns nothing about the rooms of others: a message of another room
// is bad_reference in every state, also when it does not exist.
func TestMasksReferencesOfOtherRooms(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	other := w.session("b")
	open(w, roomD)
	w.room(roomA, "dm", "paused", store.RoomSettingsPatch{Paused: on(true), AgentsMayInitiate: on(true)})
	w.room(roomB, "dm", "denied", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	w.room(roomC, "dm", "bound", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	w.bind(roomC, other)
	w.policy.deny[roomB] = true
	refs := map[string]string{"unknown id": "m999999"}
	refs["paused"], _ = w.inbound(roomA)
	refs["denied"], _ = w.inbound(roomB)
	refs["bound"], _ = w.inbound(roomC)
	for name, ref := range refs {
		t.Run(name, func(t *testing.T) {
			refused(t, w.call("a", "chat_react", map[string]any{"to": ref, "key": "\U0001f44d"}), "bad_reference")
			refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "reply_to": ref, "room_id": roomD}), "bad_reference")
		})
	}
	// A room the session named itself keeps its own refusals.
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomA}), "room_paused")
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomB}), "room_not_allowed")
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomC}), "room_bound")
	if w.count("sends")+w.count("outbound") != 0 {
		t.Error("a refusal stored something")
	}
}

// Refusals that are about the session itself are not masked.
func TestReactionKeepsRefusalsAboutTheSession(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	open(w, roomD)
	m, _ := w.inbound(roomD)
	w.run(roomD, session, "failed", "timeout")
	refused(t, w.call("a", "chat_react", map[string]any{"to": m, "key": "\U0001f44d"}), "turn_ended")
}

func TestSend_SameFilesReturnTheExistingSend(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{AgentsMaySendFiles: on(true)})
	w.bind(roomA, session)
	one := w.upload(session, "one.txt")
	first := queued(t, w.call("a", "chat_send", map[string]any{"text": "with a file", "file_ids": []string{one}}))
	// The same upload again, and the same file as a new upload.
	for _, id := range []string{one, w.upload(session, "one.txt")} {
		a := w.call("a", "chat_send", map[string]any{"text": "with a file", "file_ids": []string{id}})
		if a.IsError || str(a.Data, "id") != first {
			t.Errorf("repeat = %+v, want %s", a, first)
		}
	}
	if w.count("sends") != 1 || w.count("outbound") != 2 {
		t.Errorf("sends = %d, outbound = %d", w.count("sends"), w.count("outbound"))
	}
}

// An answer accepted while the run was open is posted after the run ended and the room was paused.
func TestSend_PostedAfterRunEndedAndRoomPaused(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{})
	w.bind(roomA, session)
	w.run(roomA, session, "running", "")
	queued(t, w.call("a", "chat_send", map[string]any{"text": "last word"}))
	if _, err := w.pool.Exec(t.Context(), "UPDATE runs SET status = 'done', finished_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := w.sets.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: on(true)}, nil); err != nil {
		t.Fatal(err)
	}
	f := fakesynapse.New(t)
	f.AddRoom(roomA, nil, map[string]string{f.UserID: "Bot"})
	client, err := matrix.New(config.Matrix{Identity: config.Identity{UserID: f.UserID}, HomeserverURL: f.URL, AccessToken: config.Secret(f.Token),
		DeviceID: f.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500})
	if err != nil {
		t.Fatal(err)
	}
	ob, err := outbox.New(w.pool, client, w.sets, w.policy, contract.NewWake(), noMetrics{}, f.UserID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ob.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.Sent(roomA); len(got) != 1 || got[0].Content["body"] != "last word" {
		t.Errorf("sent = %+v", got)
	}
	if got := w.stored("SELECT status FROM sends"); len(got) != 1 || got[0] != "sent" {
		t.Errorf("send = %v", got)
	}
}

// failModule has tools that fail in the ways a tool must not show.
type failModule struct{}

type none struct{}

func (failModule) Register(srv *mcp.Server, _ *http.ServeMux) {
	mcp.AddTool(srv, &mcp.Tool{Name: "boom_error", Description: "x"}, tools.Guard("boom_error",
		func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, none, error) {
			return nil, none{}, errors.Join(errors.New("password=hunter2 host db.internal"), &pgconn.PgError{Code: "23505", Message: "secret detail"})
		}))
	mcp.AddTool(srv, &mcp.Tool{Name: "boom_panic", Description: "x"}, tools.Guard("boom_panic",
		func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, none, error) {
			panic("secret panic text")
		}))
	// A module that does not use Guard still must not end the process.
	mcp.AddTool(srv, &mcp.Tool{Name: "boom_unguarded", Description: "x"},
		func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, none, error) {
			panic("secret panic text")
		})
}

func TestRawErrorsAndPanicsAreInternal(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	w := newWorld(t)
	w.session("a")
	srv := httptest.NewServer(tools.NewServer(w.auth, failModule{}))
	t.Cleanup(srv.Close)
	w.srv = srv
	for _, tool := range []string{"boom_error", "boom_panic", "boom_unguarded", "boom_error"} {
		a := w.call("a", tool, map[string]any{})
		if !a.IsError || a.Code != "internal" || strings.Contains(a.Text, "secret") || strings.Contains(a.Text, "hunter2") {
			t.Errorf("%s: answer = %+v", tool, a)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "boom_error") || !strings.Contains(out, "23505") {
		t.Errorf("the log lacks the operation or the SQLSTATE: %s", out)
	}
	if strings.Contains(out, "hunter2") || strings.Contains(out, "secret") {
		t.Errorf("the log holds message text: %s", out)
	}
}
