package kagent_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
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

// seqStub answers its calls with the bodies in turn; the last one repeats.
func seqStub(t *testing.T, bodies ...[]byte) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1)) - 1
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		_, _ = w.Write(bodies[i])
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func taskBody(t *testing.T, name, task, context, state string) []byte {
	t.Helper()
	return fixture(t, name, "{{task}}", task, "{{context}}", context, "{{state}}", state)
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(other.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	c := newClient(t, redirect.URL)
	session := uuid.New()
	if _, err := c.GetTask(t.Context(), agent, uuid.Nil, "task-1"); err == nil || !errors.Is(err, contract.ErrUnavailable) {
		t.Fatalf("GetTask: err = %v, a redirect is an error", err)
	}
	if _, err := c.Send(t.Context(), agent, session, "m-1", "hello"); err == nil {
		t.Fatal("Send followed a redirect")
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the other address got %d requests", n)
	}
}

func TestAgentNameIsChecked(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(s.Close)
	c := newClient(t, s.URL)
	bad := []contract.AgentRef{
		{Namespace: "agents/x", Name: "chat"}, {Namespace: "agents", Name: "chat/x"},
		{Namespace: "agents", Name: ".."}, {Namespace: "..", Name: "chat"},
		{Namespace: "agents", Name: "chat?x=1"}, {Namespace: "agents", Name: "chat#x"},
		{Namespace: "agents", Name: "chat%2fx"}, {Namespace: "agents%2f", Name: "chat"},
		{Namespace: "", Name: "chat"}, {Namespace: "agents", Name: ""},
		{Namespace: "Agents", Name: "chat"}, {Namespace: "agents", Name: "-chat"},
		{Namespace: "agents", Name: "chat\n"}, {Namespace: "a.b", Name: "chat"},
		{Namespace: "agents", Name: strings.Repeat("a", 254)},
	}
	for _, a := range bad {
		if _, err := c.GetTask(t.Context(), a, uuid.Nil, "t"); !errors.Is(err, contract.ErrRejected) {
			t.Errorf("GetTask(%+v): err = %v, want ErrRejected", a, err)
		}
		if _, err := c.Send(t.Context(), a, uuid.New(), "m", "x"); !errors.Is(err, contract.ErrRejected) {
			t.Errorf("Send(%+v): err = %v, want ErrRejected", a, err)
		}
		if _, err := c.CreateSession(t.Context(), a, "r", "n"); !errors.Is(err, contract.ErrRejected) {
			t.Errorf("CreateSession(%+v): err = %v, want ErrRejected", a, err)
		}
		if _, err := c.Follow(t.Context(), a, uuid.Nil, "t", ""); !errors.Is(err, contract.ErrRejected) {
			t.Errorf("Follow(%+v): err = %v, want ErrRejected", a, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests left for a bad agent name", n)
	}
	// a subdomain name with dots is valid
	srv, c2, _ := fake(t)
	_ = srv
	if _, err := c2.CreateSession(t.Context(), contract.AgentRef{Namespace: "agents", Name: "chat.v2"}, "r", "n"); err != nil {
		t.Fatalf("a name with a dot: %v", err)
	}
}

func TestFollow_FinalEventSwallowed(t *testing.T) {
	srv, c, clk := fake(t)
	release := make(chan struct{})
	srv.OnTurn(func(tn fakekagent.Turn) { <-release })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	srv.SwallowNextFinalEvent()
	done := make(chan contract.Task, 1)
	go func() {
		got, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	waitFor(t, "the stream", func() bool { return srv.Streams() > 0 }) // it must see the end as an event
	clk.BlockUntilTimer(time.Minute)                                   // the minute check of the open stream
	close(release)
	waitFor(t, "the turn to end", func() bool { return srv.Turns(session)[0].State() == contract.TaskCompleted })
	select {
	case got := <-done:
		t.Fatalf("Follow ended without its last event: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	clk.Advance(time.Minute)
	if got := <-done; got.State != contract.TaskCompleted {
		t.Fatalf("Follow = %+v", got)
	}
}

func TestFollow_UnknownStateIsLoggedOnce(t *testing.T) {
	var mu sync.Mutex
	var logged []string
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) { mu.Lock(); logged = append(logged, string(p)); mu.Unlock() }), nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	task, ctxID := uuid.NewString(), uuid.NewString()
	s, _ := seqStub(t, taskBody(t, "task_state.json", task, ctxID, "TASK_STATE_NEW_IN_2_0"))
	clk := fakekagent.NewClock(time.Now())
	c := newClient(t, s.URL, kagent.WithClock(clk))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := c.Follow(ctx, agent, uuid.Nil, task, ""); done <- err }()
	for i := 0; i < 4; i++ { // it keeps polling
		clk.BlockUntilTimer(3 * time.Second) // the pause, not the time limit of a call
		clk.Advance(3 * time.Second)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) != 1 || !strings.Contains(logged[0], "TASK_STATE_UNSPECIFIED") || strings.Contains(logged[0], task) {
		t.Fatalf("log lines = %q, want one with the state name only", logged)
	}
}

type writerFunc func([]byte)

func (f writerFunc) Write(p []byte) (int, error) { f(p); return len(p), nil }

func TestFollow_AnsweredAskIsStillWorking(t *testing.T) {
	task, ctxID := uuid.NewString(), uuid.NewString()
	question := fixture(t, "question_task.json", "{{task}}", task, "{{context}}", ctxID)
	done := taskBody(t, "task_state.json", task, ctxID, "TASK_STATE_COMPLETED")

	t.Run("the old question counts as working", func(t *testing.T) {
		s, n := seqStub(t, question, question, question, done)
		clk := fakekagent.NewClock(time.Now())
		c := newClient(t, s.URL, kagent.WithClock(clk))
		result := make(chan contract.Task, 1)
		go func() {
			got, err := c.Follow(t.Context(), agent, uuid.Nil, task, "ask-1")
			if err != nil {
				t.Error(err)
			}
			result <- got
		}()
		for i := 0; i < 3; i++ {
			clk.BlockUntilTimer(3 * time.Second) // the pause, not the time limit of a call
			clk.Advance(3 * time.Second)
		}
		if got := <-result; got.State != contract.TaskCompleted || n.Load() < 4 {
			t.Fatalf("Follow = %+v after %d calls", got, n.Load())
		}
	})
	t.Run("another question is an answer", func(t *testing.T) {
		s, _ := seqStub(t, question)
		got, err := newClient(t, s.URL).Follow(t.Context(), agent, uuid.Nil, task, "ask-0")
		if err != nil || got.State != contract.TaskInputRequired || got.Ask.ID != "ask-1" {
			t.Fatalf("Follow = %+v, %v", got, err)
		}
	})
	t.Run("empty switches it off", func(t *testing.T) {
		s, _ := seqStub(t, question)
		got, err := newClient(t, s.URL).Follow(t.Context(), agent, uuid.Nil, task, "")
		if err != nil || got.State != contract.TaskInputRequired {
			t.Fatalf("Follow = %+v, %v", got, err)
		}
	})
}

func TestApprovalAskHasAStableID(t *testing.T) {
	task, ctxID := uuid.NewString(), uuid.NewString()
	s, _ := seqStub(t, fixture(t, "approval_task.json", "{{task}}", task, "{{context}}", ctxID))
	c := newClient(t, s.URL)
	a, err := c.GetTask(t.Context(), agent, uuid.Nil, task)
	b, err2 := c.GetTask(t.Context(), agent, uuid.Nil, task)
	if err != nil || err2 != nil || a.Ask == nil || a.Ask.ID == "" || a.Ask.ID != b.Ask.ID {
		t.Fatalf("asks = %+v, %+v (%v, %v)", a.Ask, b.Ask, err, err2)
	}
}

func TestAnswer_ReturnsTheOldAskAndFollowWaits(t *testing.T) {
	srv, c, _ := fake(t)
	release := make(chan struct{})
	srv.OnTurn(func(tn fakekagent.Turn) {
		if _, err := tn.Ask(contract.Question{Text: "Which?", Choices: []string{"a"}}); err == nil {
			<-release
			tn.Say("done")
		}
	})
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	asked, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	back, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"a"}})
	if err != nil || back.State != contract.TaskInputRequired || back.Ask == nil || back.Ask.ID != asked.Ask.ID {
		t.Fatalf("Answer returned %+v, %v: kagent can answer with the waiting task", back, err)
	}
	if got, err := c.GetTask(t.Context(), agent, uuid.Nil, task.ID); err != nil || got.State != contract.TaskWorking {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	result := make(chan contract.Task, 1)
	go func() {
		got, _ := c.Follow(t.Context(), agent, task.SessionID, task.ID, asked.Ask.ID)
		result <- got
	}()
	close(release)
	if got := <-result; got.State != contract.TaskCompleted {
		t.Fatalf("Follow = %+v", got)
	}
}

func TestAnswer_LostResponse(t *testing.T) {
	srv, c, _ := fake(t)
	got := make(chan [][]string, 2)
	srv.OnTurn(func(tn fakekagent.Turn) {
		a, err := tn.Ask(contract.Question{Text: "Which?", Choices: []string{"a", "b"}})
		if err == nil {
			got <- a
			tn.Hang()
		}
	})
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	asked, _ := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
	srv.DropNextResponse("SendMessage")
	if _, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"a"}}); !errors.Is(err, contract.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if a := <-got; a[0][0] != "a" {
		t.Fatalf("the agent got %v: the answer was taken", a)
	}
	// kagent does not know the message id of a continuation: the second send meets a task that works
	if _, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"a"}}); !errors.Is(err, contract.ErrBusy) {
		t.Fatalf("second answer: err = %v, want ErrBusy", err)
	}
	if st, _ := c.GetTask(t.Context(), agent, uuid.Nil, task.ID); st.State != contract.TaskWorking {
		t.Fatalf("GetTask = %+v, the caller can see that the answer was taken", st)
	}
}

func TestErrors_NotAcceptedInAnyEntry(t *testing.T) {
	for name, tt := range map[string]struct {
		body []byte
		want error
	}{
		"second entry":   {fixture(t, "error_not_accepted_second_entry.json"), contract.ErrNotAccepted},
		"no @type":       {fixture(t, "error_not_accepted_no_type.json"), contract.ErrNotAccepted},
		"data an object": {fixture(t, "error_not_accepted_object.json"), contract.ErrNotAccepted},
		"no reason":      {fixture(t, "error_busy.json"), contract.ErrBusy},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub(t, 200, tt.body)
			_, err := newClient(t, s.URL).Send(t.Context(), agent, uuid.New(), "m", "x")
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestFollow_RejectedAndAuthRequired(t *testing.T) {
	for state, want := range map[string]contract.TaskState{
		"TASK_STATE_REJECTED":      contract.TaskRejected,
		"TASK_STATE_AUTH_REQUIRED": contract.TaskFailed,
		"TASK_STATE_CANCELED":      contract.TaskCanceled,
	} {
		task, ctxID := uuid.NewString(), uuid.NewString()
		s, _ := seqStub(t, taskBody(t, "task_state.json", task, ctxID, state))
		got, err := newClient(t, s.URL).Follow(t.Context(), agent, uuid.Nil, task, "")
		if err != nil || got.State != want {
			t.Errorf("%s: Follow = %+v, %v, want %s", state, got, err, want)
		}
	}
}

func TestAnswersAreLimited(t *testing.T) {
	big := make([]byte, 11<<20)
	for i := range big {
		big[i] = 'a'
	}
	body := append(append([]byte(`{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t","secret":"`), big...), `"}}}`...)
	s, _ := seqStub(t, body)
	c := newClient(t, s.URL)
	for name, call := range map[string]func() error{
		"Send":    func() error { _, err := c.Send(t.Context(), agent, uuid.New(), "m", "x"); return err },
		"GetTask": func() error { _, err := c.GetTask(t.Context(), agent, uuid.Nil, "t"); return err },
		"Active":  func() error { _, _, err := c.ActiveTask(t.Context(), agent, uuid.New()); return err },
	} {
		// Every answer of this stub is over 10 MiB, the list too: nothing can be read, and that is
		// not ErrUnavailable (the request was taken; a retry would start a second turn).
		if err := call(); !errors.Is(err, contract.ErrAnswerTooLarge) || errors.Is(err, contract.ErrUnavailable) {
			t.Errorf("%s: err = %v, want ErrAnswerTooLarge for an answer over 10 MiB", name, err)
		}
	}
}

func TestFollow_LeavesNoGoroutine(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := c.Follow(ctx, agent, task.SessionID, task.ID, ""); done <- err }()
	waitFor(t, "the stream", func() bool { return calls(srv, "SubscribeToTask") > 0 })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	waitFor(t, "no goroutine of the client", func() bool {
		buf := make([]byte, 1<<20)
		dump := string(buf[:runtime.Stack(buf, true)])
		return !strings.Contains(dump, "internal/kagent.(*Client)") && !strings.Contains(dump, "internal/kagent.call[")
	})
}

func TestCreateSession_FollowsKagent(t *testing.T) {
	srv, c, _ := fake(t)
	first, err := c.CreateSession(t.Context(), agent, "req-1", "one")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.CreateSession(t.Context(), agent, "req-1", "another name"); err != nil || got != first {
		t.Fatalf("same request id, same agent = %v, %v, want the same session", got, err)
	}
	other := contract.AgentRef{Namespace: "agents", Name: "other"}
	if _, err := c.CreateSession(t.Context(), other, "req-1", "one"); !errors.Is(err, contract.ErrRejected) {
		t.Fatalf("same request id, other agent: err = %v, want ErrRejected", err)
	}
	srv.DeleteSession(first)
	if _, err := c.CreateSession(t.Context(), agent, "req-1", "one"); !errors.Is(err, contract.ErrRejected) {
		t.Fatalf("request id of a deleted session: err = %v, want ErrRejected", err)
	}
	for _, id := range []string{"", " x", "x ", strings.Repeat("r", 129)} {
		if _, err := c.CreateSession(t.Context(), agent, id, "n"); !errors.Is(err, contract.ErrRejected) {
			t.Errorf("request id %q: err = %v, want ErrRejected", id, err)
		}
	}
}

func TestActiveTask_ReadsAllPages(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	for i := 0; i < 105; i++ {
		task, err := c.Send(t.Context(), agent, session, uuid.NewString(), "x")
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the turn to end", func() bool { return srv.Turns(session)[i].State() == contract.TaskCompleted })
		_ = task
	}
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	last, err := c.Send(t.Context(), agent, session, "last", "x")
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := c.ActiveTask(t.Context(), agent, session)
	if err != nil || !ok || got.ID != last.ID {
		t.Fatalf("ActiveTask = %+v, %v, %v, want the task on the second page", got, ok, err)
	}
}

func TestResolveIdentity_OnlyTwoErrors(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := c.ResolveIdentity(ctx, "Bearer "+srv.ActorJWT(session, "x"))
	if !errors.Is(err, contract.ErrUnavailable) || errors.Is(err, contract.ErrUnauthenticated) {
		t.Fatalf("cancelled: err = %v", err)
	}
	for _, header := range []string{"", "Bearer", "Bearer a.b.c", "Basic x"} {
		_, err := c.ResolveIdentity(t.Context(), header)
		if !errors.Is(err, contract.ErrUnauthenticated) && !errors.Is(err, contract.ErrUnavailable) {
			t.Errorf("header %q: err = %v is neither", header, err)
		}
	}
}

func TestNewAuthenticator_NeedsAnAudience(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("an empty audience was accepted")
		}
	}()
	_, c, _ := fake(t)
	kagent.NewAuthenticator(c, "")
}
