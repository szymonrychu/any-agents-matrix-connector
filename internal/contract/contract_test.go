package contract_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestParseAgentRef(t *testing.T) {
	ref, err := contract.ParseAgentRef("kagent/chat")
	if err != nil || ref != (contract.AgentRef{Namespace: "kagent", Name: "chat"}) || ref.String() != "kagent/chat" {
		t.Fatalf("ParseAgentRef = %+v, %v", ref, err)
	}
	for _, bad := range []string{"", "chat", "/chat", "kagent/", "a/b/c", "kagent/Chat", "kagent/..", " kagent/chat", "kagent/chat?x=1", "kagent/chat\n"} {
		if ref, err := contract.ParseAgentRef(bad); err == nil {
			t.Errorf("ParseAgentRef(%q) = %+v, want an error", bad, ref)
		}
	}
}

func TestCallerInContext(t *testing.T) {
	if c, ok := contract.CallerFrom(t.Context()); ok {
		t.Fatalf("caller %+v in an empty context", c)
	}
	want := contract.Caller{Agent: contract.AgentRef{Namespace: "kagent", Name: "chat"}, SessionID: uuid.New()}
	got, ok := contract.CallerFrom(contract.WithCaller(t.Context(), want))
	if !ok || got != want {
		t.Fatalf("CallerFrom = %+v, %v, want %+v", got, ok, want)
	}
}

func TestWake_RingNeverBlocks(t *testing.T) {
	w := contract.NewWake()
	w.Ring()
	w.Ring()
	<-w
	select {
	case <-w:
		t.Fatal("two rings before a read must wake once")
	default:
	}
	contract.Wake(nil).Ring()
}

func TestErrors(t *testing.T) {
	var te *contract.ToolError
	if err := fmt.Errorf("send: %w", &contract.ToolError{Code: "room_bound", Message: "taken"}); !errors.As(err, &te) ||
		te.Code != "room_bound" || te.Error() != "room_bound: taken" {
		t.Errorf("ToolError = %v", te)
	}
	var un *contract.Unavailable
	if err := fmt.Errorf("sync: %w", &contract.Unavailable{RetryAfter: 5}); !errors.As(err, &un) || un.RetryAfter != 5 {
		t.Errorf("Unavailable = %v", un)
	}
}

func TestOwnRoom(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	caller := contract.Caller{Agent: contract.AgentRef{Namespace: "kagent", Name: "chat"}, SessionID: uuid.New()}
	asCaller := contract.WithCaller(ctx, caller)

	unbound := func(when string) {
		t.Helper()
		_, room, err := contract.OwnRoom(asCaller, db)
		var te *contract.ToolError
		if !errors.As(err, &te) || te.Code != "room_unbound" || room != "" {
			t.Fatalf("%s: room %q, err %v, want room_unbound", when, room, err)
		}
	}
	bind := func(room string, session uuid.UUID, sendID int64) {
		t.Helper()
		if err := store.InTx(ctx, db, func(tx pgx.Tx) error {
			refusal, err := store.BindForSend(ctx, tx, room, session, "kagent/chat", sendID)
			if refusal != "" {
				t.Fatalf("refusal %q", refusal)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	bind("!other:example.com", uuid.New(), 1)
	unbound("no binding")

	bind("!own:example.com", caller.SessionID, 2)
	got, room, err := contract.OwnRoom(asCaller, db)
	if err != nil || got != caller || room != "!own:example.com" {
		t.Fatalf("OwnRoom = %+v, %q, %v", got, room, err)
	}

	b, err := store.ActiveBindingForSession(ctx, db, caller.SessionID)
	if err != nil || b == nil {
		t.Fatal(b, err)
	}
	if err := store.ReleaseBinding(ctx, db, b.ID, "session_gone"); err != nil {
		t.Fatal(err)
	}
	unbound("released binding")

	if _, _, err := contract.OwnRoom(context.Background(), db); !errors.Is(err, contract.ErrUnauthenticated) {
		t.Fatalf("without a caller: err %v, want ErrUnauthenticated", err)
	}
}
