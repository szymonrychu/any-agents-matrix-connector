package tools_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// open is a room where agents may start a chat.
func open(w *world, id string) {
	w.t.Helper()
	w.room(id, "dm", "Room "+id, store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
}

// home is a room that a session is bound to; agents may not start chats there.
func home(w *world, id string) {
	w.t.Helper()
	w.room(id, "dm", "Room "+id, store.RoomSettingsPatch{})
}

func refused(t *testing.T, a answer, code string) {
	t.Helper()
	if !a.IsError || a.Code != code {
		t.Fatalf("answer = %+v, want refusal %s", a, code)
	}
}

func queued(t *testing.T, a answer) string {
	t.Helper()
	if a.IsError || str(a.Data, "status") != "queued" {
		t.Fatalf("answer = %+v, want queued", a)
	}
	return str(a.Data, "id")
}

func sendRow(w *world, id string) (room string, text, key, replyTo, ref *string, status string) {
	w.t.Helper()
	err := w.pool.QueryRow(w.t.Context(), "SELECT room_id, text, key, reply_to, ref_event_id, status FROM sends WHERE id = ltrim($1, 's')::bigint", id).
		Scan(&room, &text, &key, &replyTo, &ref, &status)
	if err != nil {
		w.t.Fatal(err)
	}
	return
}

func TestSend_ToFlaggedRoomWithoutInbound(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	open(w, roomA)
	id := queued(t, w.call("a", "chat_send", map[string]any{"text": "hello there", "room_id": roomA}))
	room, text, key, replyTo, ref, status := sendRow(w, id)
	if room != roomA || *text != "hello there" || key != nil || replyTo != nil || ref != nil || status != "queued" {
		t.Errorf("send row = %s %v %v %v %v %s", room, *text, key, replyTo, ref, status)
	}
	if got := w.stored("SELECT body || '|' || txn_id || '|' || kind || '|' || status FROM outbound"); len(got) != 1 || got[0] != "hello there|kmc-s1-0|agent|pending" {
		t.Errorf("outbound = %v", got)
	}
	if got := w.stored("SELECT session_id::text || '|' || room_id || '|' || origin || '|' || agent FROM bindings"); len(got) != 1 || got[0] != session.String()+"|"+roomA+"|agent|"+agentX {
		t.Errorf("bindings = %v", got)
	}
	select {
	case <-w.wake:
	default:
		t.Error("the outbox was not woken")
	}
}

func TestInitiate_BindsRoom(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	open(w, roomA)
	queued(t, w.call("a", "chat_send", map[string]any{"text": "first", "room_id": roomA}))
	b, err := store.ActiveBindingForRoom(t.Context(), w.pool, roomA)
	if err != nil || b == nil || *b.SessionID != session || *b.Agent != agentX || b.Origin != "agent" || b.SendID == nil {
		t.Fatalf("binding = %+v, %v", b, err)
	}
	// The room is the session's now: no room_id is needed, and it may be named.
	queued(t, w.call("a", "chat_send", map[string]any{"text": "second"}))
	queued(t, w.call("a", "chat_send", map[string]any{"text": "third", "room_id": roomA}))
	if n := w.count("bindings"); n != 1 {
		t.Errorf("bindings = %d", n)
	}
}

func TestSend_RoomChoice(t *testing.T) {
	w := newWorld(t)
	bound := w.session("bound")
	w.session("unbound")
	home(w, roomA)
	open(w, roomB)
	w.bind(roomA, bound)
	for _, args := range []map[string]any{{"text": "given", "room_id": roomA}, {"text": "omitted"}} {
		id := queued(t, w.call("bound", "chat_send", args))
		if room, _, _, _, _, _ := sendRow(w, id); room != roomA {
			t.Errorf("room = %s", room)
		}
	}
	refused(t, w.call("bound", "chat_send", map[string]any{"text": "x", "room_id": roomB}), "room_bound")
	refused(t, w.call("unbound", "chat_send", map[string]any{"text": "nowhere"}), "room_unbound")
	if n := w.count("sends"); n != 2 {
		t.Errorf("sends = %d", n)
	}
}

func TestSend_RoomRefusalsStoreNothing(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	open(w, "!denied:example.com")
	w.policy.deny["!denied:example.com"] = true
	home(w, "!unflagged:example.com")
	unknown := w.call("a", "chat_send", map[string]any{"text": "x", "room_id": "!nope:example.com"})
	refused(t, unknown, "room_not_allowed")
	denied := w.call("a", "chat_send", map[string]any{"text": "x", "room_id": "!denied:example.com"})
	refused(t, denied, "room_not_allowed")
	if denied.Message != unknown.Message {
		t.Errorf("a denied room says %q, an unknown one %q: rooms can be probed", denied.Message, unknown.Message)
	}
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": "!unflagged:example.com"}), "room_not_authorised")
	if w.count("sends")+w.count("outbound")+w.count("bindings") != 0 {
		t.Error("a refusal stored something")
	}
}

func TestSend_BindingRefusals(t *testing.T) {
	w := newWorld(t)
	other := w.session("other")
	w.session("a")
	open(w, roomA)
	open(w, roomB)
	w.bind(roomA, other)
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomA}), "room_bound")
	// A reservation for the first run of a message counts as bound.
	if _, err := w.pool.Exec(t.Context(), "INSERT INTO bindings (room_id, origin, run_id) VALUES ($1, 'inbound', 7)", roomB); err != nil {
		t.Fatal(err)
	}
	a := w.call("a", "chat_send", map[string]any{"text": "x", "room_id": roomB})
	refused(t, a, "room_bound")
	if _, has := a.Data["occupier"]; has {
		t.Error("the refusal names the session that holds the room")
	}
	if w.count("sends") != 0 {
		t.Error("a refusal stored a send")
	}
}

func TestSend_ReplyReferences(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	other := w.session("b")
	home(w, roomA)
	home(w, roomB)
	w.bind(roomA, session)
	w.bind(roomB, other)
	mHome, mHomeEvent := w.inbound(roomA)
	mElsewhere, _ := w.inbound(roomB)
	sSent, sSentEvent := w.sentSend(roomA, session)
	sOther, _ := w.sentSend(roomA, other)
	var queuedID, failedID, reactionID int64
	for _, q := range []struct {
		status, kind string
		id           *int64
	}{{"queued", "message", &queuedID}, {"failed", "message", &failedID}, {"sent", "reaction", &reactionID}} {
		if err := w.pool.QueryRow(t.Context(), `INSERT INTO sends (session_id, agent, kind, room_id, text, key, event_id, status)
			VALUES ($1, $2, $3, $4, 'x', 'k', '$ev', $5) RETURNING id`, session, agentX, q.kind, roomA, q.status).Scan(q.id); err != nil {
			t.Fatal(err)
		}
	}

	id := queued(t, w.call("a", "chat_send", map[string]any{"text": "to m", "reply_to": mHome}))
	if _, _, _, replyTo, ref, _ := sendRow(w, id); *replyTo != mHome || *ref != mHomeEvent {
		t.Errorf("reply to m: %v %v", replyTo, ref)
	}
	if got := w.stored("SELECT relates_to::text FROM outbound WHERE send_id = ltrim($1, 's')::bigint", id); len(got) != 1 || got[0] != `{"m.in_reply_to": {"event_id": "`+mHomeEvent+`"}}` {
		t.Errorf("relation = %v", got)
	}
	id = queued(t, w.call("a", "chat_send", map[string]any{"text": "to s", "reply_to": sSent}))
	if _, _, _, _, ref, _ := sendRow(w, id); *ref != sSentEvent {
		t.Errorf("reply to s: %v", ref)
	}

	before := w.count("sends")
	for _, bad := range []string{"m999999", "s999999", fmt.Sprintf("s%d", queuedID), fmt.Sprintf("s%d", failedID), fmt.Sprintf("s%d", reactionID),
		sOther, mElsewhere, mHomeEvent, roomA, "m0", "m01", "M1", "m1 ", " s1", "s-1", "x1", "m", "m١", "m9223372036854775808", "m99999999999999999999"} {
		refused(t, w.call("a", "chat_send", map[string]any{"text": "bad", "reply_to": bad}), "bad_reference")
	}
	if w.count("sends") != before {
		t.Error("a bad reference stored a send")
	}
}

func TestSend_ReplyReferenceMessagesAreUniform(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	other := w.session("b")
	home(w, roomA)
	home(w, roomB)
	w.bind(roomA, session)
	w.bind(roomB, other)
	mElsewhere, _ := w.inbound(roomB)
	sOther, _ := w.sentSend(roomB, other)
	var messages []string
	for _, ref := range []string{mElsewhere, sOther, "m999999", "s999999"} {
		a := w.call("a", "chat_send", map[string]any{"text": "x", "reply_to": ref})
		refused(t, a, "bad_reference")
		messages = append(messages, a.Message)
	}
	for _, m := range messages {
		if m != messages[0] {
			t.Errorf("messages differ: %q", messages)
		}
	}
}

func TestSend_Validation(t *testing.T) {
	w := newWorld(t, func(c *configTools) { c.Limits.Turns.ReplyChunkChars = 20000 })
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	for _, text := range []string{"", "   \n\t", strings.Repeat("x", 16001)} {
		refused(t, w.call("a", "chat_send", map[string]any{"text": text}), "invalid_text")
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": strings.Repeat("x", 16000)}))
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
	if a := w.call("a", "chat_send", map[string]any{"text": "x", "colour": "red"}); !a.IsError {
		t.Error("an unknown argument was accepted")
	}
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
}

func TestSend_ChunksAndOrder(t *testing.T) {
	w := newWorld(t) // chunks of at most 100 characters
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	text := strings.Repeat("a", 90) + "\n\n" + strings.Repeat("b", 90) + "\n\n" + strings.Repeat("c", 90)
	id := queued(t, w.call("a", "chat_send", map[string]any{"text": text}))
	got := w.stored("SELECT txn_id || ':' || left(body, 1) FROM outbound WHERE send_id = ltrim($1, 's')::bigint ORDER BY id", id)
	if strings.Join(got, ",") != "kmc-s1-0:a,kmc-s1-1:b,kmc-s1-2:c" {
		t.Errorf("rows = %v", got)
	}
}

func TestReactions(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.session("b")
	home(w, roomA)
	open(w, roomB)
	w.bind(roomA, session)
	mHome, mHomeEvent := w.inbound(roomA)
	mFlagged, mFlaggedEvent := w.inbound(roomB)
	sSent, sSentEvent := w.sentSend(roomA, session)

	id := queued(t, w.call("a", "chat_react", map[string]any{"to": mHome, "key": "\U0001f44d"}))
	room, text, key, replyTo, ref, _ := sendRow(w, id)
	if room != roomA || text != nil || *key != "\U0001f44d" || *replyTo != mHome || *ref != mHomeEvent {
		t.Errorf("reaction row = %s %v %v %v %v", room, text, key, replyTo, ref)
	}
	got := w.stored("SELECT event_type || '|' || txn_id || '|' || relates_to::text FROM outbound WHERE send_id = ltrim($1, 's')::bigint", id)
	want := `m.reaction|kmc-` + id + `-0|{"key": "` + "\U0001f44d" + `", "event_id": "` + mHomeEvent + `", "rel_type": "m.annotation"}`
	if len(got) != 1 || got[0] != want {
		t.Errorf("outbound = %q, want %q", got, want)
	}
	id = queued(t, w.call("a", "chat_react", map[string]any{"to": sSent, "key": "❤️"}))
	if _, _, _, _, ref, _ := sendRow(w, id); *ref != sSentEvent {
		t.Errorf("reaction to s: %v", ref)
	}
	queued(t, w.call("a", "chat_react", map[string]any{"to": mHome, "key": strings.Repeat("\U0001f44d", 16)}))

	// A session without a room starts a chat in the room of the message, if that allows it.
	initiation := queued(t, w.call("b", "chat_react", map[string]any{"to": mFlagged, "key": "\U0001f44d"}))
	if room, _, _, _, ref, _ := sendRow(w, initiation); room != roomB || *ref != mFlaggedEvent {
		t.Errorf("initiation: %s %v", room, ref)
	}
}

func TestReactions_Refusals(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	home(w, roomB)
	w.bind(roomA, session)
	mHome, _ := w.inbound(roomA)
	mElsewhere, _ := w.inbound(roomB)
	var reaction int64
	if err := w.pool.QueryRow(t.Context(), `INSERT INTO sends (session_id, agent, kind, room_id, key, event_id, status)
		VALUES ($1, $2, 'reaction', $3, 'k', '$e', 'sent') RETURNING id`, session, agentX, roomA).Scan(&reaction); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"+1", "a", "\U0001f44d ", "\U0001f44d ", "\U0001f44d ", "\U0001f44d\u0085", "\U0001f44d\u0080", "\U0001f44d\x00", "\U0001f44d\n", "", strings.Repeat("\U0001f44d", 17)} {
		refused(t, w.call("a", "chat_react", map[string]any{"to": mHome, "key": key}), "invalid_key")
	}
	// The key is judged before the reference.
	refused(t, w.call("a", "chat_react", map[string]any{"to": "bogus", "key": "+1"}), "invalid_key")
	for _, to := range []string{fmt.Sprintf("s%d", reaction), "m999999", mElsewhere, "$event:x"} {
		refused(t, w.call("a", "chat_react", map[string]any{"to": to, "key": "\U0001f44d"}), "bad_reference")
	}
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
}

func TestSend_DuplicateReturnsTheExistingSend(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	m, _ := w.inbound(roomA)
	first := queued(t, w.call("a", "chat_send", map[string]any{"text": "same"}))
	for _, status := range []string{"queued", "sending", "sent"} {
		if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET status = $1 WHERE id = ltrim($2, 's')::bigint", status, first); err != nil {
			t.Fatal(err)
		}
		a := w.call("a", "chat_send", map[string]any{"text": "same", "reply_to": m}) // the reply target is not part of the key
		if a.IsError || str(a.Data, "id") != first || str(a.Data, "status") != status {
			t.Errorf("status %s: %+v", status, a)
		}
	}
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
	if other := queued(t, w.call("a", "chat_send", map[string]any{"text": "same!"})); other == first {
		t.Error("another text is a duplicate")
	}
	for _, status := range []string{"failed", "refused"} {
		if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET status = $1 WHERE id = ltrim($2, 's')::bigint", status, first); err != nil {
			t.Fatal(err)
		}
		if again := queued(t, w.call("a", "chat_send", map[string]any{"text": "same"})); again == first {
			t.Errorf("a %s send is a duplicate", status)
		}
		first = "s" + fmt.Sprint(w.count("sends"))
	}
	// A reaction: the same key on the same message is a duplicate, another key or message is not.
	r := queued(t, w.call("a", "chat_react", map[string]any{"to": m, "key": "\U0001f44d"}))
	if again := w.call("a", "chat_react", map[string]any{"to": m, "key": "\U0001f44d"}); str(again.Data, "id") != r {
		t.Errorf("same reaction: %+v", again)
	}
	if other := queued(t, w.call("a", "chat_react", map[string]any{"to": m, "key": "\U0001f44e"})); other == r {
		t.Error("another key is a duplicate")
	}
	m2, _ := w.inbound(roomA)
	if other := queued(t, w.call("a", "chat_react", map[string]any{"to": m2, "key": "\U0001f44d"})); other == r {
		t.Error("another target is a duplicate")
	}
	// After a minute the same text goes out again.
	if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET created_at = now() - interval '2 minutes'"); err != nil {
		t.Fatal(err)
	}
	if again := queued(t, w.call("a", "chat_send", map[string]any{"text": "same!"})); again == "" {
		t.Error("no send")
	}
}

func TestSend_RateLimit(t *testing.T) {
	w := newWorld(t, func(c *configTools) { c.Limits.Agent.SendsPerMinute = 3 })
	session := w.session("a")
	other := w.session("b")
	home(w, roomA)
	home(w, roomB)
	w.bind(roomA, session)
	w.bind(roomB, other)
	for n := range 3 {
		queued(t, w.call("a", "chat_send", map[string]any{"text": fmt.Sprint("m", n)}))
	}
	refused(t, w.call("a", "chat_send", map[string]any{"text": "one more"}), "rate_limited")
	// A duplicate still gets its answer at the limit; another session has its own count.
	if a := w.call("a", "chat_send", map[string]any{"text": "m2"}); a.IsError {
		t.Errorf("duplicate at the limit: %+v", a)
	}
	queued(t, w.call("b", "chat_send", map[string]any{"text": "mine"}))
	if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET created_at = now() - interval '61 seconds' WHERE session_id = $1", session); err != nil {
		t.Fatal(err)
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": "later"}))
}

func TestSend_ParallelSendsRespectTheRateLimit(t *testing.T) {
	w := newWorld(t, func(c *configTools) { c.Limits.Agent.SendsPerMinute = 3 })
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	results := make([]answer, 8)
	var wg sync.WaitGroup
	for n := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[n] = w.call("a", "chat_send", map[string]any{"text": fmt.Sprint("parallel ", n)})
		}()
	}
	wg.Wait()
	ok := 0
	for _, r := range results {
		if !r.IsError {
			ok++
		} else if r.Code != "rate_limited" {
			t.Errorf("refused with %s", r.Code)
		}
	}
	if ok != 3 || w.count("sends") != 3 {
		t.Errorf("%d sends passed, %d stored", ok, w.count("sends"))
	}
}

func TestSend_RoomHourlyChunkCap(t *testing.T) {
	w := newWorld(t, func(c *configTools) { c.Limits.Agent.RoomChunksPerHour = 4 })
	a, b := w.session("a"), w.session("b")
	home(w, roomA)
	w.bind(roomA, a)
	// b is not bound to the room, but its sends count there like those of any session.
	_ = b
	long := strings.Repeat("x", 90) + "\n\n" + strings.Repeat("y", 90) // two chunks
	queued(t, w.call("a", "chat_send", map[string]any{"text": long}))
	queued(t, w.call("a", "chat_send", map[string]any{"text": "third chunk"}))
	queued(t, w.call("a", "chat_react", map[string]any{"to": firstInbound(w, roomA), "key": "\U0001f44d"})) // fourth
	refused(t, w.call("a", "chat_send", map[string]any{"text": "fifth chunk"}), "room_chunk_limit")
	// A refused send delivered nothing and does not count; a failed one does.
	if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET status = 'refused' WHERE text = 'third chunk'"); err != nil {
		t.Fatal(err)
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": "fifth chunk"}))
	if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET status = 'failed' WHERE text = 'fifth chunk'"); err != nil {
		t.Fatal(err)
	}
	refused(t, w.call("a", "chat_send", map[string]any{"text": "sixth chunk"}), "room_chunk_limit")
	if _, err := w.pool.Exec(t.Context(), "UPDATE sends SET created_at = now() - interval '61 minutes'"); err != nil {
		t.Fatal(err)
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": "sixth chunk"}))
}

func firstInbound(w *world, room string) string {
	ref, _ := w.inbound(room)
	return ref
}

func TestSend_ParallelSessionsRespectTheRoomCap(t *testing.T) {
	w := newWorld(t, func(c *configTools) { c.Limits.Agent.RoomChunksPerHour = 1 })
	var tokens []string
	for n := range 4 {
		token := fmt.Sprint("t", n)
		tokens = append(tokens, token)
		w.session(token)
	}
	open(w, roomA)
	// Each session names the room; only the first can bind it, the rest are refused one way or another.
	results := make([]answer, len(tokens))
	var wg sync.WaitGroup
	for n, token := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[n] = w.call(token, "chat_send", map[string]any{"text": "go", "room_id": roomA})
		}()
	}
	wg.Wait()
	ok := 0
	for _, r := range results {
		if !r.IsError {
			ok++
		}
	}
	if ok != 1 || w.count("sends") != 1 {
		t.Errorf("%d passed, %d stored", ok, w.count("sends"))
	}
}

func TestSend_AfterTurnEnded(t *testing.T) {
	// R48: every end other than completed, not only timeout and cancelled.
	for _, reason := range []string{"timeout", "cancelled", "turn_failed", "question_expired", "question_not_posted", "unknown_ask", "pseudonym_disclosed", "rejected", "session_gone"} {
		t.Run(reason, func(t *testing.T) {
			w := newWorld(t)
			session := w.session("a")
			home(w, roomA)
			w.bind(roomA, session)
			m, _ := w.inbound(roomA)
			w.run(roomA, session, "failed", reason)
			refused(t, w.call("a", "chat_send", map[string]any{"text": "late"}), "turn_ended")
			refused(t, w.call("a", "chat_react", map[string]any{"to": m, "key": "\U0001f44d"}), "turn_ended")
			if w.count("sends")+w.count("outbound") != 0 {
				t.Error("a send after the end of the turn stored something")
			}
			// A later run of the session that went well lifts it.
			w.run(roomA, session, "done", "")
			queued(t, w.call("a", "chat_send", map[string]any{"text": "again"}))
		})
	}
}

// R48 with a new run starting: run 1 timed out and kagent still runs its task; run 2 is starting
// and has no task yet, so a call can only be the leftover of run 1 and posts nothing.
func TestSend_LeftoverTaskOfEndedRunWhileNewRunStarts(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	w.run(roomA, session, "failed", "timeout")
	w.run(roomA, session, "starting", "")
	refused(t, w.call("a", "chat_send", map[string]any{"text": "late"}), "turn_ended")
	if w.count("sends")+w.count("outbound") != 0 {
		t.Error("the leftover task stored something")
	}
	if _, err := w.pool.Exec(t.Context(), "UPDATE runs SET status = 'running', task_id = 't2' WHERE status = 'starting'"); err != nil {
		t.Fatal(err)
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": "the new turn"}))
}

func TestSend_NeverStartedSessionAllowed(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	open(w, roomA)
	// No run of this session in the room: it starts a chat there.
	queued(t, w.call("a", "chat_send", map[string]any{"text": "hello", "room_id": roomA}))
}

func TestSend_AfterPause(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{Paused: on(true)})
	w.bind(roomA, session)
	w.run(roomA, session, "running", "") // the turn that was open when the room was paused
	queued(t, w.call("a", "chat_send", map[string]any{"text": "while the run is open"}))
	if _, err := w.pool.Exec(t.Context(), "UPDATE runs SET status = 'done', finished_at = now()"); err != nil {
		t.Fatal(err)
	}
	refused(t, w.call("a", "chat_send", map[string]any{"text": "afterwards"}), "room_paused")
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
}

func TestSend_PseudonymInHiddenRoom(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room(roomA, "dm", "A", store.RoomSettingsPatch{AnonymizeNames: on(true), AgentsMaySendFiles: on(true)})
	w.bind(roomA, session)
	for _, text := range []string{"ask user-0123456789ab about it", "ADMIN-0123456789AB said"} {
		a := w.call("a", "chat_send", map[string]any{"text": text})
		refused(t, a, "pseudonym_disclosed")
		if !strings.Contains(strings.ToLower(a.Message), "0123456789ab") {
			t.Errorf("message = %q", a.Message)
		}
	}
	queued(t, w.call("a", "chat_send", map[string]any{"text": "user-abc is not a pseudonym"}))
	// The same text is fine in a room that shows names.
	w.room(roomB, "dm", "B", store.RoomSettingsPatch{})
	other := w.session("b")
	w.bind(roomB, other)
	queued(t, w.call("b", "chat_send", map[string]any{"text": "ask user-0123456789ab about it"}))
}
