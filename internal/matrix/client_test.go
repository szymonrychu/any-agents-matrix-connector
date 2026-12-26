package matrix

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
)

func clientRig(t *testing.T) (*Client, *fakesynapse.Server) {
	t.Helper()
	f := fakesynapse.New(t)
	f.AddRoom(roomA, nil, map[string]string{bot: "Bot", alice: "Alice"})
	return newClient(t, f), f
}

func TestCheckUser(t *testing.T) {
	c, f := clientRig(t)
	if err := c.CheckUser(t.Context()); err != nil {
		t.Fatalf("matching user: %v", err)
	}
	f.UserID = "@other:example.com"
	err := c.CheckUser(t.Context())
	if err == nil || !strings.Contains(err.Error(), "@other:example.com") || !strings.Contains(err.Error(), bot) {
		t.Errorf("error = %v, want both user ids", err)
	}
}

func TestSend_TxnDedupeAndErrors(t *testing.T) {
	c, f := clientRig(t)
	content := json.RawMessage(`{"msgtype":"m.text","body":"hi"}`)
	a, err := c.Send(t.Context(), roomA, "m.room.message", "amc-1", content)
	if err != nil || a == "" {
		t.Fatal(a, err)
	}
	b, err := c.Send(t.Context(), roomA, "m.room.message", "amc-1", content)
	if err != nil || b != a {
		t.Errorf("same txn gave %s then %s (%v)", a, b, err)
	}
	if got := f.Sent(roomA); len(got) != 1 || got[0].Content["body"] != "hi" || got[0].EventType != "m.room.message" {
		t.Errorf("sent = %+v", got)
	}
	// The server forgets after a day: the same txn id is a new event, and a reaction type has its own key.
	f.ForgetTxn()
	if c2, _ := c.Send(t.Context(), roomA, "m.room.message", "amc-1", content); c2 == a {
		t.Error("txn memory survived ForgetTxn")
	}
	if _, err := c.Send(t.Context(), "!nope:example.com", "m.room.message", "amc-2", content); !errors.Is(err, contract.ErrMatrixNotFound) {
		t.Errorf("unknown room: %v", err)
	}
	f.AddRoom(roomB, nil, map[string]string{alice: "Alice"})
	if _, err := c.Send(t.Context(), roomB, "m.room.message", "amc-3", content); !errors.Is(err, contract.ErrForbidden) {
		t.Errorf("not joined: %v", err)
	}
}

func TestSend_DroppedResponseRetriedWithSameTxn(t *testing.T) {
	c, f := clientRig(t)
	f.DropNextResponse("/send/")
	id, err := c.Send(t.Context(), roomA, "m.room.message", "amc-9", json.RawMessage(`{"msgtype":"m.text","body":"x"}`))
	if err != nil || id == "" || len(f.Sent(roomA)) != 1 {
		t.Errorf("id %q err %v sent %d", id, err, len(f.Sent(roomA)))
	}
}

func TestErrorMapping(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	f.FailNext("/receipt/", 401, 0)
	if err := c.MarkRead(ctx, roomA, "$x"); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("401: %v", err)
	}
	f.FailNext("/receipt/", 400, 0)
	var me *Error
	if err := c.MarkRead(ctx, roomA, "$x"); !errors.As(err, &me) || me.Status != 400 {
		t.Errorf("400: %v", err)
	}
	f.RevokeToken()
	err := c.MarkRead(ctx, roomA, "$x")
	if !errors.Is(err, contract.ErrMatrixAuth) || strings.Contains(err.Error(), f.Token) {
		t.Errorf("revoked: %v", err)
	}
}

func TestRateLimit_RetryAfterHeaderWaitedAndPersistentCarried(t *testing.T) {
	c, f := clientRig(t)
	f.FailNext("/receipt/", 429, 1*time.Second)
	start := time.Now()
	if err := c.MarkRead(t.Context(), roomA, "$x"); err != nil {
		t.Fatalf("one 429 must be retried: %v", err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 4*time.Second {
		t.Errorf("waited %v, want about 1s (the header, not the 4 s default)", d)
	}
	if len(f.Receipts(roomA)) != 1 {
		t.Error("receipt not set")
	}
	for range 5 {
		f.FailNext("/receipt/", 503, 0)
	}
	var u *contract.Unavailable
	if err := c.MarkRead(t.Context(), roomA, "$x"); !errors.As(err, &u) {
		t.Errorf("persistent 503: %v", err)
	}
	for range 5 {
		f.FailNext("/receipt/", 429, 2*time.Second)
	}
	c.mx.DefaultHTTPRetries = 0
	if err := c.MarkRead(t.Context(), roomA, "$x"); !errors.As(err, &u) || u.RetryAfter != 2*time.Second {
		t.Errorf("persistent 429: %v (%+v)", err, u)
	}
}

func TestRetryAfterIsCappedAtTenSeconds(t *testing.T) {
	c, _ := clientRig(t)
	if c.mx.MaxHTTPBackoff != 10*time.Second || c.mx.DefaultHTTPRetries != 4 {
		t.Errorf("backoff cap %v retries %d", c.mx.MaxHTTPBackoff, c.mx.DefaultHTTPRetries)
	}
}

func TestMarkReadJoin(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	if err := c.MarkRead(ctx, roomA, "$x"); err != nil || !slices.Equal(f.Receipts(roomA), []string{"$x"}) {
		t.Fatal(err, f.Receipts(roomA))
	}
	f.AddRoom(roomB, nil, map[string]string{alice: "Alice"})
	if err := c.Join(ctx, roomB); !errors.Is(err, contract.ErrForbidden) {
		t.Errorf("join without invite: %v", err)
	}
	f.Invite(roomB, alice)
	if err := c.Join(ctx, roomB); err != nil || f.Membership(roomB, bot) != "join" {
		t.Errorf("join: %v", err)
	}
}

func TestMessages_NewestFirst(t *testing.T) {
	c, f := clientRig(t)
	var ids []string
	for _, b := range []string{"1", "2", "3", "4", "5"} {
		ids = append(ids, f.Post(roomA, alice, text(b)))
	}
	f.PostType(roomA, alice, "m.reaction", map[string]any{"x": 1}, 0)
	ctx := t.Context()
	back, err := c.Messages(ctx, roomA, "", 2, []string{"m.room.message"})
	if err != nil || len(back.Events) != 2 || back.End == "" {
		t.Fatalf("back = %+v, %v", back, err)
	}
	first, _ := decodeEvent(back.Events[0])
	if first.EventID != ids[4] || first.RoomID != roomA {
		t.Errorf("newest first expected, got %s (room %q)", first.EventID, first.RoomID)
	}
	more, _ := c.Messages(ctx, roomA, back.End, 10, []string{"m.room.message"})
	if len(more.Events) != 3 || more.End != "" {
		t.Errorf("rest = %d events, end %q", len(more.Events), more.End)
	}
	start, err := c.EventToken(ctx, roomA, ids[2])
	if err != nil || start == "" {
		t.Fatal(start, err)
	}
	before, err := c.Messages(ctx, roomA, start, 100, []string{"m.room.message"})
	if err != nil || len(before.Events) != 2 {
		t.Fatalf("before the event = %d, %v", len(before.Events), err)
	}
	if e, _ := decodeEvent(before.Events[0]); e.EventID != ids[1] {
		t.Errorf("backwards from the token starts at %s, want %s", e.EventID, ids[1])
	}
}

func TestEventToken(t *testing.T) {
	c, f := clientRig(t)
	id := f.Post(roomA, alice, text("x"))
	if tok, err := c.EventToken(t.Context(), roomA, id); err != nil || tok == "" {
		t.Errorf("token %q, %v", tok, err)
	}
	f.OmitContextStart(true)
	if tok, err := c.EventToken(t.Context(), roomA, id); err != nil || tok != "" {
		t.Errorf("without start: %q, %v", tok, err)
	}
	if _, err := c.EventToken(t.Context(), roomA, "$unknown"); !errors.Is(err, contract.ErrMatrixNotFound) {
		t.Errorf("unknown event: %v", err)
	}
}

func TestMedia_UploadDownload(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	mxc, err := c.UploadStream(ctx, strings.NewReader("data"), 4, "text/plain", "a.txt")
	if err != nil || !strings.HasPrefix(mxc, "mxc://example.com/") {
		t.Fatal(mxc, err)
	}
	if up := f.Uploads(); len(up) != 1 || string(up[0].Data) != "data" || up[0].ContentType != "text/plain" || up[0].Filename != "a.txt" {
		t.Errorf("uploads = %+v", up)
	}
	uri := f.PutMedia("example.com", "abc", []byte("0123456789"))
	got, err := c.Download(ctx, uri, 100)
	if err != nil || !bytes.Equal(got, []byte("0123456789")) {
		t.Fatal(string(got), err)
	}
	if _, err := c.Download(ctx, uri, 5); !errors.Is(err, contract.ErrTooLarge) {
		t.Errorf("over the cap: %v", err)
	}
	if _, err := c.Download(ctx, "mxc://example.com/none", 100); !errors.Is(err, contract.ErrMatrixNotFound) {
		t.Errorf("unknown media: %v", err)
	}
	before := len(f.Requests())
	for _, bad := range []string{"http://x", "mxc://", "mxc://example.com", "mxc://example.com/", "mxc://other.example/abc", "mxc:///abc", "mxc://example.com/a/b"} {
		if _, err := c.Download(ctx, bad, 100); !errors.Is(err, ErrForeignMedia) {
			t.Errorf("%q: %v, want ErrForeignMedia", bad, err)
		}
	}
	if len(f.Requests()) != before {
		t.Error("a request was made for a foreign or malformed address")
	}
	if !slices.Contains(f.MediaDownloads(), "abc") {
		t.Errorf("downloads = %v", f.MediaDownloads())
	}
}

// One odd event must not cost the others: the sync loop would ask for the same answer for ever.
func TestOddEventDoesNotSpoilTheAnswer(t *testing.T) {
	const good = `{"event_id":"$good:example.com","type":"m.room.message","content":{"body":"hi"}}`
	for name, odd := range map[string]string{
		"invalid UTF-8":  "{\"event_id\":\"$odd:example.com\",\"content\":{\"body\":\"\xff\"}}",
		"lone surrogate": `{"event_id":"$odd:example.com","content":{"body":"\ud800"}}`,
		"repeated name":  `{"event_id":"$odd:example.com","content":{"body":"a","body":"b"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			events := "[" + odd + "," + good + "]"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				body := `{"end":"e1","chunk":` + events + `}`
				if strings.HasSuffix(req.URL.Path, "/sync") {
					body = `{"next_batch":"s1","rooms":{"join":{"` + roomA + `":{"timeline":{"events":` + events + `}}}}}`
				}
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			c, err := New(contract.Connector{HomeserverURL: srv.URL, UserID: bot, AccessToken: "placeholder"})
			if err != nil {
				t.Fatal(err)
			}
			page, err := c.Messages(t.Context(), roomA, "", 10, nil)
			if err != nil || page.End != "e1" || len(decodeEvents(page.Events)) != 2 {
				t.Errorf("messages: %d events, end %q, %v", len(page.Events), page.End, err)
			}
			resp, err := c.sync(t.Context(), "", nil, 0)
			if err != nil || resp.Rooms.Join[roomA] == nil || len(decodeEvents(resp.Rooms.Join[roomA].Timeline.Events)) != 2 {
				t.Errorf("sync: %+v, %v", resp, err)
			}
		})
	}
}

func TestSyncCall_ShapeAndPosition(t *testing.T) {
	c, f := clientRig(t)
	filter := map[string]any{"room": map[string]any{"timeline": map[string]any{"types": []string{"m.room.message"}}}}
	resp, err := c.sync(t.Context(), "", filter, 0)
	if err != nil || resp.NextBatch == "" || resp.Rooms.Join[roomA] == nil {
		t.Fatalf("%+v %v", resp, err)
	}
	f.Post(roomA, alice, text("x"))
	again, err := c.sync(t.Context(), resp.NextBatch, filter, time.Second)
	if err != nil || len(again.Rooms.Join[roomA].Timeline.Events) != 1 {
		t.Errorf("%+v %v", again, err)
	}
	reqs := f.Requests()
	last := reqs[len(reqs)-1]
	if !strings.Contains(last.Query, "since="+resp.NextBatch) || !strings.Contains(last.Query, "timeout=1000") {
		t.Errorf("query = %s", last.Query)
	}
}

func TestClient_CancelledContext(t *testing.T) {
	c, _ := clientRig(t)
	ctx, cancel := contextCancelled()
	defer cancel()
	if err := c.MarkRead(ctx, roomA, "$x"); !errors.Is(err, ctx.Err()) {
		t.Errorf("err = %v", err)
	}
}

func TestPositionRoundTrip(t *testing.T) {
	_, f := clientRig(t)
	named := func(name string) *Client {
		c, err := New(contract.Connector{Namespace: "ns", Name: name, HomeserverURL: f.URL, UserID: bot, AccessToken: config.Secret(f.Token)})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	one, two := named("one"), named("two")
	if got, _, err := one.Position(t.Context()); err != nil || got != "" {
		t.Fatalf("none saved: %q, %v", got, err)
	}
	for c, next := range map[*Client]string{one: "s1", two: "s2"} {
		if err := c.SavePosition(t.Context(), next, map[string]string{roomA: next}); err != nil {
			t.Fatal(err)
		}
	}
	for c, want := range map[*Client]string{one: "s1", two: "s2"} {
		if got, posted, err := c.Position(t.Context()); err != nil || got != want || posted[roomA] != want {
			t.Errorf("position = %q, %v, want %s", got, err, want)
		}
	}
	if got := f.AccountData("io.any-agents.matrix-connector.ns.one")["next_batch"]; got != "s1" {
		t.Errorf("account data = %v", got)
	}
}

func TestReceipt(t *testing.T) {
	c, f := clientRig(t)
	f.AddRoom(roomB, nil, map[string]string{bot: "Bot"})
	f.Post(roomA, alice, text("1"))
	e2 := f.Post(roomA, alice, text("2"))
	f.Post(roomA, alice, text("3"))
	f.SetReceipt(roomA, e2)
	if got, err := c.Receipt(t.Context(), roomA); err != nil || got != e2 {
		t.Errorf("receipt = %q, %v, want %s", got, err, e2)
	}
	if got, err := c.Receipt(t.Context(), roomB); err != nil || got != "" {
		t.Errorf("room without a receipt = %q, %v", got, err)
	}
	// A later private receipt wins over the public one.
	if err := c.request(t.Context(), http.MethodPost, []any{"v3", "rooms", roomA, "receipt", "m.read.private", "$later"}, nil, struct{}{}, nil, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Receipt(t.Context(), roomA); err != nil || got != "$later" {
		t.Errorf("receipt = %q, %v, want the private one", got, err)
	}
}

func TestEvent(t *testing.T) {
	c, f := clientRig(t)
	f.AddRoom(roomB, nil, map[string]string{bot: "Bot"})
	const eventID = "$a/b+c"
	f.PostID(roomA, alice, eventID, text("x"))
	raw, err := c.Event(t.Context(), roomA, eventID)
	if e, ok := decodeEvent(raw); err != nil || !ok || e.EventID != eventID || e.RoomID != roomA {
		t.Errorf("event = %s, %v", raw, err)
	}
	if _, err := c.Event(t.Context(), roomB, eventID); !errors.Is(err, contract.ErrMatrixNotFound) {
		t.Errorf("event of another room: %v", err)
	}
}

func TestUploadStreams(t *testing.T) {
	c, f := clientRig(t)
	half := bytes.Repeat([]byte("x"), 64<<10)
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := c.UploadStream(t.Context(), r, int64(2*len(half)), "application/octet-stream", "a.bin")
		done <- err
	}()
	if _, err := w.Write(half); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); f.UploadedBytes() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing arrived before the body was closed")
		}
	}
	if _, err := w.Write(half); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if up := f.Uploads(); len(up) != 1 || !bytes.Equal(up[0].Data, append(half, half...)) {
		t.Errorf("uploads = %d", len(up))
	}
}

func TestUploadLimit(t *testing.T) {
	c, f := clientRig(t)
	f.SetUploadSize(100)
	if got, err := c.UploadLimit(t.Context()); err != nil || got != 100 {
		t.Errorf("limit = %d, %v", got, err)
	}
	_, err := c.UploadStream(t.Context(), strings.NewReader(strings.Repeat("x", 101)), 101, "text/plain", "a.txt")
	if !errors.Is(err, contract.ErrTooLarge) {
		t.Errorf("over the limit: %v", err)
	}
}
