package kagent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

func TestHeaders(t *testing.T) {
	srv, c, _ := fake(t)
	ctx := t.Context()
	srv.OnTurn(func(tn fakekagent.Turn) {
		_, _ = tn.Ask(contract.Question{Text: "Which colour?", Choices: []string{"red", "blue"}})
	})
	session := newSession(t, c)
	task, err := c.Send(ctx, agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "question", func() bool { return srv.Turns(session)[0].State() == contract.TaskInputRequired })
	if task, err = c.Follow(ctx, agent, task.SessionID, task.ID, ""); err != nil || task.Ask == nil {
		t.Fatalf("Follow = %+v, %v", task, err)
	}
	if _, _, err := c.ActiveTask(ctx, agent, session); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Answer(ctx, agent, task, "m-2", [][]string{{"red"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(ctx, agent, task.ID); err != nil {
		t.Fatal(err)
	}
	// a stream of a task that works
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	other := newSession(t, c)
	working, err := c.Send(ctx, agent, other, "m-3", "hello")
	if err != nil {
		t.Fatal(err)
	}
	followed := make(chan error, 1)
	go func() { _, err := c.Follow(ctx, agent, working.SessionID, working.ID, ""); followed <- err }()
	waitFor(t, "the stream", func() bool { return calls(srv, "SubscribeToTask") > 0 })
	if err := c.Cancel(ctx, agent, working.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-followed; err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, call := range srv.Calls() {
		if call.Agent == "" {
			continue // gRPC
		}
		seen[call.Method] = true
		if v := call.Header.Get("A2A-Version"); v != "1.0" {
			t.Errorf("%s: A2A-Version %q", call.Method, v)
		}
		if v := call.Header.Get("A2A-Extensions"); v != "https://kagent.dev/extensions/hitl/v1" {
			t.Errorf("%s: A2A-Extensions %q", call.Method, v)
		}
		if !strings.HasPrefix(call.Authorization, "Bearer ") || !strings.HasSuffix(call.Authorization, ".") {
			t.Errorf("%s: Authorization %q is not the owner token", call.Method, call.Authorization)
		}
	}
	for _, m := range []string{"SendMessage", "GetTask", "ListTasks", "CancelTask", "SubscribeToTask"} {
		if !seen[m] {
			t.Errorf("no %s call seen", m)
		}
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   []byte
		want   error
	}{
		{"busy", 200, fixture(t, "error_busy.json"), contract.ErrBusy},
		{"not accepted, in metadata.reason", 200, fixture(t, "error_not_accepted.json"), contract.ErrNotAccepted},
		{"data[0].reason alone is not it", 200, fixture(t, "error_reason_only.json"), contract.ErrBusy},
		{"not found", 200, fixture(t, "error_not_found.json"), contract.ErrNotFound},
		{"internal", 200, fixture(t, "error_internal.json"), contract.ErrUnavailable},
		{"other agent", 200, fixture(t, "error_other_agent.json"), contract.ErrRejected},
		{"empty body with HTTP 200", 200, nil, contract.ErrUnavailable},
		{"not JSON", 200, []byte("<html>"), contract.ErrUnavailable},
		{"server error", 503, nil, contract.ErrUnavailable},
		{"login refused", 401, []byte("unauthorized"), contract.ErrRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStub(t, tt.status, tt.body)
			_, err := newClient(t, s.URL).GetTask(t.Context(), agent, uuid.Nil, "task-1")
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			for _, other := range []error{contract.ErrBusy, contract.ErrNotAccepted, contract.ErrNotFound, contract.ErrUnavailable, contract.ErrRejected} {
				if other != tt.want && errors.Is(err, other) {
					t.Errorf("err %v is also %v", err, other)
				}
			}
		})
	}

	t.Run("dial error", func(t *testing.T) {
		s := httptest.NewServer(http.NotFoundHandler())
		url := s.URL
		s.Close()
		if _, err := newClient(t, url).GetTask(t.Context(), agent, uuid.Nil, "task-1"); !errors.Is(err, contract.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestSend_OneTextPart(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello there")
	if err != nil || task.SessionID != session || task.ID == "" {
		t.Fatalf("Send = %+v, %v", task, err)
	}
	var p struct {
		Message struct {
			MessageID, Role, ContextID string
			Parts                      []map[string]any
		}
		Configuration map[string]any
	}
	if err := json.Unmarshal(srv.Params("SendMessage")[0], &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Message.Parts) != 1 || p.Message.Parts[0]["text"] != "hello there" || len(p.Message.Parts[0]) != 1 {
		t.Errorf("parts = %v, want exactly one text part", p.Message.Parts)
	}
	if p.Message.MessageID != "m-1" || p.Message.Role != "ROLE_USER" || p.Message.ContextID != session.String() {
		t.Errorf("message = %+v", p.Message)
	}
	if p.Configuration["returnImmediately"] != true {
		t.Errorf("configuration = %v, want returnImmediately", p.Configuration)
	}
}

func TestSend_SameMessageIDSameTask(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	session := newSession(t, c)
	first, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil || second.ID != first.ID {
		t.Fatalf("second send = %+v, %v, want task %s", second, err, first.ID)
	}
	if n := len(srv.Turns(session)); n != 1 {
		t.Fatalf("%d turns, want 1", n)
	}
}

func TestSend_BusySession(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	session := newSession(t, c)
	running, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(t.Context(), agent, session, "m-2", "again"); !errors.Is(err, contract.ErrBusy) {
		t.Fatalf("send during a turn: err = %v, want ErrBusy", err)
	}
	got, ok, err := c.ActiveTask(t.Context(), agent, session)
	if err != nil || !ok || got.ID != running.ID {
		t.Fatalf("ActiveTask = %+v, %v, %v", got, ok, err)
	}
	if err := c.Cancel(t.Context(), agent, running.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(t.Context(), agent, running.ID); err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if got, err := c.GetTask(t.Context(), agent, uuid.Nil, running.ID); err != nil || got.State != contract.TaskCanceled {
		t.Fatalf("GetTask after cancel = %+v, %v", got, err)
	}
	if _, ok, err := c.ActiveTask(t.Context(), agent, session); err != nil || ok {
		t.Fatalf("ActiveTask after cancel = %v, %v", ok, err)
	}
	next, err := c.Send(t.Context(), agent, session, "m-2", "again")
	if err != nil || next.ID == running.ID {
		t.Fatalf("send after cancel = %+v, %v", next, err)
	}
}

func TestSend_ForeignTurnBlocks(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	foreign := srv.StartForeignTurn(session)
	if _, err := c.Send(t.Context(), agent, session, "m-1", "hello"); !errors.Is(err, contract.ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if got, ok, err := c.ActiveTask(t.Context(), agent, session); err != nil || !ok || got.ID != foreign.ID {
		t.Fatalf("ActiveTask = %+v, %v, %v", got, ok, err)
	}
}

func TestSend_LostResponseThenSameMessageID(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Hang() })
	session := newSession(t, c)
	srv.DropNextResponse("SendMessage")
	if _, err := c.Send(t.Context(), agent, session, "m-1", "hello"); !errors.Is(err, contract.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil || task.ID != srv.Turns(session)[0].ID || len(srv.Turns(session)) != 1 {
		t.Fatalf("resend = %+v, %v, turns %d", task, err, len(srv.Turns(session)))
	}
}

func TestSend_DeletedSession(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	srv.DeleteSession(session)
	if _, err := c.Send(t.Context(), agent, session, "m-2", "hello"); !errors.Is(err, contract.ErrNotFound) {
		t.Fatalf("send: err = %v, want ErrNotFound", err)
	}
	if _, err := c.GetTask(t.Context(), agent, uuid.Nil, task.ID); !errors.Is(err, contract.ErrNotFound) {
		t.Fatalf("GetTask: err = %v, want ErrNotFound", err)
	}
}

func TestSend_OtherAgentIsRejected(t *testing.T) {
	_, c, _ := fake(t)
	session := newSession(t, c)
	other := contract.AgentRef{Namespace: "agents", Name: "other"}
	if _, err := c.Send(t.Context(), other, session, "m-1", "hello"); !errors.Is(err, contract.ErrRejected) {
		t.Fatalf("err = %v, want ErrRejected", err)
	}
}

func TestSend_SlowAnswerIsNotAnError(t *testing.T) {
	srv, c, clk := fake(t)
	session := newSession(t, c)
	srv.HoldNextSend(80 * time.Second)
	type result struct {
		task contract.Task
		err  error
	}
	done := make(chan result, 1)
	go func() {
		task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
		done <- result{task, err}
	}()
	clk.BlockUntilTimer(90 * time.Second) // the client's send timeout
	clk.BlockUntilTimer(80 * time.Second) // the fake's hold
	clk.Advance(80 * time.Second)
	r := <-done
	if r.err != nil || r.task.ID == "" {
		t.Fatalf("Send = %+v, %v", r.task, r.err)
	}
}

func TestSend_TimeoutIs90s(t *testing.T) {
	srv, c, clk := fake(t)
	session := newSession(t, c)
	srv.HoldNextSend(100 * time.Second)
	done := make(chan error, 1)
	go func() {
		_, err := c.Send(t.Context(), agent, session, "m-1", "hello")
		done <- err
	}()
	clk.BlockUntilTimer(90 * time.Second)
	clk.BlockUntilTimer(100 * time.Second)
	clk.Advance(89 * time.Second)
	select {
	case err := <-done:
		t.Fatalf("Send ended after 89 s: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	clk.Advance(time.Second)
	if err := <-done; !errors.Is(err, contract.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if n := len(srv.Turns(session)); n != 0 {
		t.Fatalf("%d turns, a send that timed out starts none", n)
	}
}

func TestSend_RefusedAfterWaitThenSendAgain(t *testing.T) {
	srv, c, clk := fake(t)
	session := newSession(t, c)
	srv.HoldNextSend(60 * time.Second)
	srv.RefuseNextSend()
	done := make(chan error, 1)
	go func() {
		_, err := c.Send(t.Context(), agent, session, "m-1", "hello")
		done <- err
	}()
	clk.BlockUntilTimer(90 * time.Second)
	clk.BlockUntilTimer(60 * time.Second)
	clk.Advance(60 * time.Second)
	if err := <-done; !errors.Is(err, contract.ErrNotAccepted) || errors.Is(err, contract.ErrBusy) {
		t.Fatalf("err = %v, want ErrNotAccepted only", err)
	}
	if n := len(srv.Turns(session)); n != 0 {
		t.Fatalf("%d turns after a refusal, want 0", n)
	}
	if _, err := c.Send(t.Context(), agent, session, "m-1", "hello"); err != nil {
		t.Fatalf("send again with the same message id: %v", err)
	}
	if n := len(srv.Turns(session)); n != 1 {
		t.Fatalf("%d turns, want 1", n)
	}
}

func TestCreateSession_SameRequestID(t *testing.T) {
	srv, c, _ := fake(t)
	a, err := c.CreateSession(t.Context(), agent, "req-1", "room one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateSession(t.Context(), agent, "req-1", "room one")
	if err != nil || a != b || a == uuid.Nil {
		t.Fatalf("second call = %s, %v, want %s", b, err, a)
	}
	if other, err := c.CreateSession(t.Context(), agent, "req-2", "room two"); err != nil || other == a {
		t.Fatalf("other request id = %s, %v", other, err)
	}
	if n := len(srv.Sessions()); n != 2 {
		t.Fatalf("%d sessions, want 2", n)
	}
}

func TestRevertSession(t *testing.T) {
	srv, c, _ := fake(t)
	session := newSession(t, c)
	if err := c.RevertSession(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	if got := srv.Reverted(); len(got) != 1 || got[0] != session {
		t.Fatalf("reverted = %v", got)
	}
	srv.DeleteSession(session)
	if err := c.RevertSession(t.Context(), session); !errors.Is(err, contract.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestListAgents(t *testing.T) {
	srv, c, _ := fake(t)
	srv.PageSize = 2
	want := []contract.AgentInfo{
		{Ref: contract.AgentRef{Namespace: "agents", Name: "chat"}, Description: "talks", Ready: true},
		{Ref: contract.AgentRef{Namespace: "agents", Name: "idle"}, Description: "waits", Ready: false},
		{Ref: contract.AgentRef{Namespace: "other", Name: "third"}, Ready: true},
	}
	for _, a := range want {
		srv.AddAgent(a.Ref, a.Description, a.Ready)
	}
	got, err := c.ListAgents(t.Context())
	if err != nil || len(got) != 3 {
		t.Fatalf("ListAgents = %+v, %v", got, err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("agent %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestAnswer_WireFormat(t *testing.T) {
	task, ctxID := uuid.NewString(), uuid.NewString()
	s := newStub(t, 200, fixture(t, "question_task.json", "{{task}}", task, "{{context}}", ctxID))
	c := newClient(t, s.URL)
	got, err := c.GetTask(t.Context(), agent, uuid.Nil, task)
	if err != nil || got.State != contract.TaskInputRequired || got.Ask == nil {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	want := contract.Ask{ID: "ask-1", Kind: contract.AskQuestion, Questions: []contract.Question{
		{Text: "Which colour?", Choices: []string{"red", "blue"}},
		{Text: "Which sizes?", Choices: []string{"s", "m", "l"}, Multiple: true},
	}}
	if b, _ := json.Marshal(got.Ask); string(b) != mustJSON(want) {
		t.Fatalf("Ask = %s, want %s", b, mustJSON(want))
	}
	// the stub answers with the question again; only the request matters here
	_, _ = c.Answer(t.Context(), agent, got, "m-9", [][]string{{"blue"}, {"s", "m"}})
	p := s.lastParams(t)
	sameJSON(t, p["message"], fixture(t, "answer_message.json", "{{message}}", "m-9", "{{task}}", task, "{{context}}", ctxID))
	sameJSON(t, p["configuration"], []byte(`{"returnImmediately":true}`))

	if _, err := c.Answer(t.Context(), agent, got, "m-9", [][]string{{"blue"}}); err == nil {
		t.Fatal("one answer for two questions was sent")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestDecline_WireFormat(t *testing.T) {
	task, ctxID := uuid.NewString(), uuid.NewString()
	s := newStub(t, 200, fixture(t, "approval_task.json", "{{task}}", task, "{{context}}", ctxID))
	c := newClient(t, s.URL)
	got, err := c.GetTask(t.Context(), agent, uuid.Nil, task)
	if err != nil || got.Ask == nil || got.Ask.Kind != contract.AskApproval || len(got.Ask.Approvals) != 2 || got.Ask.Approvals[1] != (contract.Approval{ID: "ap-2", Name: "delete"}) {
		t.Fatalf("GetTask = %+v, %v", got, err)
	}
	_, _ = c.Decline(t.Context(), agent, got, "m-9", "not now")
	p := s.lastParams(t)
	sameJSON(t, p["message"], fixture(t, "decline_message.json", "{{message}}", "m-9", "{{task}}", task, "{{context}}", ctxID))
	sameJSON(t, p["configuration"], []byte(`{"returnImmediately":true}`))
}

func TestAnswer_RoundTrip(t *testing.T) {
	srv, c, _ := fake(t)
	got := make(chan [][]string, 1)
	srv.OnTurn(func(tn fakekagent.Turn) {
		a, err := tn.Ask(contract.Question{Text: "Which colour?", Choices: []string{"red", "blue"}})
		if err == nil {
			got <- a
			tn.Say("thanks")
		}
	})
	session := newSession(t, c)
	task, err := c.Send(t.Context(), agent, session, "m-1", "hello")
	if err != nil {
		t.Fatal(err)
	}
	asked, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
	if err != nil || asked.State != contract.TaskInputRequired || asked.Ask == nil || len(asked.Ask.Questions) != 1 {
		t.Fatalf("Follow = %+v, %v", asked, err)
	}
	if _, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"blue"}}); err != nil {
		t.Fatal(err)
	}
	if a := <-got; len(a) != 1 || len(a[0]) != 1 || a[0][0] != "blue" {
		t.Fatalf("the agent got %v", a)
	}
	done, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
	if err != nil || done.State != contract.TaskCompleted {
		t.Fatalf("Follow after the answer = %+v, %v", done, err)
	}
}

func TestAnswer_WrongIDFailsTheTask(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { _, _ = tn.Ask(contract.Question{Text: "Which colour?"}) })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	asked, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	asked.Ask.ID = "other"
	if _, err := c.Answer(t.Context(), agent, asked, "m-2", [][]string{{"x"}}); err != nil {
		t.Fatal(err)
	}
	if done, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, ""); err != nil || done.State != contract.TaskFailed {
		t.Fatalf("Follow = %+v, %v, want failed", done, err)
	}
}

func TestFollow_Stream(t *testing.T) {
	srv, c, _ := fake(t)
	release := make(chan struct{})
	srv.OnTurn(func(tn fakekagent.Turn) { <-release; tn.Say("done") })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	done := make(chan contract.Task, 1)
	go func() {
		got, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	waitFor(t, "the stream", func() bool { return calls(srv, "SubscribeToTask") > 0 })
	close(release)
	if got := <-done; got.State != contract.TaskCompleted || got.ID != task.ID {
		t.Fatalf("Follow = %+v", got)
	}
}

func TestFollow_StreamLost(t *testing.T) {
	srv, c, clk := fake(t)
	release := make(chan struct{})
	srv.OnTurn(func(tn fakekagent.Turn) { <-release })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	srv.DropNextResponse("SubscribeToTask")

	done := make(chan contract.Task, 1)
	go func() {
		got, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	clk.BlockUntilTimer(3 * time.Second) // Follow lost its stream and waits 3 s
	close(release)
	waitFor(t, "the turn to end", func() bool { return srv.Turns(session)[0].State() == contract.TaskCompleted })
	clk.Advance(3 * time.Second)
	if got := <-done; got.State != contract.TaskCompleted {
		t.Fatalf("Follow = %+v", got)
	}
	if n := calls(srv, "SubscribeToTask"); n != 1 {
		t.Fatalf("%d streams, want the one that was lost", n)
	}
	if n := calls(srv, "GetTask"); n < 2 {
		t.Fatalf("%d GetTask calls, want one after the 3 s as well", n)
	}
}

func TestFollow_SilentFiveMinutes(t *testing.T) {
	srv, c, clk := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Sleep(5 * time.Minute); tn.Say("done") })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	clk.BlockUntilTimer(5 * time.Minute) // the turn sleeps; the stream below has no timer of its own
	done := make(chan error, 1)
	var got contract.Task
	go func() {
		var err error
		got, err = c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
		done <- err
	}()
	waitFor(t, "the stream", func() bool { return srv.Streams() > 0 })
	clk.BlockUntilTimer(time.Minute) // the stream's own check; the turn's 5 min sleep is the other timer
	for i := 0; i < 5; i++ {
		clk.Advance(59 * time.Second)
		select {
		case err := <-done:
			t.Fatalf("Follow ended after %d s of silence: %v", 59*(i+1), err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	clk.Advance(5 * time.Second)
	if err := <-done; err != nil || got.State != contract.TaskCompleted {
		t.Fatalf("Follow = %+v, %v", got, err)
	}
}

func TestFollow_EndsWithContext(t *testing.T) {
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
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFollow_FailedTask(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) { tn.Fail("model not reachable") })
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	if got, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, ""); err != nil || got.State != contract.TaskFailed {
		t.Fatalf("Follow = %+v, %v", got, err)
	}
}

func TestFollow_UnknownTask(t *testing.T) {
	_, c, _ := fake(t)
	if _, err := c.Follow(t.Context(), agent, uuid.Nil, "no-such-task", ""); !errors.Is(err, contract.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestNew_RejectsOtherAddresses(t *testing.T) {
	for _, u := range []string{"", "kagent:8083", "ftp://kagent:8083", "http://"} {
		if _, err := kagent.New(cfg(u)); err == nil {
			t.Errorf("New(%q) accepted", u)
		}
	}
}

func TestFollow_BigEventOnStream(t *testing.T) {
	srv, c, _ := fake(t)
	srv.OnTurn(func(tn fakekagent.Turn) {
		tn.Say(strings.Repeat("x", 9<<20)) // the first event of the stream holds the whole text
		tn.Hang()
	})
	session := newSession(t, c)
	task, _ := c.Send(t.Context(), agent, session, "m-1", "hello")
	// The text must be in the task before the stream starts, or the first event is a small one.
	waitForWithin(t, time.Minute, "the text", func() bool { return len(srv.Turns(session)[0].Output()) == 9<<20 })
	done := make(chan contract.Task, 1)
	go func() {
		got, err := c.Follow(t.Context(), agent, task.SessionID, task.ID, "")
		if err != nil {
			t.Error(err)
		}
		done <- got
	}()
	waitForWithin(t, time.Minute, "the stream", func() bool { return srv.Streams() > 0 }) // the 9 MB event is on the wire
	// A reader that cannot take the event gives up the stream at once, and the cancel would then be
	// found by polling. The wait only makes a false pass unlikely; load can never fail the test.
	for i := 0; i < 500 && srv.DroppedStreams() == 0; i++ {
		time.Sleep(time.Millisecond)
	}
	if srv.DroppedStreams() > 0 {
		t.Fatal("Follow left the stream with the 9 MB event on it")
	}
	if err := c.Cancel(t.Context(), agent, task.ID); err != nil {
		t.Fatal(err)
	}
	// The stream carries the end; a lost stream would leave Follow waiting for the fake clock.
	select {
	case got := <-done:
		if got.State != contract.TaskCanceled {
			t.Fatalf("Follow = %+v", got)
		}
	case <-time.After(60 * time.Second): // far above any load; only a stream that is never read gets here
		t.Fatal("Follow did not read the stream with a 9 MB event")
	}
}

func TestErrors_NeverCarryTheAnswer(t *testing.T) {
	s := newStub(t, 200, []byte(`{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t","secret":"FILE-CONTENT-MARKER"},"other":"FILE-CONTENT-MARKER"}}`))
	_, err := newClient(t, s.URL).Send(t.Context(), agent, uuid.New(), "m-1", "hello")
	if !errors.Is(err, contract.ErrUnavailable) || strings.Contains(err.Error(), "FILE-CONTENT-MARKER") {
		t.Fatalf("err = %v", err)
	}
}
