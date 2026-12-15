package roomops_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot   = "@bot:example.com"
	alice = "@facebook_111:example.com"
	bob   = "@facebook_222:example.com"
	roomA = "!alpha:example.com"
	roomB = "!bravo:example.com"
)

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func policyConfig() config.Policy {
	return config.Policy{
		Identity:           config.Identity{UserID: bot, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)},
		RoomPolicy:         config.RoomPolicy{DefaultPolicy: "deny", GroupTrigger: "mention"},
		MaxQueuedPerRoom:   20,
		MediaMentionWindow: 120 * time.Second,
	}
}

type db struct {
	t *testing.T
	p *pgxpool.Pool
	n int
}

func newDB(t *testing.T) *db {
	d := &db{t: t, p: storetest.New(t)}
	for _, room := range []string{roomA, roomB} {
		if err := store.UpsertRoom(context.Background(), d.p, store.RoomUpsert{RoomID: room, Membership: "join",
			Info: &store.RoomInfo{Kind: "dm", Name: "Alice", MemberCount: 2}, At: t0}); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func (d *db) exec(sql string, args ...any) {
	d.t.Helper()
	if _, err := d.p.Exec(context.Background(), sql, args...); err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
}

// msg stores a message as the sync would, with its raw event, and returns its event id.
func (d *db) msg(room, sender, body, status, reason string) string {
	d.t.Helper()
	d.n++
	id := fmt.Sprintf("$e%d", d.n)
	at := t0.Add(time.Duration(d.n) * time.Second)
	raw, _ := json.Marshal(map[string]any{"event_id": id, "type": "m.room.message", "sender": sender,
		"origin_server_ts": at.UnixMilli(), "content": map[string]any{"msgtype": "m.text", "body": body}})
	_, err := store.InsertInbound(context.Background(), d.p, store.NewInbound{
		Message: store.Message{EventID: id, RoomID: room, Sender: sender, Body: body, At: at, Raw: raw},
		Status:  "new", NoBody: false,
	})
	if err != nil {
		d.t.Fatal(err)
	}
	// A new row is stored as new or ignored; any other status comes later.
	d.exec("UPDATE inbound SET status = $2, reason = NULLIF($3, '') WHERE event_id = $1", id, status, reason)
	return id
}

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// snapshot is every row of the tables a room command may change, as JSON.
func (d *db) snapshot() string {
	d.t.Helper()
	return scalar[string](d.t, d.p, `SELECT json_build_array(
		(SELECT json_agg(i ORDER BY id) FROM inbound i),
		(SELECT json_agg(a ORDER BY id) FROM access_rules a),
		(SELECT json_agg(s ORDER BY room_id) FROM room_settings s))::text`)
}
