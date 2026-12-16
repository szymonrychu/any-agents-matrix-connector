package api

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot      = "@bot:example.com"
	alice    = "@facebook_111:example.com"
	dm       = "!dm:example.com"
	other    = "!other:example.com"
	owner    = "!owner:example.com"
	console  = "system:serviceaccount:agents:console"
	audience = "kagent-matrix-connector-api"
	podToken = "pod-token-for-the-jwks"
)

// issuer is a fake key server: the cluster (JWKS) or Keycloak.
type issuer struct {
	srv  *httptest.Server
	key  *rsa.PrivateKey
	kid  string
	down bool
	mu   sync.Mutex
}

func newIssuer(t *testing.T, path string, needAuth bool) *issuer {
	t.Helper()
	is := &issuer{kid: "k1"}
	is.key = newKey(t)
	is.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		is.mu.Lock()
		defer is.mu.Unlock()
		if r.URL.Path != path || is.down || (needAuth && r.Header.Get("Authorization") != "Bearer "+podToken) {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &is.key.PublicKey, KeyID: is.kid, Algorithm: "RS256", Use: "sig"}}}
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(is.srv.Close)
	return is
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (is *issuer) sign(t *testing.T, key *rsa.PrivateKey, alg jose.SignatureAlgorithm, claims map[string]any) string {
	t.Helper()
	var k any = key
	if alg == jose.HS256 {
		k = []byte("0123456789abcdef0123456789abcdef")
	}
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: jose.JSONWebKey{Key: k, KeyID: is.kid}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(sig).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type world struct {
	t       *testing.T
	pool    *pgxpool.Pool
	sets    settings.Store
	fk      *fakekagent.Server
	kc      contract.Kagent
	cluster *issuer
	sso     *issuer
	h       http.Handler
	logs    *logBuffer
	cfg     config.API
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newWorld(t *testing.T, ownerRoom string) *world {
	t.Helper()
	w := &world{t: t, logs: &logBuffer{}}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	w.pool = storetest.New(t)
	v := settings.DefaultValues()
	v.OwnerRoom = ownerRoom
	w.sets = settingstest.Tables(t, w.pool, v)
	w.fk = fakekagent.New(t)
	kc, err := kagent.New(config.Kagent{URL: w.fk.URL, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner-1", SendTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.Close() })
	w.kc = kc
	w.fk.AddAgent(contract.AgentRef{Namespace: "ns", Name: "helper"}, "helps", true)
	w.fk.AddAgent(contract.AgentRef{Namespace: "ns", Name: "sleeper"}, "not up", false)
	if err := w.sets.PatchConnector(t.Context(), settings.ConnectorPatch{DefaultAgent: store.Put("ns/helper")}); err != nil {
		t.Fatal(err)
	}
	w.cluster = newIssuer(t, "/openid/v1/jwks", true)
	w.sso = newIssuer(t, "/protocol/openid-connect/certs", false)
	tokenFile := t.TempDir() + "/token"
	if err := writeFile(tokenFile, podToken); err != nil {
		t.Fatal(err)
	}
	w.cfg = config.API{
		Addr: ":0", Callers: []string{console}, Audience: audience,
		CallerIssuer: w.cluster.srv.URL, JWKSURL: w.cluster.srv.URL + "/openid/v1/jwks", JWKSTokenFile: tokenFile,
		PersonClients: []string{"console"}, OIDCIssuer: w.sso.srv.URL, OIDCGroup: "kagent",
		AlertLinkPrefix: "https://agents.example.com/", AlertsPerHour: 30,
	}
	w.build()
	w.addRoom(dm, "dm", "Alice Example", "join", false)
	return w
}

func (w *world) build() {
	h, err := New(Deps{Pool: w.pool, Settings: w.sets, Kagent: w.kc, Config: w.cfg, Page: config.Page{
		Identity:  config.Identity{UserID: bot, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)},
		PublicURL: "https://kagent.example.com/matrix/"}})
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

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.pool.QueryRow(w.t.Context(), sql, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *world) addRoom(id, kind, title, membership string, messageRequest bool) {
	w.t.Helper()
	w.exec("INSERT INTO rooms (room_id, kind, name, membership, message_request, member_count, last_event_at) VALUES ($1, $2, $3, $4, $5, 2, now())", id, kind, title, membership, messageRequest)
	w.exec("INSERT INTO users (user_id, display_name, facebook_id) VALUES ($1, $2, '111') ON CONFLICT DO NOTHING", alice, "Alice Example")
	w.exec("INSERT INTO room_members (room_id, user_id, membership, display_name) VALUES ($1, $2, 'join', 'Alice Example')", id, alice)
}

func (w *world) claims(aud any, sub string, d time.Duration) map[string]any {
	return map[string]any{"iss": w.cluster.srv.URL, "aud": aud, "sub": sub, "iat": time.Now().Unix(), "exp": time.Now().Add(d).Unix()}
}

func (w *world) callerToken() string {
	return w.cluster.sign(w.t, w.cluster.key, jose.RS256, w.claims([]string{audience}, console, time.Hour))
}

func (w *world) personClaims() map[string]any {
	return map[string]any{"iss": w.sso.srv.URL, "sub": "person-1", "azp": "console", "groups": []string{"kagent"},
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix()}
}

func (w *world) person(mod ...func(map[string]any)) string {
	c := w.personClaims()
	for _, m := range mod {
		m(c)
	}
	return w.sso.sign(w.t, w.sso.key, jose.RS256, c)
}

// session makes a kagent session of the agent and returns its id and its token.
func (w *world) session(agent string) (uuid.UUID, string) {
	w.t.Helper()
	ref, _ := contract.ParseAgentRef(agent)
	id, err := w.kc.CreateSession(w.t.Context(), ref, uuid.NewString(), "s")
	if err != nil {
		w.t.Fatal(err)
	}
	return id, w.fk.ActorJWT(id, audience, "kagent-agent-info")
}

type call struct {
	method, path, body string
	caller             string // default: a good token; "-" none
	actor              string // X-Actor-Token
	startedBy          string
	header             http.Header
}

func (w *world) do(c call) *httptest.ResponseRecorder {
	w.t.Helper()
	if c.method == "" {
		c.method = http.MethodGet
	}
	r := httptest.NewRequest(c.method, "http://connector.example.com"+c.path, strings.NewReader(c.body))
	switch c.caller {
	case "":
		r.Header.Set("Authorization", "Bearer "+w.callerToken())
	case "-":
	default:
		r.Header.Set("Authorization", "Bearer "+c.caller)
	}
	if c.actor != "" {
		r.Header.Set("X-Actor-Token", c.actor)
	}
	if c.startedBy != "" {
		r.Header.Set("X-Actor-Started-By", c.startedBy)
	}
	for k, v := range c.header {
		r.Header[k] = v
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, r)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return m
}

func (w *world) seen(room string, actor string) string {
	w.t.Helper()
	rec := w.do(call{path: "/api/v1/chats/" + urlEscape(room), actor: actor})
	if rec.Code != http.StatusOK {
		w.t.Fatalf("GET chat = %d %s", rec.Code, rec.Body)
	}
	return decode(w.t, rec)["seen"].(string)
}

func (w *world) rules() []store.AccessRule {
	w.t.Helper()
	snap, err := w.sets.Current(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return snap.Rules()
}
