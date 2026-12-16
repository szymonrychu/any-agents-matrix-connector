package configmove_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

const instance = "kagent-matrix-connector"

// env is one cluster namespace and one database.
type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	url  string
	c    *crdtest.Cluster
	out  *bytes.Buffer
	// clientCalls counts how often the move asked for a client of the cluster.
	clientCalls atomic.Int32
	// beforeClient, when set, runs when the move asks for the client.
	beforeClient func()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	url := storetest.EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	pool, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &env{t: t, pool: pool, url: url, c: crdtest.New(t), out: &bytes.Buffer{}}
}

func (e *env) opts() configmove.Options {
	return configmove.Options{
		URL: e.url, Namespace: e.c.Namespace, Instance: instance, Version: "0.2.0-test", Out: e.out,
		LockWait: 2 * time.Second, ConnectorWait: 2 * time.Second, ConnectorPoll: 20 * time.Millisecond,
		Client: func() (client.Client, error) {
			e.clientCalls.Add(1)
			if e.beforeClient != nil {
				e.beforeClient()
			}
			return e.c.Client, nil
		},
	}
}

func (e *env) migrate(mode configmove.Mode) error {
	e.t.Helper()
	e.out.Reset()
	return configmove.Migrate(e.t.Context(), e.opts(), mode)
}

func (e *env) mustMigrate(mode configmove.Mode) {
	e.t.Helper()
	if err := e.migrate(mode); err != nil {
		e.t.Fatalf("migrate: %v\n%s", err, e.out)
	}
}

func ptr[T any](v T) *T { return &v }

func (e *env) rule(list, kind, value string, note, preamble *string) store.AccessRule {
	e.t.Helper()
	r, err := store.AddRule(e.t.Context(), e.pool, store.AccessRule{List: list, Kind: kind, Value: value, Note: note, Preamble: preamble})
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) room(roomID string, p store.RoomSettingsPatch) {
	e.t.Helper()
	if _, err := store.SetRoomSettings(e.t.Context(), e.pool, roomID, p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sql(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.t.Context(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// helm applies an object as helm does: server-side apply with the manager helm.
func (e *env) helm(kind, name string, spec map[string]any) {
	e.t.Helper()
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": v1alpha1.GroupVersion.String(), "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": e.c.Namespace}, "spec": spec,
	}}
	if err := e.c.Client.Apply(e.t.Context(), client.ApplyConfigurationFromUnstructured(u), client.FieldOwner("helm"), client.ForceOwnership); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) key(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: e.c.Namespace, Name: name}
}

func (e *env) getRule(name string) *v1alpha1.MatrixAccessRule {
	e.t.Helper()
	var o v1alpha1.MatrixAccessRule
	if err := e.c.Client.Get(e.t.Context(), e.key(name), &o); err != nil {
		e.t.Fatal(err)
	}
	return &o
}

func (e *env) getRoom(name string) *v1alpha1.MatrixRoom {
	e.t.Helper()
	var o v1alpha1.MatrixRoom
	if err := e.c.Client.Get(e.t.Context(), e.key(name), &o); err != nil {
		e.t.Fatal(err)
	}
	return &o
}

func (e *env) getConnector() *v1alpha1.MatrixConnector {
	e.t.Helper()
	var o v1alpha1.MatrixConnector
	if err := e.c.Client.Get(e.t.Context(), e.key(instance), &o); err != nil {
		e.t.Fatal(err)
	}
	return &o
}

func (e *env) count() (rules, rooms int) {
	e.t.Helper()
	var rl v1alpha1.MatrixAccessRuleList
	var ro v1alpha1.MatrixRoomList
	if err := e.c.Client.List(e.t.Context(), &rl, client.InNamespace(e.c.Namespace)); err != nil {
		e.t.Fatal(err)
	}
	if err := e.c.Client.List(e.t.Context(), &ro, client.InNamespace(e.c.Namespace)); err != nil {
		e.t.Fatal(err)
	}
	return len(rl.Items), len(ro.Items)
}

func (e *env) mark() *store.ConfigMigration {
	e.t.Helper()
	m, err := store.GetConfigMigration(e.t.Context(), e.pool)
	if err != nil {
		e.t.Fatal(err)
	}
	return m
}

// line is the output line that names the object.
func line(out, name string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, name) {
			return l
		}
	}
	return ""
}

// seed is the configuration of a deployment that has used every table.
type seeded struct {
	allowUser, allowRoom, denyName, denyUser, allowFB store.AccessRule
}

func (e *env) seed() seeded {
	e.t.Helper()
	var s seeded
	s.allowUser = e.rule("allow", "user", "@alice:example.com", ptr("the owner"), nil)
	gap := e.rule("allow", "alias", "#gone:example.com", nil, nil)
	s.allowRoom = e.rule("allow", "room", "!r1:example.com", nil, ptr("Hello {{.Sender}}"))
	s.denyName = e.rule("deny", "display_name", "Mallory Example", ptr("seen before"), nil)
	s.denyUser = e.rule("deny", "user", "@bad:example.com", nil, nil)
	s.allowFB = e.rule("allow", "facebook", "1234567890", nil, nil)
	if ok, err := store.DeleteRule(e.t.Context(), e.pool, gap.ID); err != nil || !ok {
		e.t.Fatal(ok, err)
	}
	e.room("!r1:example.com", store.RoomSettingsPatch{Agent: store.Put("kagent/chat"), Trigger: store.Put("all"),
		AgentsMayInitiate: store.Put(true), AgentsMaySendFiles: store.Put(true), AnonymizeNames: store.Put(true),
		Paused: store.Put(true), AgentAliases: store.Put([]string{"bot", "helper"})})
	e.room("!r2:example.com", store.RoomSettingsPatch{Paused: store.Put(true)})
	e.room("!r3:example.com", store.RoomSettingsPatch{AgentAliases: store.Put([]string{"b"})})
	if _, err := store.SetSettings(e.t.Context(), e.pool, store.SettingsPatch{DefaultAgent: store.Put("kagent/default"), Preamble: store.Put("Welcome {{.Sender}}")}); err != nil {
		e.t.Fatal(err)
	}
	if err := store.SetAgentPermission(e.t.Context(), e.pool, "kagent/chat", true); err != nil {
		e.t.Fatal(err)
	}
	if err := store.SetAgentPermission(e.t.Context(), e.pool, "kagent/other", false); err != nil {
		e.t.Fatal(err)
	}
	return s
}

// chart makes the MatrixConnector object as the chart does, with limits of its own.
func (e *env) chart() {
	e.t.Helper()
	e.helm("MatrixConnector", instance, map[string]any{
		"turns":  map[string]any{"runTimeout": "4h"},
		"agents": []any{map[string]any{"namespace": "kagent", "name": "chat", "runTimeout": "4h"}},
	})
}

// holdLock holds the lock of the working process on a connection of its own, as a working process
// does, until the returned function is called.
func holdLock(t *testing.T, e *env) (release func()) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), e.url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(), "SELECT pg_advisory_lock($1)", store.WorkerLockID); err != nil {
		t.Fatal(err)
	}
	return sync.OnceFunc(func() { _ = conn.Close(context.Background()) })
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type metaDuration = metav1.Duration
