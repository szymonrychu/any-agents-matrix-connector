package admin

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestLogin(t *testing.T) {
	w := newWorld(t)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(w.keys.claims())
	noneToken := enc.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc.EncodeToString(claims) + "."

	cases := []struct {
		name   string
		req    req
		status int
	}{
		{"good token", req{path: "/matrix/"}, http.StatusOK},
		{"no token", req{path: "/matrix/", noToken: true}, http.StatusUnauthorized},
		{"alg none", req{path: "/matrix/", token: noneToken}, http.StatusUnauthorized},
		{"another key", req{path: "/matrix/", token: tokenWith(t, other, "key-1", w.keys.claims())}, http.StatusUnauthorized},
		{"another key id", req{path: "/matrix/", token: tokenWith(t, other, "key-2", w.keys.claims())}, http.StatusUnauthorized},
		{"another issuer", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { c["iss"] = "https://evil.example.com" })}, http.StatusUnauthorized},
		{"expired", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() })}, http.StatusUnauthorized},
		{"no expiry", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { delete(c, "exp") })}, http.StatusUnauthorized},
		{"login client of the tools", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { c["azp"] = "kagent-mcp-login" })}, http.StatusUnauthorized},
		{"no azp", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { delete(c, "azp") })}, http.StatusUnauthorized},
		{"agents group only", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { c["groups"] = []string{"kagent-agents"} })}, http.StatusUnauthorized},
		{"no groups", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { delete(c, "groups") })}, http.StatusUnauthorized},
		{"no subject", req{path: "/matrix/", token: w.keys.token(t, func(c map[string]any) { delete(c, "sub") })}, http.StatusUnauthorized},
		{"forwarded user without token", req{path: "/matrix/", noToken: true, header: http.Header{"X-Forwarded-User": {"owner"}, "X-Auth-Request-User": {"owner"}, "X-Forwarded-Groups": {"kagent"}}}, http.StatusUnauthorized},
		{"forwarded user with a bad token", req{path: "/matrix/", token: noneToken, header: http.Header{"X-Forwarded-User": {"owner"}}}, http.StatusUnauthorized},
		{"basic scheme", req{path: "/matrix/", noToken: true, header: http.Header{"Authorization": {"Basic " + w.keys.token(t)}}}, http.StatusUnauthorized},
		{"static file needs a login too", req{path: "/matrix/static/style.css", noToken: true}, http.StatusUnauthorized},
		{"static file with a login", req{path: "/matrix/static/style.css"}, http.StatusOK},
		{"unknown path needs a login too", req{path: "/matrix/nope", noToken: true}, http.StatusUnauthorized},
		{"path outside the page needs a login too", req{path: "/other", noToken: true}, http.StatusUnauthorized},
		{"a post without a token", req{method: http.MethodPost, path: "/matrix/rules", noToken: true}, http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := w.do(c.req)
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d; body %q", rec.Code, c.status, rec.Body.String())
			}
		})
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Errorf("a refused post changed %d rules", n)
	}
}

func TestLogin_RefusalNeverShowsPage(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Secret Name Room", alice, "Alice")
	rec := w.do(req{path: "/matrix/", noToken: true})
	lacks(t, rec.Body.String(), "Secret Name Room", "Alice")
}

func TestKeycloakDown(t *testing.T) {
	w := newWorld(t)
	if rec := w.get("/matrix/"); rec.Code != http.StatusOK {
		t.Fatalf("with keys: %d", rec.Code)
	}
	w.keys.srv.Close()
	if rec := w.get("/matrix/"); rec.Code != http.StatusOK {
		t.Errorf("known keys keep working: %d", rec.Code)
	}

	// A key that the page has not seen, once the pause is over: the keys are read again, and
	// cannot be, so nobody is let in on a guess.
	now := time.Now()
	clock := func() time.Time { return now }
	v := newVerifier(w.cfg, clock)
	ok, _ := http.NewRequest(http.MethodGet, "/", nil)
	ok.Header.Set("Authorization", "Bearer "+w.token)
	if _, err := v.Verify(ok); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("a new verifier with Keycloak down: %v, want ErrKeysUnavailable", err)
	}

	// A page that never saw the keys: 503, never access.
	w.rebuild(w.kc)
	for _, r := range []req{{path: "/matrix/"}, {path: "/matrix/static/style.css"}, {method: http.MethodPost, path: "/matrix/rules", form: map[string][]string{"list": {"allow"}, "kind": {"user"}, "value": {"@x:example.com"}}}} {
		rec := w.do(r)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without keys: %d, want 503", r.method, r.path, rec.Code)
		}
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Errorf("a post without keys changed %d rules", n)
	}
	if rec := w.do(req{path: "/matrix/", noToken: true}); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token is 401 also while Keycloak is down: %d", rec.Code)
	}
}

func bearer(token string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}

// TestKeys_ReadAtMostOnceInThirtySeconds: anybody can send tokens with made-up key ids, and each
// one would make the page ask Keycloak for its keys.
func TestKeys_ReadAtMostOnceInThirtySeconds(t *testing.T) {
	w := newWorld(t)
	now := time.Now()
	v := newVerifier(w.cfg, func() time.Time { return now })
	if _, err := v.Verify(bearer(w.token)); err != nil {
		t.Fatal(err)
	}
	base := w.keys.fetches.Load()
	if base != 1 {
		t.Fatalf("first token read the keys %d times", base)
	}
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		fake := tokenWith(t, other, "made-up-"+strconv.Itoa(i), w.keys.claims())
		if _, err := v.Verify(bearer(fake)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("made-up key id %d: %v, want ErrUnauthorized", i, err)
		}
	}
	bad := tokenWith(t, other, "key-1", w.keys.claims()) // known id, bad signature
	if _, err := v.Verify(bearer(bad)); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("bad signature: %v", err)
	}
	if got := w.keys.fetches.Load(); got != base {
		t.Errorf("keys were read %d times for tokens that cannot be good, want none after the first read", got-base)
	}
	// The keys that are known stay valid all the while.
	if _, err := v.Verify(bearer(w.token)); err != nil {
		t.Errorf("a good token during the pause: %v", err)
	}

	// After the pause, many made-up ids make one read.
	now = now.Add(31 * time.Second)
	for i := 0; i < 30; i++ {
		_, _ = v.Verify(bearer(tokenWith(t, other, "again-"+strconv.Itoa(i), w.keys.claims())))
	}
	if got := w.keys.fetches.Load(); got != base+1 {
		t.Errorf("after the pause the keys were read %d times, want 1", got-base)
	}
}

func TestKeys_RotationWorksAfterThePause(t *testing.T) {
	w := newWorld(t)
	now := time.Now()
	v := newVerifier(w.cfg, func() time.Time { return now })
	old := w.token
	if _, err := v.Verify(bearer(old)); err != nil {
		t.Fatal(err)
	}
	w.keys.rotate(t, "key-2")
	fresh := w.keys.token(t)
	if _, err := v.Verify(bearer(fresh)); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("inside the pause the new key is not known yet: %v", err)
	}
	if _, err := v.Verify(bearer(old)); err != nil {
		t.Errorf("inside the pause the old keys stay valid: %v", err)
	}
	now = now.Add(31 * time.Second)
	if _, err := v.Verify(bearer(fresh)); err != nil {
		t.Errorf("after the pause the new key passes: %v", err)
	}
}

func TestVerify_Subject(t *testing.T) {
	w := newWorld(t)
	v := NewVerifier(w.cfg)
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+w.token)
	sub, err := v.Verify(r)
	if err != nil || sub != "owner-sub" {
		t.Errorf("Verify = %q, %v; want owner-sub", sub, err)
	}
}
