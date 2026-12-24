package roomops_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const (
	bot   = "@bot:example.com"
	alice = "@facebook_111:example.com"
	bob   = "@facebook_222:example.com"
	roomA = "!alpha:example.com"
	roomB = "!bravo:example.com"
)

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func identity() config.Identity {
	return config.Identity{UserID: bot, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)}
}

func testValues() settings.Values {
	v := settings.DefaultValues()
	v.DefaultPolicy, v.GroupTrigger = "deny", "mention"
	v.Limits.Turns.MaxQueuedPerRoom, v.Limits.Turns.MediaMentionWindow = 20, 120*time.Second
	return v
}

type db struct {
	t    *testing.T
	p    *pgxpool.Pool
	sets *kube.Store
	cl   *crdtest.Cluster
	n    int
}

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

// cluster is the one of the running test: runCLI points the commands at it.
var cluster *crdtest.Cluster

// open starts a store on the objects of the test's namespace.
func (d *db) open(v settings.Values) *kube.Store {
	d.t.Helper()
	st, err := kube.Open(d.t.Context(), kube.Options{Config: d.cl.Config, Namespace: d.cl.Namespace, Instance: "any-agents-matrix-connector", Pool: d.p, Values: v})
	if err != nil {
		d.t.Fatal(err)
	}
	d.t.Cleanup(st.Close)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := st.Current(d.t.Context()); err == nil {
			return st
		} else if time.Now().After(deadline) {
			d.t.Fatal(err)
		}
	}
}

// confirm stands in for the working process: it sets observedGeneration of every room object.
func (d *db) confirm() {
	ctx, stop := context.WithCancel(d.t.Context())
	done := make(chan struct{})
	d.t.Cleanup(func() { stop(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			var rooms v1alpha1.MatrixRoomList
			if d.cl.Client.List(ctx, &rooms, client.InNamespace(d.cl.Namespace)) == nil {
				for i := range rooms.Items {
					if r := &rooms.Items[i]; r.Status.ObservedGeneration < r.Generation {
						r.Status.ObservedGeneration = r.Generation
						_ = d.cl.Client.Status().Update(ctx, r)
					}
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
}

func newDB(t *testing.T) *db {
	p := storetest.New(t)
	d := &db{t: t, p: p, cl: crdtest.New(t)}
	cluster = d.cl
	d.sets = d.open(testValues())
	d.confirm()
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

// snapshot is every row the room commands may change, as JSON: the messages, the access rules and
// the settings of the rooms.
func (d *db) snapshot() string {
	d.t.Helper()
	rows := scalar[string](d.t, d.p, "SELECT COALESCE(json_agg(i ORDER BY id), '[]')::text FROM inbound i")
	return rows + d.settingsJSON(roomA, roomB)
}

// settingsJSON is the rules and the settings of the rooms, with the version of each, as JSON.
func (d *db) settingsJSON(rooms ...string) string {
	d.t.Helper()
	snap, err := d.sets.Current(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	out := []any{snap.Rules()}
	for _, r := range rooms {
		out = append(out, snap.Room(r), snap.RoomVersion(r))
	}
	b, err := json.Marshal(out)
	if err != nil {
		d.t.Fatal(err)
	}
	return string(b)
}

// roomState is the settings of the rooms and the notes, as JSON.
func (d *db) roomState() string {
	d.t.Helper()
	return d.settingsJSON(roomA, roomB) + scalar[string](d.t, d.p, "SELECT COALESCE(json_agg(n ORDER BY room_id, section), '[]')::text FROM room_note_sections n")
}

// room is the settings of the room.
func (d *db) room(roomID string) store.RoomSettings {
	d.t.Helper()
	snap, err := d.sets.Current(d.t.Context())
	if err != nil {
		d.t.Fatal(err)
	}
	return snap.Room(roomID)
}
