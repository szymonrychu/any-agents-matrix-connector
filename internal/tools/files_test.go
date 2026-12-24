package tools_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/outbox"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

type noMetrics struct{}

func (noMetrics) Sent(string) {}

func TestSend_Files(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{AgentsMaySendFiles: on(true)})
	w.bind(roomA, session)
	one, two := w.upload(session, "one.txt"), w.upload(session, "two.txt")
	id := queued(t, w.call("a", "chat_send", map[string]any{"text": "with files", "file_ids": []string{one, two}}))
	got := w.stored("SELECT txn_id || ':' || coalesce(file_position::text, 'text') || ':' || body FROM outbound WHERE send_id = ltrim($1, 's')::bigint ORDER BY id", id)
	if !slices.Equal(got, []string{"kmc-" + id + "-0:text:with files", "kmc-" + id + "-1:0:one.txt", "kmc-" + id + "-2:1:two.txt"}) {
		t.Errorf("rows = %v", got)
	}
	// Files only: no text row, and the reply goes on the first file.
	m, ev := w.inbound(roomA)
	three := w.upload(session, "three.txt")
	id = queued(t, w.call("a", "chat_send", map[string]any{"file_ids": []string{three}, "reply_to": m}))
	got = w.stored("SELECT txn_id || ':' || file_position || ':' || relates_to::text FROM outbound WHERE send_id = ltrim($1, 's')::bigint", id)
	if !slices.Equal(got, []string{"kmc-" + id + "-0:0:" + `{"m.in_reply_to": {"event_id": "` + ev + `"}}`}) {
		t.Errorf("rows = %v", got)
	}
}

func TestSend_FileRefusalsRollBackTheSend(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	other := w.session("b")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{AgentsMayInitiate: on(true), AgentsMaySendFiles: on(true), AnonymizeNames: on(true)})
	theirs := w.upload(other, "theirs.txt")
	named := w.upload(session, "user-0123456789ab.txt")
	for name, c := range map[string]struct {
		ids  []string
		code string
	}{
		"unknown":       {[]string{"7b0f4e36-5b3b-4c3e-8f0e-1f3a2b4c5d6e"}, "file_not_found"},
		"not a uuid":    {[]string{"../etc/passwd"}, "file_not_found"},
		"of a session":  {[]string{theirs}, "file_not_found"},
		"pseudonym":     {[]string{named}, "pseudonym_disclosed"},
		"one good, one": {[]string{w.upload(session, "ok.txt"), theirs}, "file_not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomA, "file_ids": c.ids}), c.code)
			if n := w.count("sends") + w.count("outbound") + w.count("bindings") + w.count("send_files"); n != 0 {
				t.Errorf("%d rows were stored by a refused send", n)
			}
		})
	}
}

func TestSend_AfterTurnEndedWithFiles(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	w.run(roomA, session, "failed", "timeout")
	refused(t, w.call("a", "chat_send", map[string]any{"file_ids": []string{w.upload(session, "x.txt")}}), "turn_ended")
	if w.files.claimed != 0 {
		t.Error("an upload was claimed for a send after the turn ended")
	}
}

// TestSend_OneTransaction crashes right after the transaction of a send. The send and its rows
// are all there, and the restarted outbox posts them once.
func TestSend_OneTransaction(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	f := fakesynapse.New(t)
	f.AddRoom(roomA, nil, map[string]string{f.UserID: "Bot", "@alice:example.com": "Alice"})
	client, err := matrix.New(config.Matrix{Identity: config.Identity{UserID: f.UserID}, HomeserverURL: f.URL, AccessToken: config.Secret(f.Token),
		DeviceID: f.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500})
	if err != nil {
		t.Fatal(err)
	}
	client.SetBackoff(time.Millisecond)

	// The process dies at the point: the call never answers.
	fired, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) }) // runs before the server is closed
	restore := crash.Set(func(name string) {
		if name == "after-send-tx" {
			close(fired)
			<-release
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, _ = w.rawCallCtx(ctx, "a", "chat_send", map[string]any{"text": "exactly once"})
	restore()
	select {
	case <-fired:
	default:
		t.Fatal("the crash point did not fire")
	}
	// What matters is what the database holds.
	if w.count("sends") != 1 || w.count("outbound") != 1 {
		t.Fatalf("sends = %d, outbound = %d: the send is not whole", w.count("sends"), w.count("outbound"))
	}
	for range 2 { // a restart, then another pass
		ob, err := outbox.New(w.pool, client, w.sets, allowAll{}, contract.NewWake(), noMetrics{}, "@bot:example.com")
		if err != nil {
			t.Fatal(err)
		}
		if err := ob.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.Sent(roomA); len(got) != 1 || got[0].Content["body"] != "exactly once" {
		t.Errorf("sent = %+v", got)
	}
	if got := w.stored("SELECT status FROM sends"); !slices.Equal(got, []string{"sent"}) {
		t.Errorf("send = %v", got)
	}
}

type allowAll struct{}

func (allowAll) AgentMaySend(context.Context, store.DB, *settings.Snapshot, string) (string, error) {
	return "", nil
}
