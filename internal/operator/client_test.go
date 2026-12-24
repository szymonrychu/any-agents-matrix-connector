package operator_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/operator/fakeoperator"
)

var message = contract.PoolMessage{
	ID: "e1", Namespace: "team", Pool: "chat", Key: "matrix/owner", Text: "start", FollowupText: "go on",
	Trigger: contract.Trigger{Kind: "matrix", Name: "owner", ID: "$e1", From: "@alice:example.org"},
}

func TestPost(t *testing.T) {
	fake := fakeoperator.New(t)
	fake.AddPool("team", "chat", "chat-token")
	client := operator.New(fake.URL)

	for range 2 {
		if err := client.Post(context.Background(), "chat-token", message); err != nil {
			t.Fatalf("Post: %v", err)
		}
	}
	if got := fake.Messages("team", "chat"); !reflect.DeepEqual(got, []contract.PoolMessage{message}) {
		t.Errorf("messages = %+v", got)
	}
	if got := fake.Duplicates(); got != 1 {
		t.Errorf("duplicates = %d, want 1", got)
	}
}

func TestSessionAndPool(t *testing.T) {
	ctx := context.Background()
	fake := fakeoperator.New(t)
	fake.AddPool("team", "chat", "chat-token")
	fake.AddPool("team", "other", "other-token")
	fake.AddSession("team", "session-1", "uid-1", "chat", "matrix/owner")
	client := operator.New(fake.URL)

	got, err := client.Session(ctx, "chat-token", "team", "session-1")
	if err != nil || got != (contract.SessionInfo{UID: "uid-1", Key: "matrix/owner"}) {
		t.Errorf("Session = %+v, %v", got, err)
	}
	if _, err := client.Session(ctx, "other-token", "team", "session-1"); !errors.Is(err, contract.ErrOperatorNotFound) {
		t.Errorf("Session with the token of another pool: %v", err)
	}
	if err := client.Pool(ctx, "chat-token", "team", "chat"); err != nil {
		t.Errorf("Pool: %v", err)
	}
	if err := client.Pool(ctx, "other-token", "team", "chat"); !errors.Is(err, contract.ErrOperatorNotFound) {
		t.Errorf("Pool with the token of another pool: %v", err)
	}
}

func TestErrorKinds(t *testing.T) {
	failing := func(status int) string {
		fake := fakeoperator.New(t)
		fake.AddPool("team", "chat", "chat-token")
		fake.Fail(status, 1)
		return fake.URL
	}
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(limited.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()

	cases := []struct {
		name string
		url  string
		want error
	}{
		{"busy", failing(503), &contract.Unavailable{}},
		{"rate limited", limited.URL, &contract.Unavailable{RetryAfter: 7 * time.Second, RateLimited: true}},
		{"no server", gone.URL, &contract.Unavailable{}},
		{"too large", failing(413), &contract.OperatorRefused{Status: 413, Code: "too_large"}},
		{"blocked", failing(422), &contract.OperatorRefused{Status: 422, Code: "blocked_command"}},
		{"not found", failing(404), contract.ErrOperatorNotFound},
	}
	for _, tc := range cases {
		err := operator.New(tc.url).Post(context.Background(), "chat-token", message)
		if !reflect.DeepEqual(err, tc.want) {
			t.Errorf("%s: error = %#v, want %#v", tc.name, err, tc.want)
		}
	}
}
