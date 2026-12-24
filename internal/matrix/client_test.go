package matrix

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
)

func clientRig(t *testing.T) (*Client, *fakesynapse.Server) {
	t.Helper()
	f := fakesynapse.New(t)
	f.AddRoom(roomA, nil, map[string]string{bot: "Bot", alice: "Alice"})
	return newClient(t, f), f
}

func TestCheckDevice(t *testing.T) {
	c, f := clientRig(t)
	if err := c.CheckDevice(t.Context()); err != nil {
		t.Fatalf("matching device: %v", err)
	}
	f.DeviceID = "other-device"
	err := c.CheckDevice(t.Context())
	if err == nil || !strings.Contains(err.Error(), "other-device") || !strings.Contains(err.Error(), c.cfg.DeviceID) {
		t.Errorf("error = %v, want both device ids", err)
	}
}

func TestSend_TxnDedupeAndErrors(t *testing.T) {
	c, f := clientRig(t)
	content := json.RawMessage(`{"msgtype":"m.text","body":"hi"}`)
	a, err := c.Send(t.Context(), roomA, "m.room.message", "kmc-1", content)
	if err != nil || a == "" {
		t.Fatal(a, err)
	}
	b, err := c.Send(t.Context(), roomA, "m.room.message", "kmc-1", content)
	if err != nil || b != a {
		t.Errorf("same txn gave %s then %s (%v)", a, b, err)
	}
	if got := f.Sent(roomA); len(got) != 1 || got[0].Content["body"] != "hi" || got[0].EventType != "m.room.message" {
		t.Errorf("sent = %+v", got)
	}
	// The server forgets after a day: the same txn id is a new event, and a reaction type has its own key.
	f.ForgetTxn()
	if c2, _ := c.Send(t.Context(), roomA, "m.room.message", "kmc-1", content); c2 == a {
		t.Error("txn memory survived ForgetTxn")
	}
	if _, err := c.Send(t.Context(), "!nope:example.com", "m.room.message", "kmc-2", content); !errors.Is(err, contract.ErrMatrixNotFound) {
		t.Errorf("unknown room: %v", err)
	}
	f.AddRoom(roomB, nil, map[string]string{alice: "Alice"})
	if _, err := c.Send(t.Context(), roomB, "m.room.message", "kmc-3", content); !errors.Is(err, contract.ErrForbidden) {
		t.Errorf("not joined: %v", err)
	}
}

func TestSend_DroppedResponseRetriedWithSameTxn(t *testing.T) {
	c, f := clientRig(t)
	f.DropNextResponse("/send/")
	id, err := c.Send(t.Context(), roomA, "m.room.message", "kmc-9", json.RawMessage(`{"msgtype":"m.text","body":"x"}`))
	if err != nil || id == "" || len(f.Sent(roomA)) != 1 {
		t.Errorf("id %q err %v sent %d", id, err, len(f.Sent(roomA)))
	}
}

func TestErrorMapping(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	f.FailNext("/typing/", 401, 0)
	if err := c.Typing(ctx, roomA, true); !errors.Is(err, contract.ErrMatrixAuth) {
		t.Errorf("401: %v", err)
	}
	f.FailNext("/typing/", 400, 0)
	var me *Error
	if err := c.Typing(ctx, roomA, true); !errors.As(err, &me) || me.Status != 400 {
		t.Errorf("400: %v", err)
	}
	f.RevokeToken()
	err := c.Typing(ctx, roomA, true)
	if !errors.Is(err, contract.ErrMatrixAuth) || strings.Contains(err.Error(), f.Token) {
		t.Errorf("revoked: %v", err)
	}
}

func TestRateLimit_RetryAfterHeaderWaitedAndPersistentCarried(t *testing.T) {
	c, f := clientRig(t)
	f.FailNext("/typing/", 429, 1*time.Second)
	start := time.Now()
	if err := c.Typing(t.Context(), roomA, true); err != nil {
		t.Fatalf("one 429 must be retried: %v", err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 4*time.Second {
		t.Errorf("waited %v, want about 1s (the header, not the 4 s default)", d)
	}
	if !f.Typing(roomA) {
		t.Error("typing not set")
	}
	for range 5 {
		f.FailNext("/typing/", 503, 0)
	}
	var u *contract.Unavailable
	if err := c.Typing(t.Context(), roomA, false); !errors.As(err, &u) {
		t.Errorf("persistent 503: %v", err)
	}
	for range 5 {
		f.FailNext("/typing/", 429, 2*time.Second)
	}
	c.mx.DefaultHTTPRetries = 0
	if err := c.Typing(t.Context(), roomA, false); !errors.As(err, &u) || u.RetryAfter != 2*time.Second {
		t.Errorf("persistent 429: %v (%+v)", err, u)
	}
}

func TestRetryAfterIsCappedAtTenSeconds(t *testing.T) {
	c, _ := clientRig(t)
	if c.mx.MaxHTTPBackoff != 10*time.Second || c.mx.DefaultHTTPRetries != 4 {
		t.Errorf("backoff cap %v retries %d", c.mx.MaxHTTPBackoff, c.mx.DefaultHTTPRetries)
	}
}

func TestTypingMarkReadJoinInvite(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	if err := c.Typing(ctx, roomA, true); err != nil || !f.Typing(roomA) {
		t.Fatal(err)
	}
	if err := c.Typing(ctx, roomA, false); err != nil || f.Typing(roomA) {
		t.Fatal(err)
	}
	if err := c.MarkRead(ctx, roomA, "$x"); err != nil || !slices.Equal(f.Receipts(roomA), []string{"$x"}) {
		t.Fatal(err, f.Receipts(roomA))
	}
	if err := c.Invite(ctx, roomA, "@new:example.com"); err != nil || len(f.Invites()) != 1 {
		t.Fatal(err)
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

func TestMessages_BothDirections(t *testing.T) {
	c, f := clientRig(t)
	var ids []string
	for _, b := range []string{"1", "2", "3", "4", "5"} {
		ids = append(ids, f.Post(roomA, alice, text(b)))
	}
	f.PostType(roomA, alice, "m.reaction", map[string]any{"x": 1}, 0)
	ctx := t.Context()
	back, err := c.Messages(ctx, roomA, "", "b", 2, []string{"m.room.message"})
	if err != nil || len(back.Events) != 2 || back.End == "" {
		t.Fatalf("back = %+v, %v", back, err)
	}
	first, _ := decodeEvent(back.Events[0])
	if first.EventID != ids[4] || first.RoomID != roomA {
		t.Errorf("newest first expected, got %s (room %q)", first.EventID, first.RoomID)
	}
	more, _ := c.Messages(ctx, roomA, back.End, "b", 10, []string{"m.room.message"})
	if len(more.Events) != 3 || more.End != "" {
		t.Errorf("rest = %d events, end %q", len(more.Events), more.End)
	}
	start, err := c.EventToken(ctx, roomA, ids[1])
	if err != nil || start == "" {
		t.Fatal(start, err)
	}
	fwd, err := c.Messages(ctx, roomA, start, "f", 100, []string{"m.room.message"})
	if err != nil || len(fwd.Events) != 4 {
		t.Fatalf("forward = %d, %v", len(fwd.Events), err)
	}
	if e, _ := decodeEvent(fwd.Events[0]); e.EventID != ids[1] {
		t.Errorf("forward from the token starts at %s, want %s", e.EventID, ids[1])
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
	mxc, err := c.Upload(ctx, []byte("data"), "text/plain", "a.txt")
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

func TestCreateDMAndFindDM(t *testing.T) {
	c, f := clientRig(t)
	ctx := t.Context()
	if _, ok, err := c.FindDM(ctx, alice); ok || err != nil {
		t.Fatalf("find before create: %v %v", ok, err)
	}
	id, err := c.CreateDM(ctx, alice)
	if err != nil {
		t.Fatal(err)
	}
	cr := f.Created()
	if len(cr) != 1 || cr[0]["is_direct"] != true || cr[0]["preset"] != "trusted_private_chat" || f.Membership(id, alice) != "invite" {
		t.Errorf("created = %+v", cr)
	}
	if got := f.AccountData("m.direct"); got == nil || got[alice] == nil {
		t.Errorf("m.direct = %v", got)
	}
	if found, ok, err := c.FindDM(ctx, alice); err != nil || !ok || found != id {
		t.Errorf("FindDM = %q %v %v", found, ok, err)
	}
	f.SetMember(id, alice, "leave", "")
	if _, ok, _ := c.FindDM(ctx, alice); ok {
		t.Error("a room the user left is a DM")
	}
}

func TestResolveAlias(t *testing.T) {
	c, f := clientRig(t)
	f.AddAlias("#a:example.com", roomA)
	if id, err := c.resolveAlias(t.Context(), "#a:example.com"); id != roomA || err != nil {
		t.Errorf("%q %v", id, err)
	}
	if id, err := c.resolveAlias(t.Context(), "#none:example.com"); id != "" || err != nil {
		t.Errorf("unknown: %q %v", id, err)
	}
}

func TestSyncCall_ShapeAndPosition(t *testing.T) {
	c, f := clientRig(t)
	id, err := c.createFilter(t.Context(), syncFilter())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.sync(t.Context(), "", id)
	if err != nil || resp.NextBatch == "" || resp.Rooms.Join[roomA] == nil {
		t.Fatalf("%+v %v", resp, err)
	}
	f.Post(roomA, alice, text("x"))
	again, err := c.sync(t.Context(), resp.NextBatch, id)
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
	if err := c.Typing(ctx, roomA, true); !errors.Is(err, ctx.Err()) {
		t.Errorf("err = %v", err)
	}
}

func TestCreateRoomAndInviteAreNotRepeatedAfter5xx(t *testing.T) {
	c, f := clientRig(t)
	f.FailNext("/createRoom", 502, 0)
	var u *contract.Unavailable
	if _, err := c.CreateDM(t.Context(), alice); !errors.As(err, &u) {
		t.Errorf("CreateDM = %v", err)
	}
	if len(f.Created()) != 0 {
		t.Errorf("a second room was made: %d", len(f.Created()))
	}
	f.FailNext("/invite", 503, 0)
	if err := c.Invite(t.Context(), roomA, "@new:example.com"); !errors.As(err, &u) {
		t.Errorf("Invite = %v", err)
	}
	n := 0
	for _, r := range f.Requests() {
		if strings.HasSuffix(r.Path, "/invite") || strings.HasSuffix(r.Path, "/createRoom") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("%d requests, want 2 (one each)", n)
	}
}

func TestUnavailable_RateLimitedOnlyFor429(t *testing.T) {
	for _, c := range []struct {
		status int
		want   bool
	}{{429, true}, {503, false}, {500, false}} {
		cl, f := clientRig(t)
		f.FailNext("/typing/", c.status, 0)
		f.FailNext("/typing/", c.status, 0)
		f.FailNext("/typing/", c.status, 0)
		f.FailNext("/typing/", c.status, 0)
		f.FailNext("/typing/", c.status, 0)
		var u *contract.Unavailable
		if err := cl.Typing(t.Context(), roomA, false); !errors.As(err, &u) || u.RateLimited != c.want {
			t.Errorf("status %d: err = %v, want RateLimited %v", c.status, err, c.want)
		}
	}
}
