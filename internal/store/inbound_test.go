package store_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

var t0 = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

const alice = "@u:example.com"

func msg(eventID string) store.Message {
	return store.Message{EventID: eventID, RoomID: room, Sender: alice, Body: "body " + eventID, At: t0,
		Raw: json.RawMessage(`{"event_id":"` + eventID + `"}`)}
}

func put(t *testing.T, db store.DB, in store.NewInbound) bool {
	t.Helper()
	if in.Status == "" {
		in.Status = "new"
	}
	ok, err := store.InsertInbound(t.Context(), db, in)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func statuses(t *testing.T, db store.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(t.Context(), "SELECT event_id, status FROM inbound")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			t.Fatal(err)
		}
		got[id] = status
	}
	return got
}

func rowOf(t *testing.T, db store.DB, eventID string) store.Inbound {
	t.Helper()
	id := scalar[int64](t, db, "SELECT id FROM inbound WHERE event_id = $1", eventID)
	in, err := store.InboundByID(t.Context(), db, id)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func TestInsertInbound_Idempotent(t *testing.T) {
	db := storetest.New(t)
	if !put(t, db, store.NewInbound{Message: msg("$1"), Mentioned: true}) {
		t.Error("first insert reported a known event")
	}
	if put(t, db, store.NewInbound{Message: msg("$1"), Status: "ignored", Reason: "dup"}) {
		t.Error("second insert reported a new event")
	}
	if got := scalar[string](t, db, "SELECT status FROM inbound"); got != "new" {
		t.Errorf("status = %s, the first insert must win", got)
	}
	if n, err := store.CountNew(t.Context(), db, room); err != nil || n != 1 {
		t.Errorf("CountNew = %d, %v, want 1", n, err)
	}
	put(t, db, store.NewInbound{Message: msg("$2"), Status: "ignored", Reason: "not_allowed"})
	if n, _ := store.CountNew(t.Context(), db, room); n != 1 {
		t.Errorf("CountNew = %d after an ignored row, want 1", n)
	}
}

func TestInsertInbound_MediaRoundTrip(t *testing.T) {
	db := storetest.New(t)
	m := msg("$m")
	m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/p", Mime: "image/jpeg", Name: "IMG_1.jpg", Size: 1234, W: 30, H: 20}
	put(t, db, store.NewInbound{Message: m})
	put(t, db, store.NewInbound{Message: msg("$t")})
	got := rowOf(t, db, "$m")
	if got.MediaKind == nil || *got.MediaKind != "image" || *got.MediaURL != "mxc://example.com/p" || *got.MediaMime != "image/jpeg" ||
		*got.MediaSize != 1234 || *got.MediaName != "IMG_1.jpg" || *got.MediaW != 30 || *got.MediaH != 20 {
		t.Errorf("media columns = %+v", got)
	}
	if got.MediaStatus != nil || got.MediaReason != nil {
		t.Errorf("media outcome is set on a new row: %+v", got)
	}
	if plain := rowOf(t, db, "$t"); plain.MediaKind != nil || plain.MediaURL != nil || plain.MediaSize != nil {
		t.Errorf("a text row has media columns: %+v", plain)
	}
}

func TestInsertInbound_ReplySourceAndSenderName(t *testing.T) {
	db := storetest.New(t)
	exec(t, db, "INSERT INTO users (user_id, display_name) VALUES ($1, 'Alice')", alice)
	m := msg("$h")
	m.ReplyTo = "$a"
	put(t, db, store.NewInbound{Message: m, Status: "ignored", Reason: store.ReasonHistory, Source: "history"})
	got := rowOf(t, db, "$h")
	if got.ReplyToEventID == nil || *got.ReplyToEventID != "$a" || got.Source != "history" || got.Redacted || got.EditedAt != nil {
		t.Errorf("row = %+v", got)
	}
	if got.SenderName == nil || *got.SenderName != "Alice" {
		t.Errorf("sender_name = %v, want Alice", got.SenderName)
	}
	if got.OriginTS == nil || !got.OriginTS.Equal(t0) {
		t.Errorf("origin_ts = %v", got.OriginTS)
	}
}

func TestInsertInbound_RefusesWrongStatus(t *testing.T) {
	db := storetest.New(t)
	for _, in := range []store.NewInbound{
		{Message: msg("$h"), Status: "new", Source: "history"},
		{Message: msg("$s"), Status: "handled"},
	} {
		if _, err := store.InsertInbound(t.Context(), db, in); err == nil {
			t.Errorf("%+v was stored", in)
		}
	}
}

// TestSync_WithheldBodyHasNoRaw is the store half of the matching sync test: a row that withholds
// its body keeps neither the body nor the raw event, and the schema refuses a raw event without body.
func TestInsertInbound_WithheldBodyHasNoRaw(t *testing.T) {
	db := storetest.New(t)
	m := msg("$d")
	m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/p"}
	for i, reason := range []string{"denied: room", "denied: facebook", store.ReasonRoomEncrypted, store.ReasonRoomInfrastructure, store.ReasonUnsupportedContent} {
		m.EventID = "$w" + string(rune('a'+i))
		put(t, db, store.NewInbound{Message: m, Status: "ignored", Reason: reason})
		got := rowOf(t, db, m.EventID)
		if got.Body != nil || got.Raw != nil || got.MediaKind != nil || got.MediaURL != nil {
			t.Errorf("reason %q kept body %v raw %s media %v", reason, got.Body, got.Raw, got.MediaKind)
		}
	}
	// A text the policy only refuses for now (not_allowed, paused) keeps its text and raw event.
	m.EventID = "$keep"
	put(t, db, store.NewInbound{Message: m, Status: "ignored", Reason: "not_allowed"})
	if got := rowOf(t, db, "$keep"); got.Body == nil || got.Raw == nil {
		t.Errorf("not_allowed lost its body: %+v", got)
	}
	violates(t, db, "23514", "inbound_raw_check", "UPDATE inbound SET body = NULL WHERE event_id = '$keep'")
}

func TestStoreHistoryEvent(t *testing.T) {
	db := storetest.New(t)
	ok, err := store.StoreHistoryEvent(t.Context(), db, msg("$h1"), store.ReasonHistory)
	if err != nil || !ok {
		t.Fatalf("StoreHistoryEvent = %v, %v", ok, err)
	}
	got := rowOf(t, db, "$h1")
	if got.Source != "history" || got.Status != "ignored" || got.Reason == nil || *got.Reason != "history" || got.Body == nil || got.Raw == nil {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.StoreHistoryEvent(t.Context(), db, msg("$h1"), store.ReasonHistory); ok {
		t.Error("a second store of the same event reported it as new")
	}
	if _, err := store.StoreHistoryEvent(t.Context(), db, msg("$h2"), "denied: room"); err != nil {
		t.Fatal(err)
	}
	if got := rowOf(t, db, "$h2"); got.Body != nil || got.Raw != nil {
		t.Errorf("a denied history row kept body %v raw %s", got.Body, got.Raw)
	}
	if _, err := store.StoreHistoryEvent(t.Context(), db, msg("$h3"), store.ReasonRedacted); err != nil {
		t.Fatal(err)
	}
	if got := rowOf(t, db, "$h3"); got.Body != nil || got.Raw != nil || !got.Redacted {
		t.Errorf("a redacted history row = %+v", got)
	}
}

func TestApplyEdit_SameSenderNewerWins(t *testing.T) {
	db := storetest.New(t)
	put(t, db, store.NewInbound{Message: msg("$e")})
	t1 := t0.Add(5 * time.Minute)
	if ok, err := store.ApplyEdit(t.Context(), db, room, "$e", alice, "new", t1); err != nil || !ok {
		t.Fatalf("ApplyEdit = %v, %v", ok, err)
	}
	if got := rowOf(t, db, "$e"); *got.Body != "new" || got.EditedAt == nil || !got.EditedAt.Equal(t1) {
		t.Errorf("row = %+v", got)
	}
	if ok, _ := store.ApplyEdit(t.Context(), db, room, "$e", alice, "older", t0.Add(time.Millisecond)); ok {
		t.Error("an older edit was applied")
	}
	if got := rowOf(t, db, "$e"); *got.Body != "new" {
		t.Errorf("body = %s", *got.Body)
	}
}

func TestApplyEdit_OtherSenderWithheldOrRedactedIgnored(t *testing.T) {
	db := storetest.New(t)
	t1 := t0.Add(5 * time.Minute)
	put(t, db, store.NewInbound{Message: msg("$e")})
	put(t, db, store.NewInbound{Message: msg("$w"), Status: "ignored", Reason: "denied: user"})
	put(t, db, store.NewInbound{Message: msg("$r")})
	if _, err := store.ApplyRedaction(t.Context(), db, room, "$r"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ id, sender string }{{"$e", "@other:example.com"}, {"$w", alice}, {"$r", alice}, {"$nope", alice}} {
		if ok, err := store.ApplyEdit(t.Context(), db, room, c.id, c.sender, "x", t1); err != nil || ok {
			t.Errorf("edit of %s by %s: %v, %v", c.id, c.sender, ok, err)
		}
	}
	if got := rowOf(t, db, "$e"); *got.Body != "body $e" {
		t.Errorf("body = %s", *got.Body)
	}
}

func TestApplyRedaction_BlanksBodyRawAndMedia(t *testing.T) {
	db := storetest.New(t)
	m := msg("$m")
	m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/y", Mime: "image/png", Size: 5, Name: "a.png", W: 2, H: 3}
	put(t, db, store.NewInbound{Message: m})
	if ok, err := store.ApplyRedaction(t.Context(), db, room, "$m"); err != nil || !ok {
		t.Fatalf("ApplyRedaction = %v, %v", ok, err)
	}
	got := rowOf(t, db, "$m")
	if !got.Redacted || got.Body != nil || got.Raw != nil || got.MediaKind != nil || got.MediaURL != nil || got.MediaName != nil ||
		got.MediaMime != nil || got.MediaSize != nil || got.MediaW != nil || got.MediaH != nil {
		t.Errorf("row = %+v", got)
	}
	for _, id := range []string{"$m", "$unknown"} {
		if ok, _ := store.ApplyRedaction(t.Context(), db, room, id); ok {
			t.Errorf("redaction of %s reported a change", id)
		}
	}
}

func TestApplyRedaction_QueuedRowIsIgnored(t *testing.T) {
	db := storetest.New(t)
	put(t, db, store.NewInbound{Message: msg("$n")})
	put(t, db, store.NewInbound{Message: msg("$d"), Status: "ignored", Reason: "x"})
	exec(t, db, "UPDATE inbound SET status = 'handled' WHERE event_id = '$d'")
	for _, id := range []string{"$n", "$d"} {
		if _, err := store.ApplyRedaction(t.Context(), db, room, id); err != nil {
			t.Fatal(err)
		}
	}
	if got := rowOf(t, db, "$n"); got.Status != "ignored" || got.Reason == nil || *got.Reason != store.ReasonRedacted {
		t.Errorf("queued row = %+v", got)
	}
	if got := rowOf(t, db, "$d"); got.Status != "handled" {
		t.Errorf("handled row status = %s", got.Status)
	}
}

func TestOldestSyncEventID_SkipsHistoryRows(t *testing.T) {
	db := storetest.New(t)
	get := func() string {
		id, err := store.OldestSyncEventID(t.Context(), db, room)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if got := get(); got != "" {
		t.Errorf("without rows = %q", got)
	}
	at := func(m store.Message, d time.Duration) store.Message { m.At = t0.Add(d); return m }
	put(t, db, store.NewInbound{Message: at(msg("$hist"), -24*time.Hour), Status: "ignored", Source: "history"})
	put(t, db, store.NewInbound{Message: at(msg("$s2"), time.Minute)})
	put(t, db, store.NewInbound{Message: at(msg("$s1"), 0)})
	other := at(msg("$other"), -48*time.Hour)
	other.RoomID = "!b:example.com"
	put(t, db, store.NewInbound{Message: other})
	if got := get(); got != "$s1" {
		t.Errorf("oldest = %q, want $s1", got)
	}
}

func photoAt(id string, at time.Time, sender, reason string, withMedia bool) store.NewInbound {
	m := msg(id)
	m.At, m.Sender, m.Body = at, sender, ""
	if withMedia {
		m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/p", Mime: "image/jpeg", Size: 1234, Name: "IMG_1.jpg", W: 30, H: 20}
	}
	return store.NewInbound{Message: m, Status: "ignored", Reason: reason}
}

func TestPromoteMedia_BeforeMention(t *testing.T) {
	db := storetest.New(t)
	mention := t0.Add(10 * time.Minute)
	put(t, db, photoAt("$30", mention.Add(-30*time.Second), alice, "not_mentioned", true))
	put(t, db, photoAt("$100", mention.Add(-100*time.Second), alice, "not_mentioned", true))
	put(t, db, photoAt("$130", mention.Add(-130*time.Second), alice, "not_mentioned", true))
	put(t, db, photoAt("$text", mention.Add(-10*time.Second), alice, "not_mentioned", false))
	put(t, db, photoAt("$denied", mention.Add(-10*time.Second), alice, "not_allowed", true))
	n, err := store.PromoteMedia(t.Context(), db, room, alice, mention, 120*time.Second, 10)
	if err != nil || n != 2 {
		t.Fatalf("PromoteMedia = %d, %v, want 2", n, err)
	}
	got := statuses(t, db)
	if got["$30"] != "new" || got["$100"] != "new" || got["$130"] != "ignored" || got["$text"] != "ignored" || got["$denied"] != "ignored" {
		t.Errorf("statuses = %v", got)
	}
	if r := scalar[*string](t, db, "SELECT reason FROM inbound WHERE event_id = '$30'"); r != nil {
		t.Errorf("promoted reason = %v, want null", *r)
	}
}

func TestPromoteMedia_OtherSenderAndRoomUntouched(t *testing.T) {
	db := storetest.New(t)
	put(t, db, photoAt("$mine", t0, alice, "not_mentioned", true))
	put(t, db, photoAt("$theirs", t0, "@v:example.com", "not_mentioned", true))
	other := photoAt("$other_room", t0, alice, "not_mentioned", true)
	other.RoomID = "!b:example.com"
	put(t, db, other)
	n, err := store.PromoteMedia(t.Context(), db, room, alice, t0, 120*time.Second, 10)
	if err != nil || n != 1 {
		t.Fatalf("PromoteMedia = %d, %v, want 1", n, err)
	}
	got := statuses(t, db)
	if got["$mine"] != "new" || got["$theirs"] != "ignored" || got["$other_room"] != "ignored" {
		t.Errorf("statuses = %v", got)
	}
}

func TestPromoteMedia_RespectsQueueCap(t *testing.T) {
	db := storetest.New(t)
	mention := t0.Add(10 * time.Minute)
	for _, s := range []int{10, 20, 30} {
		put(t, db, photoAt("$"+string(rune('a'+s/10)), mention.Add(-time.Duration(s)*time.Second), alice, "not_mentioned", true))
	}
	n, err := store.PromoteMedia(t.Context(), db, room, alice, mention, 120*time.Second, 2)
	if err != nil || n != 2 {
		t.Fatalf("PromoteMedia = %d, %v, want 2", n, err)
	}
	got := statuses(t, db)
	if got["$b"] != "new" || got["$c"] != "new" || got["$d"] != "ignored" {
		t.Errorf("statuses = %v: the newest two must be promoted", got)
	}
	if n, _ := store.PromoteMedia(t.Context(), db, room, alice, mention, 120*time.Second, 0); n != 0 {
		t.Errorf("limit 0 promoted %d", n)
	}
}

func TestRecentAcceptedMention(t *testing.T) {
	db := storetest.New(t)
	m := msg("$m")
	m.At = t0
	put(t, db, store.NewInbound{Message: m, Mentioned: true})
	later := t0.Add(60 * time.Second)
	check := func(roomID, sender string, when time.Time, want bool, what string) {
		t.Helper()
		got, err := store.RecentAcceptedMention(t.Context(), db, roomID, sender, when, 120*time.Second)
		if err != nil || got != want {
			t.Errorf("%s: %v, %v, want %v", what, got, err, want)
		}
	}
	check(room, alice, later, true, "within the window")
	check(room, "@v:example.com", later, false, "other sender")
	check("!b:example.com", alice, later, false, "other room")
	check(room, alice, t0.Add(121*time.Second), false, "too late")
	exec(t, db, "UPDATE inbound SET status = 'handled'")
	check(room, alice, later, true, "a handled mention still counts")
	exec(t, db, "UPDATE inbound SET status = 'ignored', reason = 'not_allowed'")
	check(room, alice, later, false, "an ignored mention does not")
}
