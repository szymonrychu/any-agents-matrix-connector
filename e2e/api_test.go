package e2e

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

const (
	ownerRoom = "!owner:example.com"
	apiCaller = "system:serviceaccount:agents:console"
)

// TestE2E_AlertStartsNoTurn: an alert over the API lands in the owner's room and starts no turn;
// the owner's answer in that room does.
func TestE2E_AlertStartsNoTurn(t *testing.T) {
	r := newRig(t)
	owner := "@owner:example.com"
	r.dm(ownerRoom, owner, "Owner")
	r.allow(ownerRoom)
	conn := &v1alpha1.MatrixConnector{}
	if err := r.cl.Client.Get(t.Context(), client.ObjectKey{Namespace: r.cl.Namespace, Name: connectorName}, conn); err != nil {
		t.Fatal(err)
	}
	conn.Spec.OwnerRoomID = ownerRoom
	if err := r.cl.Client.Update(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	r.fk.OnTurn(func(tn fakekagent.Turn) { answerEach(tn) })

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	}))
	t.Cleanup(jwks.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("pod"), 0o600); err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(map[string]any{"iss": "https://cluster.example.com", "aud": []string{"any-agents-matrix-connector-api"},
		"sub": apiCaller, "exp": time.Now().Add(time.Hour).Unix()}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	addr := freePort(t)
	p := r.serve(map[string]string{
		"API_ADDR": fmt.Sprintf("127.0.0.1:%d", addr), "API_CALLERS": apiCaller, "API_CALLER_ISSUER": "https://cluster.example.com",
		"API_JWKS_URL": jwks.URL, "API_JWKS_TOKEN_FILE": tokenFile, "API_JWKS_CA_FILE": filepath.Join(t.TempDir(), "none"),
		"API_PERSON_CLIENTS": "console", "API_ALERT_LINK_PREFIX": "https://agents.example.com/",
	})
	r.waitReady(p)
	waitFor(t, "owner room joined", func() bool {
		return scalar[int](t, r.pool, "SELECT count(*) FROM rooms WHERE room_id = $1 AND membership = $2", ownerRoom, "join") == 1
	})

	post := func() int {
		req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/api/v1/alerts", addr),
			bytes.NewBufferString(`{"text":"An agent waits.","link":"https://agents.example.com/a/1"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "alert-key-0001")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("alert = %d", code)
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("repeat = %d", code)
	}
	waitFor(t, "the alert posted", func() bool { return len(r.hs.Sent(ownerRoom)) == 1 && r.settled() })
	time.Sleep(3 * time.Second) // the sync sees its own post
	if n := scalar[int](t, r.pool, "SELECT count(*) FROM runs"); n != 0 {
		t.Fatalf("the alert started %d runs", n)
	}
	if n := len(r.fk.Sessions()); n != 0 {
		t.Fatalf("the alert made %d sessions", n)
	}
	event := r.hs.Post(ownerRoom, owner, text("approved"))
	r.waitStored(event)
	waitFor(t, "the answer", func() bool { return r.repliesTo(ownerRoom, event) == 1 && r.settled() })
}
