package kagent_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

// 12 MB of reply, in an artifact of the stored task: GetTask and the answer to a send carry it,
// the list of tasks does not.
const bigReply = 12 << 20

func bigText() string { return strings.Repeat("x", bigReply) }

func TestBigTask_SendFollowActiveTask(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) {
		tn.Say(bigText())
		_, _ = tn.Ask(contract.Question{Text: "Which colour?", Choices: []string{"red", "blue"}})
	})
	session := newSession(t, c)

	// The answer to the send is over the limit; the task comes from the list. One turn only.
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil || task.ID == "" || task.SessionID != session {
		t.Fatalf("Send = %+v, %v", task, err)
	}
	if n := calls(srv, "SendMessage"); n != 1 {
		t.Fatalf("SendMessage calls = %d, want 1", n)
	}
	waitFor(t, "question", func() bool { return srv.Turns(session)[0].State() == contract.TaskInputRequired })

	active, ok, err := c.ActiveTask(t.Context(), agent, session)
	if err != nil || !ok || active.ID != task.ID {
		t.Fatalf("ActiveTask = %+v, %v, %v", active, ok, err)
	}
	got, err := c.GetTask(t.Context(), agent, session, task.ID)
	if err != nil || got.State != contract.TaskInputRequired || got.Ask == nil || got.Ask.Questions[0].Text != "Which colour?" {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	asked, err := c.Follow(t.Context(), agent, session, task.ID, "")
	if err != nil || asked.Ask == nil {
		t.Fatalf("Follow = %+v, %v", asked, err)
	}

	// The answer is taken; its own answer is over the limit too and is not ErrUnavailable.
	if _, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"red"}}); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if n := calls(srv, "SendMessage"); n != 2 {
		t.Fatalf("SendMessage calls = %d, want 2", n)
	}
	done, err := c.Follow(t.Context(), agent, session, task.ID, asked.Ask.ID)
	if err != nil || done.State != contract.TaskCompleted {
		t.Fatalf("Follow after the answer = %+v, %v", done, err)
	}
}

func TestBigTask_Decline(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) {
		tn.Say(bigText())
		_, _ = tn.AskApproval("delete_all")
	})
	session := newSession(t, c)
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "approval", func() bool { return srv.Turns(session)[0].State() == contract.TaskInputRequired })
	asked, err := c.Follow(t.Context(), agent, session, task.ID, "")
	if err != nil || asked.Ask == nil || asked.Ask.Kind != contract.AskApproval {
		t.Fatalf("Follow = %+v, %v", asked, err)
	}
	if _, err := c.Decline(t.Context(), agent, asked, "m-2", "no"); err != nil {
		t.Fatalf("Decline: %v", err)
	}
	if n := calls(srv, "SendMessage"); n != 2 {
		t.Fatalf("SendMessage calls = %d, want 2", n)
	}
}

// endless answers every call with a body that never ends, and counts what it wrote.
func endless(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var written atomic.Int64
	chunk := []byte(strings.Repeat("a", 64<<10))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t","secret":"`))
		for {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil || r.Context().Err() != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	return s, &written
}

func TestBigTask_StaysLimitedAndFollowEnds(t *testing.T) {
	var mu sync.Mutex
	var logged []string
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) { mu.Lock(); logged = append(logged, string(p)); mu.Unlock() }), nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	s, written := endless(t)
	c := newClient(t, s.URL)
	session := uuid.New()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		if _, err := c.GetTask(ctx, agent, session, "t-1"); !errors.Is(err, contract.ErrAnswerTooLarge) {
			t.Fatalf("GetTask = %v, want ErrAnswerTooLarge", err)
		}
	}
	// Follow ends with the error and does not poll for ever.
	if _, err := c.Follow(ctx, agent, session, "t-1", ""); !errors.Is(err, contract.ErrAnswerTooLarge) {
		t.Fatalf("Follow = %v, want ErrAnswerTooLarge", err)
	}
	// The client stops reading at the limit: 6 calls here, none read far past 10 MiB.
	if w := written.Load(); w > 6*(10<<20+8<<20) {
		t.Fatalf("server wrote %d bytes", w)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 || !strings.Contains(logged[0], "bytes_at_least") || strings.Contains(logged[0], "aaaa") {
		t.Fatalf("log lines = %q, want one with the size and no content", logged)
	}
}

func TestBigTask_FollowOnFakeAtAnySize(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Say(bigText()); tn.Finish() })
	session := newSession(t, c)
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	done, err := c.Follow(t.Context(), agent, session, task.ID, "")
	if err != nil || done.State != contract.TaskCompleted {
		t.Fatalf("Follow = %+v, %v", done, err)
	}
}

var _ = kagent.New
