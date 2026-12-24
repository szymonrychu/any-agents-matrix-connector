package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
)

func TestCaller_Refused(t *testing.T) {
	w := newWorld(t, owner)
	person := w.person()
	other := newKey(t)
	hs := w.cluster.sign(t, nil, jose.HS256, w.claims([]string{audience}, console, time.Hour))
	tampered := func() string {
		parts := strings.Split(w.callerToken(), ".")
		parts[1] = parts[1][:len(parts[1])-2] + "AA"
		return strings.Join(parts, ".")
	}()
	cases := map[string]struct {
		token string
		want  int
	}{
		"none":              {"-", 401},
		"garbage":           {"abc", 401},
		"wrong audience":    {w.cluster.sign(t, w.cluster.key, jose.RS256, w.claims([]string{"any-agents-matrix-connector"}, console, time.Hour)), 401},
		"no audience":       {w.cluster.sign(t, w.cluster.key, jose.RS256, w.claims([]string{}, console, time.Hour)), 401},
		"expired":           {w.cluster.sign(t, w.cluster.key, jose.RS256, w.claims([]string{audience}, console, -time.Minute)), 401},
		"other key":         {w.cluster.sign(t, other, jose.RS256, w.claims([]string{audience}, console, time.Hour)), 401},
		"tampered":          {tampered, 401},
		"shared secret alg": {hs, 401},
		"keycloak token":    {person, 401},
		"other issuer": {w.cluster.sign(t, w.cluster.key, jose.RS256, func() map[string]any {
			c := w.claims([]string{audience}, console, time.Hour)
			c["iss"] = "https://other.example.com"
			return c
		}()), 401},
		"other service account": {w.cluster.sign(t, w.cluster.key, jose.RS256, w.claims([]string{audience}, "system:serviceaccount:agents:console2", time.Hour)), 403},
		"prefix of the subject": {w.cluster.sign(t, w.cluster.key, jose.RS256, w.claims([]string{audience}, console+"x", time.Hour)), 403},
	}
	for name, tc := range cases {
		rec := w.do(call{path: "/api/v1/chats", caller: tc.token, actor: person})
		if rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}
}

func TestCaller_NoKeysMeansRefused(t *testing.T) {
	w := newWorld(t, owner)
	w.cluster.down = true
	if rec := w.do(call{path: "/api/v1/chats", actor: w.person()}); rec.Code == http.StatusOK {
		t.Fatalf("answered 200 without any key of the cluster")
	}
}

func TestActor_Refused(t *testing.T) {
	w := newWorld(t, owner)
	seen := w.seen(dm, w.person())
	sid, sessionTok := w.session("ns/helper")
	_, wrongAud := func() (uuid.UUID, string) {
		id, _ := w.session("ns/helper")
		return id, w.fk.ActorJWT(id, "kagent-agent-info")
	}()
	gone, goneTok := w.session("ns/helper")
	w.fk.DeleteSession(gone)
	body := `{"seen":"` + seen + `"}`
	cases := map[string]struct {
		call call
		want int
	}{
		"no token":                  {call{}, 401},
		"made-up headers":           {call{header: http.Header{"X-Actor-Kind": {"person"}, "X-Actor-Id": {"person-1"}, "X-Actor-Agent": {"ns/helper"}}}, 401},
		"garbage token":             {call{actor: "abc.def.ghi"}, 401},
		"bearer prefix":             {call{actor: "Bearer " + w.person()}, 401},
		"two tokens":                {call{header: http.Header{"X-Actor-Token": {w.person(), w.person()}}}, 401},
		"callers own token":         {call{actor: w.callerToken()}, 401},
		"wrong client":              {call{actor: w.person(func(c map[string]any) { c["azp"] = "page" })}, 401},
		"wrong group":               {call{actor: w.person(func(c map[string]any) { c["groups"] = []string{"other"} })}, 401},
		"no group":                  {call{actor: w.person(func(c map[string]any) { delete(c, "groups") })}, 401},
		"expired":                   {call{actor: w.person(func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() })}, 401},
		"wrong issuer":              {call{actor: w.person(func(c map[string]any) { c["iss"] = "https://other.example.com" })}, 401},
		"service account":           {call{actor: w.person(func(c map[string]any) { c["preferred_username"] = "service-account-console" })}, 401},
		"service account host":      {call{actor: w.person(func(c map[string]any) { c["clientHost"] = "10.0.0.1" })}, 401},
		"signed by other":           {call{actor: w.sso.sign(t, newKey(t), jose.RS256, w.personClaims())}, 401},
		"shared secret":             {call{actor: w.sso.sign(t, nil, jose.HS256, w.personClaims())}, 401},
		"session of wrong audience": {call{actor: wrongAud, startedBy: "none"}, 401},
		"session unknown to kagent": {call{actor: goneTok, startedBy: "none"}, 401},
		"session without origin":    {call{actor: sessionTok}, 400},
		"session bad origin":        {call{actor: sessionTok, startedBy: "x"}, 400},
		"session bad origin mixed":  {call{actor: sessionTok, startedBy: "none," + sid.String()}, 400},
		"session empty item":        {call{actor: sessionTok, startedBy: sid.String() + ","}, 400},
		"origin twice":              {call{actor: sessionTok, header: http.Header{"X-Actor-Started-By": {"none", "none"}}}, 400},
	}
	for name, tc := range cases {
		c := tc.call
		c.method, c.path, c.body = http.MethodPost, "/api/v1/chats/"+urlEscape(dm)+"/allow", body
		if rec := w.do(c); rec.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, tc.want)
		}
	}
	if n := len(w.rules()); n != 0 {
		t.Fatalf("%d rules were written by refused calls", n)
	}
	if n := w.count("SELECT count(*) FROM room_requests"); n != 0 {
		t.Fatalf("%d requests written", n)
	}
}

func TestActor_Accepted(t *testing.T) {
	w := newWorld(t, owner)
	_, tok := w.session("ns/helper")
	for name, c := range map[string]call{"person": {actor: w.person()}, "session": {actor: tok, startedBy: "none"}} {
		c.path = "/api/v1/chats"
		if rec := w.do(c); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}
