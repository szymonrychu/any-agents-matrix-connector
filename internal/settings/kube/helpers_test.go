package kube

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }

const instance = "any-agents-matrix-connector"

// link is a connection to the API server that a test can cut and restore: while it is cut every
// request fails at once and every open response, a watch too, is closed.
type link struct {
	mu   sync.Mutex
	down bool
	// answer, when not 0, is the status code that every request gets without reaching the server.
	answer int
	// hang makes every request wait until its context ends.
	hang bool
	// watches counts the requests that open a watch.
	watches atomic.Int32
	open    map[*trackedBody]struct{}
}

type trackedBody struct {
	io.ReadCloser
	l *link
}

func (b *trackedBody) Close() error {
	b.l.mu.Lock()
	delete(b.l.open, b)
	b.l.mu.Unlock()
	return b.ReadCloser.Close()
}

type linkTransport struct {
	rt http.RoundTripper
	l  *link
}

var errLinkDown = errors.New("connection refused (test link is down)")

func (t linkTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Query().Get("watch") == "true" {
		t.l.watches.Add(1)
	}
	t.l.mu.Lock()
	down, answer := t.l.down, t.l.answer
	t.l.mu.Unlock()
	if down {
		return nil, errLinkDown
	}
	if t.l.isHanging() {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if answer != 0 {
		return &http.Response{StatusCode: answer, Status: http.StatusText(answer), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Request: r,
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"refused by the test","code":` + strconv.Itoa(answer) + `}`))}, nil
	}
	resp, err := t.rt.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	b := &trackedBody{ReadCloser: resp.Body, l: t.l}
	t.l.mu.Lock()
	defer t.l.mu.Unlock()
	if t.l.down {
		_ = resp.Body.Close()
		return nil, errLinkDown
	}
	if t.l.open == nil {
		t.l.open = map[*trackedBody]struct{}{}
	}
	t.l.open[b] = struct{}{}
	resp.Body = b
	return resp, nil
}

func (l *link) cut() {
	l.mu.Lock()
	l.down = true
	open := l.open
	l.open = nil
	l.mu.Unlock()
	for b := range open {
		_ = b.ReadCloser.Close()
	}
}

func (l *link) restore() {
	l.mu.Lock()
	l.down, l.answer, l.hang = false, 0, false
	l.mu.Unlock()
}

func (l *link) isHanging() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.hang
}

func (l *link) setHang(on bool) {
	l.mu.Lock()
	l.hang = on
	l.mu.Unlock()
}

// answerWith makes every request fail with the status code, as a server that is up but refuses.
func (l *link) answerWith(code int) {
	l.mu.Lock()
	l.answer = code
	l.mu.Unlock()
}

func (l *link) wrap(cfg *rest.Config) *rest.Config {
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return linkTransport{rt: rt, l: l} })
	return cfg
}

// flakyDB is a database that a test can switch off.
type flakyDB struct {
	store.DB
	down atomic.Bool
}

var errDBDown = errors.New("database away (test)")

func (d *flakyDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if d.down.Load() {
		return pgconn.CommandTag{}, errDBDown
	}
	return d.DB.Exec(ctx, sql, args...)
}

func (d *flakyDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if d.down.Load() {
		return nil, errDBDown
	}
	return d.DB.Query(ctx, sql, args...)
}

func (d *flakyDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if d.down.Load() {
		return errRow{errDBDown}
	}
	return d.DB.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// rig is one store on a test cluster.
type rig struct {
	*Store
	c    *crdtest.Cluster
	db   *flakyDB
	link *link
}

type rigOptions struct {
	cluster *crdtest.Cluster
	db      store.DB
	values  *settings.Values
	mod     func(*Options)
	// notReady skips waiting for the first snapshot.
	notReady bool
	// linkDown opens the store with the API server cut.
	linkDown bool
}

func newRig(t *testing.T, ro rigOptions) *rig {
	t.Helper()
	if ro.cluster == nil {
		ro.cluster = crdtest.New(t)
	}
	if ro.db == nil {
		ro.db = storetest.New(t)
	}
	r := &rig{c: ro.cluster, db: &flakyDB{DB: ro.db}, link: &link{}}
	if ro.linkDown {
		r.link.cut()
	}
	v := settings.DefaultValues()
	if ro.values != nil {
		v = *ro.values
	}
	o := Options{Config: r.link.wrap(r.c.Config), Namespace: r.c.Namespace, Instance: instance, Pool: r.db, Values: v, RetryMax: 500 * time.Millisecond}
	if ro.mod != nil {
		ro.mod(&o)
	}
	s, err := Open(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	r.Store = s
	if !ro.notReady {
		r.ready(t)
	}
	return r
}

// eventually waits for cond, at most 20 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *rig) ready(t *testing.T) {
	t.Helper()
	eventually(t, "the first snapshot", func() bool { _, err := r.Current(t.Context()); return err == nil })
}

func (r *rig) snap(t *testing.T) *settings.Snapshot {
	t.Helper()
	s, err := r.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (r *rig) create(t *testing.T, obj interface{ GetName() string }) {
	t.Helper()
	switch o := obj.(type) {
	case *v1alpha1.MatrixRoom:
		o.Namespace = r.c.Namespace
		if err := r.c.Client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	case *v1alpha1.MatrixAccessRule:
		o.Namespace = r.c.Namespace
		if err := r.c.Client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	case *v1alpha1.MatrixConnector:
		o.Namespace = r.c.Namespace
		if err := r.c.Client.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown object %T", obj)
	}
}

func roomObject(name, roomID string) *v1alpha1.MatrixRoom {
	return &v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.MatrixRoomSpec{RoomID: roomID}}
}

func ruleObject(name string, list v1alpha1.Policy, kind v1alpha1.RuleKind, value string) *v1alpha1.MatrixAccessRule {
	return &v1alpha1.MatrixAccessRule{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.MatrixAccessRuleSpec{List: list, Kind: kind, Value: value}}
}

func withNS(o *v1alpha1.MatrixAccessRule, ns string) *v1alpha1.MatrixAccessRule {
	o.Namespace = ns
	return o
}
