package store_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const (
	hAlice = "@facebook_111:example.com"
	hBob   = "@facebook_222:example.com"
	hRoom  = "!r:example.com"
	hOther = "!other:example.com"
)

var h0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func ht(seconds int) time.Time { return h0.Add(time.Duration(seconds) * time.Second) }

type mOpt struct {
	sender, name, body, status, reason, eventID, replyTo string
	media                                                []any // kind, mime, size, name
}

func addM(t *testing.T, db store.DB, roomID string, at time.Time, o mOpt) int64 {
	t.Helper()
	if o.sender == "" {
		o.sender = hAlice
	}
	if o.status == "" {
		o.status = "handled"
	}
	if o.body == "" {
		o.body = "hello"
	}
	if o.eventID == "" {
		o.eventID = "$in-" + uuid.NewString()
	}
	var kind, mime, mediaName, url *string
	var size *int64
	if o.media != nil {
		k, mi, n := o.media[0].(string), o.media[1].(string), o.media[3].(string)
		sz := int64(o.media[2].(int))
		kind, mime, mediaName, size = &k, &mi, &n, &sz
		u := "mxc://example.com/secret-media"
		url = &u
	}
	var name, reason, replyTo *string
	if o.name != "-" {
		n := o.name
		if n == "" {
			n = "Alice A"
		}
		name = &n
	}
	if o.reason != "" {
		reason = &o.reason
	}
	if o.replyTo != "" {
		replyTo = &o.replyTo
	}
	return scalar[int64](t, db, `INSERT INTO inbound (event_id, room_id, sender, sender_name, body, status, reason, origin_ts,
		reply_to_event_id, media_kind, media_url, media_mime, media_size, media_name)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id`,
		o.eventID, roomID, o.sender, name, o.body, o.status, reason, at, replyTo, kind, url, mime, size, mediaName)
}

func addS(t *testing.T, db store.DB, roomID string, at time.Time, kind, status, replyTo, eventID string) int64 {
	t.Helper()
	text, key := "from agent", ""
	if kind == "reaction" {
		text, key = "", "+1"
	}
	var ev, rt, tx, ky *string
	if eventID != "" {
		ev = &eventID
	}
	if replyTo != "" {
		rt = &replyTo
	}
	if text != "" {
		tx = &text
	}
	if key != "" {
		ky = &key
	}
	id := scalar[int64](t, db, `INSERT INTO sends (session_id, kind, room_id, text, key, reply_to, event_id, status, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, uuid.New(), kind, roomID, tx, ky, rt, ev, status, at)
	if eventID != "" {
		k := "agent"
		if kind == "reaction" {
			k = "reaction"
		}
		addO(t, db, roomID, at, k, "worker reply", &id, eventID, "")
	}
	return id
}

func addO(t *testing.T, db store.DB, roomID string, at time.Time, kind, body string, sendID *int64, eventID, replyToEvent string) int64 {
	t.Helper()
	var ev, rel *string
	if eventID != "" {
		ev = &eventID
	}
	if replyToEvent != "" {
		r := fmt.Sprintf(`{"m.in_reply_to":{"event_id":%q}}`, replyToEvent)
		rel = &r
	}
	return scalar[int64](t, db, `INSERT INTO outbound (room_id, kind, body, txn_id, event_id, status, send_id, relates_to, created_at)
		VALUES ($1,$2,$3,$4,$5,'sent',$6,$7::jsonb,$8) RETURNING id`, roomID, kind, body, "txn-"+uuid.NewString(), ev, sendID, rel, at)
}

func feed(t *testing.T, db store.DB, q store.FeedQuery) ([]store.FeedRow, bool) {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 50
	}
	rows, more, err := store.FeedPage(t.Context(), db, hRoom, q)
	if err != nil {
		t.Fatal(err)
	}
	return rows, more
}

func ids(rows []store.FeedRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = fmt.Sprintf("%s%d", r.Kind, r.ID)
	}
	return out
}

func pos(t *testing.T, db store.DB, ref string) *store.FeedCursor {
	t.Helper()
	c, err := store.FeedPosition(t.Context(), db, hRoom, ref)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseRef(t *testing.T) {
	for _, c := range []struct {
		ref  string
		kind string
		id   int64
		ok   bool
	}{
		{"m1", "m", 1, true}, {"s42", "s", 42, true}, {"o7", "o", 7, true},
		{"m0", "", 0, false}, {"x1", "", 0, false}, {"m01", "", 0, false}, {"m", "", 0, false}, {"M1", "", 0, false},
		{" m1", "", 0, false}, {"m1 ", "", 0, false}, {"m١", "", 0, false}, {"m1\n", "", 0, false},
		{"m9223372036854775807", "m", 9223372036854775807, true}, {"m9223372036854775808", "", 0, false},
	} {
		kind, id, ok := store.ParseRef(c.ref)
		if kind != c.kind || id != c.id || ok != c.ok {
			t.Errorf("ParseRef(%q) = %q %d %v, want %q %d %v", c.ref, kind, id, ok, c.kind, c.id, c.ok)
		}
	}
}

func TestFeed_MergesThreeSourcesInTimeOrder(t *testing.T) {
	db := storetest.New(t)
	m1 := addM(t, db, hRoom, ht(1), mOpt{})
	o1 := addO(t, db, hRoom, ht(2), "question", "worker reply", nil, "", "")
	s1 := addS(t, db, hRoom, ht(3), "message", "sent", "", "$s1")
	addS(t, db, hRoom, ht(4), "reaction", "sent", "", "")
	addO(t, db, hRoom, ht(5), "agent", "x", nil, "", "")
	addM(t, db, hOther, ht(6), mOpt{})
	rows, more := feed(t, db, store.FeedQuery{})
	if want := []string{fmt.Sprintf("m%d", m1), fmt.Sprintf("o%d", o1), fmt.Sprintf("s%d", s1)}; !slices.Equal(ids(rows), want) || more {
		t.Errorf("feed = %v more=%v, want %v", ids(rows), more, want)
	}
}

func TestFeed_AtFallsBackToReceivedAt(t *testing.T) {
	db := storetest.New(t)
	id := scalar[int64](t, db, "INSERT INTO inbound (event_id, room_id, sender, status, received_at) VALUES ('$noorigin', $1, $2, 'handled', $3) RETURNING id", hRoom, hAlice, ht(10))
	rows, _ := feed(t, db, store.FeedQuery{})
	if len(rows) != 1 || rows[0].ID != id || !rows[0].At.Equal(ht(10)) {
		t.Errorf("rows = %+v", rows)
	}
}

func TestFeed_WalkVisitsEveryItemOnceWithTies(t *testing.T) {
	db := storetest.New(t)
	same := ht(5)
	want := map[string]bool{}
	add := func(kind string, id int64) { want[fmt.Sprintf("%s%d", kind, id)] = true }
	for range 3 {
		add("m", addM(t, db, hRoom, same, mOpt{}))
	}
	for range 2 {
		add("s", addS(t, db, hRoom, same, "message", "sent", "", ""))
	}
	for range 2 {
		add("o", addO(t, db, hRoom, same, "question", "x", nil, "", ""))
	}
	add("m", addM(t, db, hRoom, ht(1), mOpt{}))
	add("o", addO(t, db, hRoom, ht(9), "question", "x", nil, "", ""))
	add("s", addS(t, db, hRoom, ht(12), "message", "sent", "", ""))

	var backward []store.FeedRow
	rows, more := feed(t, db, store.FeedQuery{Limit: 1})
	for {
		if len(rows) != 1 {
			t.Fatalf("page has %d rows", len(rows))
		}
		backward = append(backward, rows[0])
		if !more {
			break
		}
		rows, more = feed(t, db, store.FeedQuery{Limit: 1, Before: &store.FeedCursor{At: rows[0].At, Kind: rows[0].Kind, ID: rows[0].ID}})
	}
	var forward []store.FeedRow
	cur := backward[len(backward)-1]
	forward = append(forward, cur)
	for {
		rows, _ = feed(t, db, store.FeedQuery{Limit: 1, After: &store.FeedCursor{At: cur.At, Kind: cur.Kind, ID: cur.ID}})
		if len(rows) == 0 {
			break
		}
		cur = rows[0]
		forward = append(forward, cur)
	}
	got := map[string]bool{}
	for _, id := range ids(backward) {
		got[id] = true
	}
	if len(backward) != 10 || len(got) != 10 {
		t.Fatalf("backward walk = %v", ids(backward))
	}
	for k := range want {
		if !got[k] {
			t.Errorf("%s never visited", k)
		}
	}
	slices.Reverse(backward)
	if !slices.Equal(ids(forward), ids(backward)) {
		t.Errorf("forward %v != reversed backward %v", ids(forward), ids(backward))
	}
}

func TestFeed_BeforeReturnsAscendingRows(t *testing.T) {
	db := storetest.New(t)
	var m []int64
	for i := range 5 {
		m = append(m, addM(t, db, hRoom, ht(i), mOpt{}))
	}
	rows, more := feed(t, db, store.FeedQuery{Limit: 2, Before: pos(t, db, fmt.Sprintf("m%d", m[4]))})
	if want := []string{fmt.Sprintf("m%d", m[2]), fmt.Sprintf("m%d", m[3])}; !slices.Equal(ids(rows), want) || !more {
		t.Errorf("rows = %v more = %v, want %v true", ids(rows), more, want)
	}
}

func TestFeedPosition_RejectsForeignUnknownAndWrongKind(t *testing.T) {
	db := storetest.New(t)
	mine := addM(t, db, hRoom, ht(1), mOpt{})
	foreign := addM(t, db, hOther, ht(1), mOpt{})
	send := addS(t, db, hRoom, ht(2), "message", "sent", "", "$sent")
	reaction := addS(t, db, hRoom, ht(3), "reaction", "sent", "", "$react")
	reply := addO(t, db, hRoom, ht(4), "question", "x", nil, "", "")
	notice := addO(t, db, hRoom, ht(5), "notice", "x", nil, "", "")
	withSend := scalar[int64](t, db, "SELECT id FROM outbound WHERE send_id = $1", send)
	agentO := addO(t, db, hRoom, ht(6), "agent", "x", nil, "", "")
	for _, c := range []struct {
		ref  string
		want store.FeedCursor
	}{
		{fmt.Sprintf("m%d", mine), store.FeedCursor{At: ht(1), Kind: "m", ID: mine}},
		{fmt.Sprintf("s%d", send), store.FeedCursor{At: ht(2), Kind: "s", ID: send}},
		{fmt.Sprintf("o%d", reply), store.FeedCursor{At: ht(4), Kind: "o", ID: reply}},
		{fmt.Sprintf("o%d", notice), store.FeedCursor{At: ht(5), Kind: "o", ID: notice}},
	} {
		got := pos(t, db, c.ref)
		if got == nil || !got.At.Equal(c.want.At) || got.Kind != c.want.Kind || got.ID != c.want.ID {
			t.Errorf("position(%s) = %+v, want %+v", c.ref, got, c.want)
		}
	}
	for _, ref := range []string{fmt.Sprintf("m%d", foreign), "m999999", "s99", fmt.Sprintf("s%d", reaction), fmt.Sprintf("o%d", withSend),
		fmt.Sprintf("o%d", agentO), "x1", "m0", "", "m9223372036854775808"} {
		if got := pos(t, db, ref); got != nil {
			t.Errorf("position(%q) = %+v, want nil", ref, got)
		}
	}
	if c, _ := store.FeedPosition(t.Context(), db, hOther, fmt.Sprintf("m%d", mine)); c != nil {
		t.Errorf("a message of room A is a position in room B: %+v", c)
	}
}

func TestFeed_ReplyToResolution(t *testing.T) {
	db := storetest.New(t)
	targetM := addM(t, db, hRoom, ht(1), mOpt{eventID: "$target-m"})
	targetS := addS(t, db, hRoom, ht(2), "message", "sent", "", "$target-s")
	targetO := addO(t, db, hRoom, ht(3), "question", "x", nil, "$target-o", "")
	addM(t, db, hOther, ht(3), mOpt{eventID: "$foreign"})
	rM := addM(t, db, hRoom, ht(4), mOpt{replyTo: "$target-m"})
	rS := addM(t, db, hRoom, ht(5), mOpt{replyTo: "$target-s"})
	rO := addM(t, db, hRoom, ht(6), mOpt{replyTo: "$target-o"})
	rUnknown := addM(t, db, hRoom, ht(7), mOpt{replyTo: "$gone"})
	rForeign := addM(t, db, hRoom, ht(8), mOpt{replyTo: "$foreign"})
	plain := addM(t, db, hRoom, ht(9), mOpt{})
	sReply := addS(t, db, hRoom, ht(10), "message", "sent", fmt.Sprintf("m%d", targetM), "")
	oReply := addO(t, db, hRoom, ht(11), "question", "x", nil, "", "$target-s")
	oUnknown := addO(t, db, hRoom, ht(12), "question", "x", nil, "", "$nope")
	rows, _ := feed(t, db, store.FeedQuery{})
	got := map[string]string{}
	for _, r := range rows {
		v := "<nil>"
		if r.ReplyTo != nil {
			v = *r.ReplyTo
		}
		got[fmt.Sprintf("%s%d", r.Kind, r.ID)] = v
	}
	for k, want := range map[string]string{
		fmt.Sprintf("m%d", rM): fmt.Sprintf("m%d", targetM), fmt.Sprintf("m%d", rS): fmt.Sprintf("s%d", targetS),
		fmt.Sprintf("m%d", rO): fmt.Sprintf("o%d", targetO), fmt.Sprintf("m%d", rUnknown): "unknown",
		fmt.Sprintf("m%d", rForeign): "unknown", fmt.Sprintf("m%d", plain): "<nil>",
		fmt.Sprintf("s%d", sReply): fmt.Sprintf("m%d", targetM), fmt.Sprintf("o%d", oReply): fmt.Sprintf("s%d", targetS),
		fmt.Sprintf("o%d", oUnknown): "unknown", fmt.Sprintf("o%d", targetO): "<nil>",
	} {
		if got[k] != want {
			t.Errorf("reply_to of %s = %s, want %s", k, got[k], want)
		}
	}
}

func digest(user string) string {
	sum := sha256.Sum256([]byte(user))
	return hex.EncodeToString(sum[:])[:12]
}

func TestFeed_SenderFilters(t *testing.T) {
	db := storetest.New(t)
	a1 := addM(t, db, hRoom, ht(1), mOpt{name: "Alice"})
	a2 := addM(t, db, hRoom, ht(2), mOpt{name: "ALICE"})
	addM(t, db, hRoom, ht(3), mOpt{name: "Alice", status: "ignored", reason: "not_allowed"})
	addM(t, db, hRoom, ht(4), mOpt{name: "Alice", status: "ignored", reason: "denied: user"})
	for n, reason := range store.WithheldReasons {
		addM(t, db, hRoom, ht(20+n), mOpt{name: "Alice", status: "ignored", reason: reason})
	}
	b1 := addM(t, db, hRoom, ht(5), mOpt{sender: hBob, name: "Bob"})
	addS(t, db, hRoom, ht(6), "message", "sent", "", "")
	addO(t, db, hRoom, ht(7), "question", "x", nil, "", "")
	addM(t, db, hOther, ht(8), mOpt{name: "Alice"})

	rows, _ := feed(t, db, store.FeedQuery{SenderName: "alice"})
	if want := []string{fmt.Sprintf("m%d", a1), fmt.Sprintf("m%d", a2)}; !slices.Equal(ids(rows), want) {
		t.Errorf("by name = %v, want %v", ids(rows), want)
	}
	rows, _ = feed(t, db, store.FeedQuery{SenderDigest: digest(hBob)})
	if want := []string{fmt.Sprintf("m%d", b1)}; !slices.Equal(ids(rows), want) {
		t.Errorf("by digest = %v, want %v", ids(rows), want)
	}
	rows, _ = feed(t, db, store.FeedQuery{SenderDigest: digest(hAlice)})
	if want := []string{fmt.Sprintf("m%d", a1), fmt.Sprintf("m%d", a2)}; !slices.Equal(ids(rows), want) {
		t.Errorf("by alice digest = %v, want %v", ids(rows), want)
	}
}

func TestFeed_HasMoreFlags(t *testing.T) {
	db := storetest.New(t)
	var m []int64
	for i := range 5 {
		m = append(m, addM(t, db, hRoom, ht(i), mOpt{}))
	}
	rows, more := feed(t, db, store.FeedQuery{Limit: 2})
	if want := []string{fmt.Sprintf("m%d", m[3]), fmt.Sprintf("m%d", m[4])}; !slices.Equal(ids(rows), want) || !more {
		t.Errorf("newest page = %v %v", ids(rows), more)
	}
	oldest := pos(t, db, fmt.Sprintf("m%d", m[0]))
	for _, c := range []struct {
		limit, n int
		more     bool
	}{{10, 4, false}, {4, 4, false}, {3, 3, true}} {
		rows, more = feed(t, db, store.FeedQuery{Limit: c.limit, After: oldest})
		if len(rows) != c.n || more != c.more {
			t.Errorf("after oldest, limit %d: %d rows more=%v, want %d %v", c.limit, len(rows), more, c.n, c.more)
		}
	}
}

func TestFeed_RowFields(t *testing.T) {
	db := storetest.New(t)
	mID := addM(t, db, hRoom, ht(1), mOpt{body: "photo", media: []any{"image", "image/png", 12, "IMG_1.png"}})
	exec(t, db, "UPDATE inbound SET edited_at = $1 WHERE id = $2", ht(2), mID)
	sID := addS(t, db, hRoom, ht(3), "message", "queued", "", "")
	exec(t, db, `INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256)
		VALUES ($1, 0, $2, 'a', 'text/plain', 'm.file', 1, $3), ($1, 1, $4, 'b', 'text/plain', 'm.file', 1, $5)`,
		sID, uuid.New(), "0000", uuid.New(), "1111")
	rows, _ := feed(t, db, store.FeedQuery{})
	m, s := rows[0], rows[1]
	if *m.Sender != hAlice || *m.SenderName != "Alice A" || *m.Body != "photo" || !m.Edited || m.Redacted {
		t.Errorf("inbound row = %+v", m)
	}
	if *m.MediaKind != "image" || *m.MediaMime != "image/png" || *m.MediaSize != 12 || *m.MediaName != "IMG_1.png" || m.Files != 0 {
		t.Errorf("media = %+v", m)
	}
	if s.Sender != nil || *s.Body != "from agent" || s.Status != "queued" || s.Files != 2 || s.MediaKind != nil {
		t.Errorf("send row = %+v", s)
	}
	if strings.Contains(fmt.Sprintf("%+v", rows), "mxc") {
		t.Error("the media address is in the feed")
	}
}

func TestWithheld(t *testing.T) {
	for reason, want := range map[string]string{
		"not_allowed": "denied", "denied: user": "denied", "denied: facebook": "denied", "room_encrypted": "encrypted",
		"room_infrastructure": "infrastructure", "unsupported_content": "unsupported",
		"history": "", "": "", "paused": "", "not_mentioned": "", "redacted": "", "denied": "",
	} {
		if got := store.Withheld(reason); got != want {
			t.Errorf("Withheld(%q) = %q, want %q", reason, got, want)
		}
	}
}
