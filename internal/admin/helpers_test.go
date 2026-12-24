package admin

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const (
	bot    = "@bot:example.com"
	alice  = "@facebook_111:example.com"
	bob    = "@facebook_222:example.com"
	dm     = "!dm:example.com"
	group  = "!group:example.com"
	agent1 = "ns/helper"
)

// keyServer is a fake Keycloak: it serves the certs of one RSA key and signs tokens with it.
type keyServer struct {
	srv     *httptest.Server
	key     *rsa.PrivateKey
	kid     string
	fetches atomic.Int32
	mu      sync.Mutex
	body    []byte
}

func newKeyServer(t *testing.T) *keyServer {
	t.Helper()
	k := &keyServer{}
	k.rotate(t, "key-1")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /protocol/openid-connect/certs", func(w http.ResponseWriter, _ *http.Request) {
		k.fetches.Add(1)
		k.mu.Lock()
		defer k.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(k.body)
	})
	k.srv = httptest.NewServer(mux)
	t.Cleanup(k.srv.Close)
	return k
}

// rotate makes a new key with the key id and serves only that one from now on.
func (k *keyServer) rotate(t *testing.T, kid string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: kid, Algorithm: "RS256", Use: "sig"}}}
	body, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.key, k.kid, k.body = key, kid, body
}

func (k *keyServer) issuer() string { return k.srv.URL }

// tokenWith signs claims with key (kid as given) and returns the compact token.
func tokenWith(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: kid}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(sig).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (k *keyServer) claims() map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": k.issuer(), "sub": "owner-sub", "azp": "kagent", "groups": []string{"kagent"},
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

// token returns a good token; mod changes its claims.
func (k *keyServer) token(t *testing.T, mod ...func(map[string]any)) string {
	t.Helper()
	c := k.claims()
	for _, m := range mod {
		m(c)
	}
	k.mu.Lock()
	key, kid := k.key, k.kid
	k.mu.Unlock()
	return tokenWith(t, key, kid, c)
}

// world is a page with a database, a fake kagent and a fake Keycloak.
type world struct {
	t     *testing.T
	pool  *pgxpool.Pool
	sets  settings.Store
	fk    *fakekagent.Server
	kc    contract.Kagent
	keys  *keyServer
	cfg   config.Page
	h     http.Handler
	token string
}

func cfgFor(issuer string) config.Page {
	return config.Page{
		Identity: config.Identity{
			UserID:        bot,
			PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`),
		},
		PublicURL:  "https://kagent.example.com/matrix/",
		OIDCIssuer: issuer, OIDCClient: "kagent", OIDCGroup: "kagent",
	}
}

func testValues() settings.Values {
	v := settings.DefaultValues()
	v.DefaultPolicy, v.GroupTrigger = "deny", "mention"
	return v
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool := storetest.New(t)
	w := &world{t: t, pool: pool, sets: newStore(t, pool), fk: fakekagent.New(t), keys: newKeyServer(t)}
	kc, err := kagent.New(config.Kagent{URL: w.fk.URL, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner-1", SendTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.Close() })
	w.kc = kc
	w.fk.AddAgent(contract.AgentRef{Namespace: "ns", Name: "helper"}, "helps", true)
	w.fk.AddAgent(contract.AgentRef{Namespace: "ns", Name: "sleeper"}, "not up", false)
	w.cfg = cfgFor(w.keys.issuer())
	w.rebuild(w.kc)
	w.token = w.keys.token(t)
	return w
}

// useStore makes the page use another settings store.
func (w *world) useStore(st settings.Store) {
	w.sets = st
	w.rebuild(w.kc)
}

// rebuild makes the handler again with another kagent.
func (w *world) rebuild(k contract.Kagent) {
	h, err := New(w.pool, w.sets, k, w.cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	w.h = h
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.t.Context(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) addRoom(id, kind, name string, members ...string) {
	w.t.Helper()
	w.exec("INSERT INTO rooms (room_id, kind, name, membership, member_count, last_event_at) VALUES ($1, $2, NULLIF($3, ''), 'join', $4, now())", id, kind, name, len(members)/2)
	for n := 0; n < len(members); n += 2 {
		w.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ($1, $2, NULLIF($3, '')) ON CONFLICT (user_id) DO NOTHING",
			members[n], members[n+1], facebookOf(members[n]))
		w.exec("INSERT INTO room_members (room_id, user_id, membership, display_name) VALUES ($1, $2, 'join', $3)", id, members[n], members[n+1])
	}
}

var eventSeq int

func facebookOf(user string) string {
	local, _, _ := strings.Cut(user, ":")
	if id, ok := strings.CutPrefix(local, "@facebook_"); ok {
		return id
	}
	return ""
}

func (w *world) addInbound(room, sender, name, body, status, reason string) int64 {
	w.t.Helper()
	eventSeq++
	var id int64
	var bodyArg, reasonArg any
	if body != "" {
		bodyArg = body
	}
	if reason != "" {
		reasonArg = reason
	}
	err := w.pool.QueryRow(w.t.Context(), `INSERT INTO inbound (event_id, room_id, sender, sender_name, body, status, reason)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`, "$e"+strconv.Itoa(eventSeq), room, sender, name, bodyArg, status, reasonArg).Scan(&id)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

// req describes one request; zero values are a signed-in GET with the good token.
type req struct {
	method, path string
	host         string // the Host of the request, kagent.example.com by default
	form         url.Values
	header       http.Header
	noToken      bool
	bare         bool // a post without Sec-Fetch-Site
	token        string
}

func (w *world) do(r req) *httptest.ResponseRecorder {
	w.t.Helper()
	if r.method == "" {
		r.method = http.MethodGet
	}
	var body *strings.Reader
	if r.form != nil {
		body = strings.NewReader(r.form.Encode())
	} else {
		body = strings.NewReader("")
	}
	if r.host == "" {
		r.host = "kagent.example.com"
	}
	hr := httptest.NewRequest(r.method, "https://"+r.host+r.path, body)
	if r.form != nil {
		hr.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.method == http.MethodPost && !r.bare {
		hr.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for k, v := range r.header {
		hr.Header[k] = v
	}
	if !r.noToken {
		tok := w.token
		if r.token != "" {
			tok = r.token
		}
		hr.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, hr)
	return rec
}

func (w *world) get(path string) *httptest.ResponseRecorder { return w.do(req{path: path}) }

func (w *world) post(path string, kv ...string) *httptest.ResponseRecorder {
	w.t.Helper()
	f := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Add(kv[i], kv[i+1])
	}
	return w.do(req{method: http.MethodPost, path: path, form: f})
}

// follow reads the page a 303 points to.
func (w *world) follow(rec *httptest.ResponseRecorder) string {
	w.t.Helper()
	if rec.Code != http.StatusSeeOther {
		w.t.Fatalf("status = %d, want 303; body %q", rec.Code, rec.Body.String())
	}
	next := rec.Header().Get("Location")
	got := w.get(next)
	if got.Code != http.StatusOK {
		w.t.Fatalf("GET %s = %d", next, got.Code)
	}
	return got.Body.String()
}

// noticeKey is the n parameter of the 303 location.
func noticeKey(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("n")
}

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.t.Context(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func contains(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(body, s) {
			t.Errorf("page does not contain %q", s)
		}
	}
}

func lacks(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, s := range bad {
		if strings.Contains(body, s) {
			t.Errorf("page contains %q", s)
		}
	}
}

type pgxTx = pgx.Tx

var versionRe = regexp.MustCompile(`name="v" value="([0-9a-f-]+)"`)

// versionOf returns the value of the hidden field v of the first form on the page, the version
// of the room's settings that the form was drawn from.
func versionOf(t *testing.T, page string) string {
	t.Helper()
	m := versionRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("the page has no field v")
	}
	return m[1]
}

// bind gives the room an active binding to the session, made by a run in the status.
func (w *world) bind(room string, session uuid.UUID, runStatus string) int64 {
	w.t.Helper()
	var run int64
	err := w.pool.QueryRow(w.t.Context(), "INSERT INTO runs (room_id, agent, kind, status, session_id) VALUES ($1, $2, 'first', $3, $4) RETURNING id", room, agent1, runStatus, session).Scan(&run)
	if err != nil {
		w.t.Fatal(err)
	}
	w.exec("INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ($1, $2, $3, 'inbound', $4)", room, session, agent1, run)
	return run
}

// snap is the settings as the page reads them now.
func (w *world) snap() *settings.Snapshot {
	w.t.Helper()
	snap, err := w.sets.Current(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return snap
}

func (w *world) rules() []store.AccessRule { return w.snap().Rules() }

// countRules counts the rules of the list and kind with the value; an empty argument matches any.
func (w *world) countRules(list, kind, value string) int {
	n := 0
	for _, r := range w.rules() {
		if (list == "" || r.List == list) && (kind == "" || r.Kind == kind) && (value == "" || r.Value == value) {
			n++
		}
	}
	return n
}

func (w *world) countRuleID(id int64) int {
	n := 0
	for _, r := range w.rules() {
		if r.ID == id {
			n++
		}
	}
	return n
}

func (w *world) addRule(list, kind, value string) {
	w.t.Helper()
	if _, err := w.sets.AddRule(w.t.Context(), store.AccessRule{List: list, Kind: kind, Value: value}); err != nil {
		w.t.Fatal(err)
	}
}

// ruleByID is the rule with the id.
func (w *world) ruleByID(id int64) (store.AccessRule, bool) {
	for _, r := range w.rules() {
		if r.ID == id {
			return r, true
		}
	}
	return store.AccessRule{}, false
}

// editRule changes the rule behind the back of a page that was drawn before.
func (w *world) editRule(id int64, preamble string) {
	w.t.Helper()
	if found, err := w.sets.SetRulePreamble(w.t.Context(), id, &preamble); err != nil || !found {
		w.t.Fatalf("edit rule %d: %v %v", id, found, err)
	}
}

func (w *world) patchRoom(room string, p store.RoomSettingsPatch) {
	w.t.Helper()
	if err := w.sets.PatchRoom(w.t.Context(), room, p, nil); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) setDefaultAgent(agent string) {
	w.t.Helper()
	if err := w.sets.PatchConnector(w.t.Context(), settings.ConnectorPatch{DefaultAgent: store.Put(agent)}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) setRight(agent string, on bool) {
	w.t.Helper()
	if err := w.sets.SetAgentRight(w.t.Context(), agent, on); err != nil {
		w.t.Fatal(err)
	}
}

// configState is a line that changes whenever the rules, the room settings of the rooms named, the
// connector settings or the agent rights change.
func (w *world) configState(rooms ...string) string {
	w.t.Helper()
	snap := w.snap()
	out := []any{snap.Rules(), snap.Connector().DefaultAgent, snap.Connector().Preamble, snap.AgentRights()}
	for _, r := range rooms {
		out = append(out, snap.RoomVersion(r))
	}
	b, err := json.Marshal(out)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}
