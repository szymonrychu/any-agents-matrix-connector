package admin

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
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
		{"another key", req{path: "/matrix/", token: tokenWith(t, other, w.keys.kid, w.keys.claims())}, http.StatusUnauthorized},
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
	// A new key that the page has not seen, signed while Keycloak is gone.
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	unknownKey := tokenWith(t, other, "key-9", w.keys.claims())
	w.keys.srv.Close()

	if rec := w.get("/matrix/"); rec.Code != http.StatusOK {
		t.Errorf("known keys keep working: %d", rec.Code)
	}
	if rec := w.do(req{path: "/matrix/", token: unknownKey}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unknown key while Keycloak is down: %d, want 503", rec.Code)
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
