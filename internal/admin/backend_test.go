package admin

import (
	"flag"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// backend is the settings store the tests of the page run against. The package runs twice, first
// all tests on the tables and then the tests that write settings on the objects of the cluster, so
// that the page is proven to be the same on both. The whole package twice would take more than a
// minute; the tests that only read messages, people and requests do not touch the settings store.
var backend = "tables"

// writingTests are the tests that change settings through the page or the store, or that prove the
// page changes nothing.
const writingTests = `^(TestRoomList|TestRoomPage|TestRoomAgent|TestRoomSettings|TestKagentDown|TestNewConversation|TestAllow_|TestBlock_|` +
	`TestUnblock|TestEmptyForm|TestPeople|TestRules_|TestSettings_|TestWrites_|TestNoScript|TestGet_ChangesNothing|` +
	`TestPost_OtherOriginRefused|TestPost_OnlyThePublicOrigin|TestPost_WithoutOriginAndFetchSiteRefused|TestLogin|TestKeycloakDown|` +
	`TestPreview_ChangesNothing|TestReasonsAreWordsNotCodes|TestKube_)`

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		backend = "kube"
		if f := flag.Lookup("test.run"); f != nil && f.Value.String() == "" {
			_ = f.Value.Set(writingTests)
		}
		code = m.Run()
	}
	os.Exit(crdtest.Stop(code))
}

// newStore returns an empty settings store of the backend of this run, whose snapshot is ready.
func newStore(t *testing.T, pool *pgxpool.Pool) settings.Store {
	t.Helper()
	t.Logf("settings store: %s", backend)
	if backend == "tables" {
		return settingstest.Tables(t, pool, testValues())
	}
	return openKube(t, crdtest.New(t), pool)
}

// openKube opens the settings store of the cluster, whose snapshot is ready.
func openKube(t *testing.T, c *crdtest.Cluster, pool *pgxpool.Pool) settings.Store {
	t.Helper()
	s, err := kube.Open(t.Context(), kube.Options{Config: c.Config, Namespace: c.Namespace, Instance: "kagent-matrix-connector",
		Pool: pool, Values: testValues()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := s.Current(t.Context()); err == nil {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatal("the settings of the cluster were not read within 30 seconds")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Counting table rows proves nothing about the cluster: TestGet_ChangesNothing counts the tables of
// the database and compares the snapshot, and the snapshot is only what the store built. This
// test compares the objects themselves (uid, version, generation) before and after pages that must
// change nothing.
func TestKube_PagesChangeNoObject(t *testing.T) {
	if backend != "kube" {
		t.Skip("objects exist only on the Kubernetes backend")
	}
	w := newWorld(t)
	c := crdtest.New(t)
	w.useStore(openKube(t, c, w.pool))
	w.addRoom(group, "group", "Team", alice, "Alice")
	for _, rec := range []*httptest.ResponseRecorder{
		w.post("/matrix/rules", "list", "allow", "kind", "user", "value", "@x:example.com"),
		w.post("/matrix/rooms/"+url.PathEscape(group)+"/settings", "paused", "on"),
		w.post("/matrix/settings", "default_agent", agent1),
	} {
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("setting up: %d %s", rec.Code, rec.Body)
		}
	}
	objects := func() string {
		var out []string
		var rooms v1alpha1.MatrixRoomList
		var rules v1alpha1.MatrixAccessRuleList
		var conns v1alpha1.MatrixConnectorList
		for _, l := range []client.ObjectList{&rooms, &rules, &conns} {
			if err := c.Client.List(t.Context(), l, client.InNamespace(c.Namespace)); err != nil {
				t.Fatal(err)
			}
		}
		for _, o := range rooms.Items {
			out = append(out, fmt.Sprint(o.Name, o.UID, o.ResourceVersion, o.Generation))
		}
		for _, o := range rules.Items {
			out = append(out, fmt.Sprint(o.Name, o.UID, o.ResourceVersion, o.Generation))
		}
		for _, o := range conns.Items {
			out = append(out, fmt.Sprint(o.Name, o.UID, o.ResourceVersion, o.Generation))
		}
		return strings.Join(out, "\n")
	}
	before := objects()
	if before == "" {
		t.Fatal("no objects were made by the setup")
	}
	for _, p := range []string{"/matrix/", "/matrix/rooms/" + url.PathEscape(group), "/matrix/rules", "/matrix/settings", "/matrix/people",
		"/matrix/rooms/" + url.PathEscape(group) + "/allow?agent=" + agent1, "/matrix/rules?list=deny&kind=user&value=@y:example.com"} {
		w.get(p)
		w.do(req{method: http.MethodHead, path: p})
	}
	w.post("/matrix/preview", "template", "x")
	if after := objects(); after != before {
		t.Errorf("the objects changed:\nbefore\n%s\nafter\n%s", before, after)
	}
}

// TestKube_LinksOfAwkwardRoomID: an id the CRD allows but an address does not, in links and forms.
func TestKube_LinksOfAwkwardRoomID(t *testing.T) {
	if backend != "kube" {
		t.Skip("kube backend only")
	}
	w := newWorld(t)
	odd := "!we&x=1?y#z/w:example.com"
	w.addRoom(odd, "group", "Odd room", alice, "Alice")
	w.patchRoom(odd, store.RoomSettingsPatch{Agent: store.Put("ns/helper")})
	for _, p := range []string{"/matrix/", "/matrix/rooms/" + url.PathEscape(odd)} {
		if rec := w.get(p); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d", p, rec.Code)
		}
	}
	if !strings.Contains(w.get("/matrix/").Body.String(), html.EscapeString("/matrix/rooms/"+url.PathEscape(odd))) {
		t.Errorf("no link by the escaped id in %s", w.get("/matrix/").Body)
	}
	if rec := w.post("/matrix/rooms/" + url.PathEscape(odd) + "/block"); rec.Code != http.StatusSeeOther {
		t.Errorf("block = %d", rec.Code)
	}
}
