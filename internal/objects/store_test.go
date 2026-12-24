package objects_test

import (
	"errors"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

func TestObjectsBecomeRooms(t *testing.T) {
	c := crdtest.New(t)
	own := room(c, "own", "!own:example.org")
	own.Spec.StartPrompt = "room {{ .text }}"
	own.Spec.Trigger = "Mention"
	create(t, c, connector(c), secret(c, "bot-token", "token", "bot-1"), own, room(c, "plain", "!plain:example.org"))
	s, _ := open(t, c, 0)

	eventually(t, "two rooms", func() bool { return len(s.Rooms(c.Namespace)) == 2 && len(s.Connectors()) == 1 })
	rooms := s.Rooms(c.Namespace)
	if own := rooms[0]; own.Name != "own" || own.StartPrompt != "room {{ .text }}" || !own.MentionOnly {
		t.Errorf("first room: %+v", own)
	}
	plain, ok := s.Room(c.Namespace, "plain")
	if !ok || plain.StartPrompt != "connector {{ .text }}" || plain.FollowupPrompt != prompt.DefaultFollowup || plain.Created.IsZero() {
		t.Errorf("plain room: %+v, %v", plain, ok)
	}
	con := s.Connectors()[0]
	if con.AccessToken.Value() != "bot-1" || con.UserID != "@bot:example.org" || len(con.BotIDs) != 1 {
		t.Errorf("connector: %+v", con)
	}

	changed := s.Changed()
	if err := c.Client.Delete(t.Context(), own); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(wait):
		t.Fatal("no change after a delete")
	}
	if _, ok := s.Room(c.Namespace, "own"); ok || len(s.Rooms(c.Namespace)) != 1 {
		t.Error("the deleted room is still there")
	}
}

func TestPoolToken(t *testing.T) {
	c := crdtest.New(t)
	tok := secret(c, "chat-token", "token", "pool-1")
	create(t, c, tok)
	s, _ := open(t, c, 0)

	for _, want := range []string{"pool-1", "pool-2"} {
		tok.Data["token"] = []byte(want)
		if err := c.Client.Update(t.Context(), tok); err != nil {
			t.Fatal(err)
		}
		if got, err := s.PoolToken(t.Context(), c.Namespace, "chat"); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if err := c.Client.Delete(t.Context(), tok); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PoolToken(t.Context(), c.Namespace, "chat"); !errors.Is(err, contract.ErrOperatorNotFound) {
		t.Fatalf("without the Secret: %v", err)
	}
}

func TestNewBotTokenChangesTheConnector(t *testing.T) {
	c := crdtest.New(t)
	tok := secret(c, "bot-token", "token", "bot-1")
	create(t, c, connector(c), tok)
	s, _ := open(t, c, 50*time.Millisecond)
	eventually(t, "the connector", func() bool { return len(s.Connectors()) == 1 })

	changed := s.Changed()
	tok.Data["token"] = []byte("bot-2")
	if err := c.Client.Update(t.Context(), tok); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-time.After(wait):
		t.Fatal("no change after a new token")
	}
	if got := s.Connectors()[0].AccessToken.Value(); got != "bot-2" {
		t.Errorf("token %q", got)
	}
}
