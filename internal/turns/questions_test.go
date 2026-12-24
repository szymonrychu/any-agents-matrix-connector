package turns

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

var lunch = contract.Question{Text: "Lunch?", Choices: []string{"soup", "salad"}}

// posted tells whether the outbox has sent everything.
func (r *rig) posted() bool {
	return query[int](r, "SELECT count(*)::int FROM outbound WHERE status = 'pending'")[0] == 0
}

// asking makes every turn whose text has the word "ask" ask the questions once, and returns where
// the answers go.
func (r *rig) asking(questions ...contract.Question) <-chan [][]string {
	got := make(chan [][]string, 10)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, ">ask") {
			answers, err := turn.Ask(questions...)
			if err == nil {
				got <- answers
			}
		}
	})
	return got
}

// untilAsked waits until n questions are in the room.
func (r *rig) untilAsked(n int) {
	r.t.Helper()
	r.until(fmt.Sprintf("%d posted questions", n), func() bool { return len(r.posts("question")) == n && r.posted() })
}

func (r *rig) wantAnswers(got <-chan [][]string, want string) {
	r.t.Helper()
	select {
	case a := <-got:
		if s := fmt.Sprint(a); s != want {
			r.t.Errorf("answers = %s, want %s", s, want)
		}
	case <-time.After(5 * time.Second):
		r.t.Errorf("the turn got no answer, want %s", want)
	}
}

// wantLater is wantAnswers for an answer that is still on its way.
func (r *rig) wantLater(got <-chan [][]string, want string) {
	r.t.Helper()
	r.until("the answer", func() bool { return len(got) > 0 })
	r.wantAnswers(got, want)
}

func TestQuestions_OneAfterAnother(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	run := r.untilStatus(roomA, "waiting")
	if run.WaitingSince == nil {
		t.Errorf("run = %+v", run)
	}
	r.pass(10 * time.Second)
	equal(t, "questions", r.posts("question"), "(1/2) Lunch?\n1. soup\n2. salad\nReply with a number or your own text.")
	r.message(roomA, "2")
	r.untilAsked(2)
	equal(t, "second question", r.posts("question")[1:], "(2/2) When?")
	r.pass(10 * time.Second)
	if n := r.k.answers; n != 0 {
		t.Errorf("%d answers sent before the last question", n)
	}
	r.message(roomA, "at noon")
	ended := r.untilEnded(roomA, 1)[0]
	r.wantAnswers(got, "[[salad] [at noon]]")
	if ended.Status != "done" || r.k.answers != 1 {
		t.Errorf("run = %+v, %d answers", ended, r.k.answers)
	}
	equal(t, "messages", r.states(roomA), "ask me: handled", "2: handled", "at noon: handled")
	if ids := query[int64](r, "SELECT DISTINCT run_id FROM inbound"); len(ids) != 1 || ids[0] != run.ID {
		t.Errorf("runs of the messages = %v", ids)
	}
	equal(t, "question rows", query[string](r, "SELECT kind || ' ' || status FROM questions"), "question answered")
	if ids := r.sentIDs(); len(ids) != 2 || ids[1] != query[uuid.UUID](r, "SELECT message_id FROM questions")[0].String() {
		t.Errorf("sent message ids = %v", ids)
	}
	if n := len(r.turns()); n != 1 {
		t.Errorf("%d turns, want 1", n)
	}
	equal(t, "transaction ids", query[string](r, "SELECT split_part(txn_id, '-', 3) || '-' || split_part(txn_id, '-', 4) FROM outbound ORDER BY id"), "0-0", "1-0")
}

// A long question is posted in pieces.
func TestQuestion_IsSplit(t *testing.T) {
	r := newRig(t)
	r.change(func(v *settings.Values) { v.Limits.Turns.ReplyChunkChars = 100 })
	got := r.asking(contract.Question{Text: strings.TrimSpace(strings.Repeat("long words ", 25))})
	r.message(roomA, "ask me")
	r.start()
	r.until("the question", func() bool { return len(r.posts("question")) > 2 && r.posted() })
	r.message(roomA, "fine")
	r.untilEnded(roomA, 1)
	r.wantAnswers(got, "[[fine]]")
	for _, body := range r.posts("question") {
		if len(body) > 100 {
			t.Errorf("a post has %d characters", len(body))
		}
	}
}

func TestQuestion_TimeoutPauses(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		_, _ = turn.Ask(lunch)
		select {
		case <-release:
		case <-turn.Stopped():
		}
	})
	r.message(roomA, "hello")
	r.start()
	r.untilAsked(1)
	waiting := r.untilStatus(roomA, "waiting")
	r.clk.Advance(3 * time.Hour)
	r.pass(10 * time.Second)
	if run := r.runs(roomA)[0]; run.Status != "waiting" || r.calls("CancelTask") != 0 {
		t.Errorf("run = %+v", run)
	}
	r.start() // also for a new process
	r.pass(10 * time.Second)
	r.message(roomA, "1")
	run := r.untilStatus(roomA, "running")
	if d := run.DeadlineAt.Sub(*waiting.DeadlineAt); d < 3*time.Hour || d > 3*time.Hour+2*time.Minute {
		t.Errorf("the limit moved by %s, want 3 hours", d)
	}
	r.pass(10 * time.Second)
	if got := r.runs(roomA)[0].Status; got != "running" {
		t.Errorf("run is %s", got)
	}
	close(release)
	if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	equal(t, "questions", r.posts("question"), "Lunch?\n1. soup\n2. salad\nReply with a number or your own text.")
}

func TestAnswer_MentionIsStripped(t *testing.T) {
	r := newRig(t)
	r.patch(roomA, store.RoomSettingsPatch{AgentAliases: store.Put([]string{"assistant"})})
	got := r.asking(lunch)
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "@assistant 2")
	r.untilEnded(roomA, 1)
	r.wantAnswers(got, "[[salad]]")
}

func TestAnswer_OlderMessageIsNotTheAnswer(t *testing.T) {
	r := newRig(t)
	asked := make(chan struct{})
	got := make(chan [][]string, 1)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, ">ask") {
			<-asked
			answers, _ := turn.Ask(lunch)
			got <- answers
		}
	})
	r.message(roomA, "ask me")
	r.start()
	r.untilStatus(roomA, "running")
	r.message(roomA, "1")
	close(asked)
	// The outbox is slow: what arrives before the question is in the room is no answer either.
	r.noOutbox = true
	r.until("the question", func() bool { return len(r.posts("question")) == 1 })
	r.message(roomA, "also early")
	r.pass(10 * time.Second)
	r.noOutbox = false
	r.until("the post", r.posted)
	r.pass(10 * time.Second)
	equal(t, "messages", r.states(roomA), "ask me: in-progress", "1: new", "also early: new")
	r.message(roomA, "2")
	r.untilEnded(roomA, 2)
	r.wantAnswers(got, "[[salad]]")
	equal(t, "messages", r.states(roomA), "ask me: handled", "1: handled", "also early: handled", "2: handled")
	next := r.prompts(roomA)[1]
	if !strings.Contains(next, ">1<") || !strings.Contains(next, ">also early<") || strings.Contains(next, ">2<") {
		t.Errorf("next prompt = %s", next)
	}
}

func TestAnswer_AfterSessionExpired(t *testing.T) {
	r := newRig(t)
	r.asking(lunch)
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	old := *r.runs(roomA)[0].SessionID
	r.srv.DeleteSession(old)
	r.message(roomA, "soup please")
	runs := r.untilEnded(roomA, 2)
	if runs[0].Status != "failed" || *runs[0].Reason != "session_gone" || runs[1].Status != "done" || runs[1].Kind != "first" || *runs[1].SessionID == old {
		t.Errorf("runs = %+v", runs)
	}
	text := r.prompts(roomA)
	if len(text) != 1 || !strings.Contains(text[0], ">soup please<") || strings.Contains(text[0], "ask me") {
		t.Errorf("prompts = %v", text)
	}
	equal(t, "bindings", r.bindings(roomA), "inbound session_gone", "inbound active")
	equal(t, "errors", r.posts("error"))
	equal(t, "messages", r.states(roomA), "ask me: failed session_gone", "soup please: handled")
	equal(t, "question rows", query[string](r, "SELECT status FROM questions"), "closed")
}

// With two questions the session can be gone after the first answer: no answer is lost.
func TestAnswer_AfterSessionExpired_SecondQuestion(t *testing.T) {
	r := newRig(t)
	r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "soup please")
	r.untilAsked(2)
	r.srv.DeleteSession(*r.runs(roomA)[0].SessionID)
	r.message(roomA, "at noon")
	r.untilEnded(roomA, 2)
	text := r.prompts(roomA)
	if len(text) != 1 || !strings.Contains(text[0], ">soup please<") || !strings.Contains(text[0], ">at noon<") {
		t.Errorf("prompts = %v", text)
	}
	equal(t, "messages", r.states(roomA), "ask me: failed session_gone", "soup please: handled", "at noon: handled")
}

// The owner answered on kagent's page: the next message is no answer.
func TestAnswer_GivenOnThePage(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	run := r.runs(roomA)[0]
	task, err := r.k.Kagent.GetTask(t.Context(), chat, *run.SessionID, *run.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.k.Kagent.Answer(t.Context(), chat, task, uuid.NewString(), [][]string{{"salad"}, {"noon"}}); err != nil {
		t.Fatal(err)
	}
	r.wantAnswers(got, "[[salad] [noon]]")
	r.message(roomA, "thanks")
	r.untilEnded(roomA, 2)
	if n := r.k.answers; n != 0 {
		t.Errorf("%d answers sent", n)
	}
	if n := len(r.posts("question")); n != 1 {
		t.Errorf("%d questions posted, want only the first", n)
	}
	equal(t, "messages", r.states(roomA), "ask me: handled", "thanks: handled")
	if text := r.prompts(roomA); len(text) != 2 || !strings.Contains(text[1], ">thanks<") {
		t.Errorf("prompts = %v", text)
	}
}

// After ErrUnavailable from Answer kagent may have taken it or not: it is sent again only when the
// same question is still open.
func TestAnswer_LostAnswerIsNotRepeated(t *testing.T) {
	for _, tt := range []struct {
		name  string
		taken bool
		sends int
	}{{"taken", true, 1}, {"not taken", false, 2}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			got := r.asking(lunch)
			var calls atomic.Int32
			r.k.hook(func() {
				r.k.answer = func() (bool, error) {
					if calls.Add(1) == 1 {
						return tt.taken, contract.ErrUnavailable
					}
					return false, nil
				}
			})
			r.message(roomA, "ask me")
			r.start()
			r.untilAsked(1)
			r.message(roomA, "2")
			if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
				t.Errorf("run = %+v", run)
			}
			r.wantAnswers(got, "[[salad]]")
			if n := int(calls.Load()); n != tt.sends {
				t.Errorf("%d answers sent, want %d", n, tt.sends)
			}
			equal(t, "question rows", query[string](r, "SELECT status FROM questions"), "answered")
		})
	}
}

// The process ends after kagent took the answer and before that is stored.
func TestAnswer_CrashAfterAnswer(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch)
	r.k.hook(func() {
		r.k.answer = func() (bool, error) {
			r.cancel()
			return true, contract.ErrUnavailable
		}
	})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "2")
	r.wantLater(got, "[[salad]]")
	r.stop()
	if run := r.runs(roomA)[0]; run.Status != "waiting" {
		t.Fatalf("after the crash the run is %+v", run)
	}
	r.start()
	if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	r.pass(10 * time.Second)
	if n := len(r.turns()); n != 1 || r.k.answers != 1 {
		t.Errorf("%d turns and %d answers, want 1 and 1", n, r.k.answers)
	}
	equal(t, "messages", r.states(roomA), "ask me: handled", "2: handled")
}

// An answer that is too large to read was taken as well.
func TestAnswer_TooLargeMeansTaken(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch)
	r.k.hook(func() { r.k.answer = func() (bool, error) { return true, contract.ErrAnswerTooLarge } })
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "1")
	r.untilEnded(roomA, 1)
	r.wantAnswers(got, "[[soup]]")
	if r.k.answers != 1 {
		t.Errorf("%d answers sent, want 1", r.k.answers)
	}
}

// A new process goes on where the question was: nothing is asked or answered twice.
func TestQuestion_Restart(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.start()
	r.pass(10 * time.Second)
	r.message(roomA, "1")
	r.untilAsked(2)
	r.start()
	r.pass(10 * time.Second)
	r.stop()
	r.message(roomA, "noon")
	// The last answer is stored, but the process ends before kagent has it.
	r.k.hook(func() { r.k.get = func(string) error { return contract.ErrUnavailable } })
	r.start()
	r.pass(10 * time.Second)
	r.stop()
	r.k.hook(func() { r.k.get = nil })
	r.start()
	r.untilEnded(roomA, 1)
	r.wantAnswers(got, "[[soup] [noon]]")
	if n := len(r.posts("question")); n != 2 || r.k.answers != 1 {
		t.Errorf("%d questions posted, %d answers sent", n, r.k.answers)
	}
}

// Two asks in one turn are two rows, and the second is not taken for the first.
func TestQuestions_TwoAsks(t *testing.T) {
	r := newRig(t)
	got := make(chan string, 2)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		for _, q := range []string{"First?", "Second?"} {
			a, _ := turn.Ask(contract.Question{Text: q})
			got <- fmt.Sprint(a)
		}
	})
	r.message(roomA, "hello")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "a")
	r.untilAsked(2)
	r.message(roomA, "b")
	r.untilEnded(roomA, 1)
	if a, b := <-got, <-got; a != "[[a]]" || b != "[[b]]" {
		t.Errorf("answers = %s, %s", a, b)
	}
	equal(t, "questions", r.posts("question"), "First?", "Second?")
}

// The room refuses the post (it is paused for agents, or the bot was removed): nobody can answer.
func TestQuestion_CannotBePosted(t *testing.T) {
	r := newRig(t)
	r.noOutbox = true
	r.asking(lunch)
	r.message(roomA, "ask me")
	r.start()
	r.until("the question", func() bool { return len(r.posts("question")) == 1 })
	r.exec("UPDATE outbound SET status = 'failed', reason = 'forbidden'")
	run := r.untilEnded(roomA, 1)[0]
	if run.Status != "failed" || *run.Reason != "question_not_posted" || r.calls("CancelTask") != 1 {
		t.Errorf("run = %+v", run)
	}
}

// A question with the pseudonym of a hidden person must not reach the room.
func TestQuestion_PseudonymFailsTheTurn(t *testing.T) {
	for _, q := range []contract.Question{{Text: "Is admin-abcdefabcdef right?"}, {Text: "Who?", Choices: []string{"me", "user-abcdefabcdef"}}} {
		r := newRig(t)
		r.patch(roomA, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
		r.asking(contract.Question{Text: "Fine?"}, q)
		r.message(roomA, "ask me")
		r.message(roomB, "ask me")
		r.start()
		run := r.untilEnded(roomA, 1)[0]
		if run.Status != "failed" || *run.Reason != "pseudonym_disclosed" || r.calls("CancelTask") != 1 {
			t.Errorf("run = %+v", run)
		}
		equal(t, "errors", r.posts("error"), errorText)
		// In a room that shows names the text is just text.
		r.until("the question of room b", func() bool { return slices.Equal(r.posts("question"), []string{"(1/2) Fine?"}) })
		equal(t, "rooms with a question", query[string](r, "SELECT room_id FROM outbound WHERE kind = 'question'"), roomB)
		r.stop()
	}
}

func TestApproval_IsDeclined(t *testing.T) {
	r := newRig(t)
	got := make(chan []fakekagent.Decision, 1)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		d, _ := turn.AskApproval("delete_everything", "send_mail")
		got <- d
	})
	r.message(roomA, "hello")
	r.start()
	if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	d := <-got
	if len(d) != 2 {
		t.Fatalf("decisions = %+v", d)
	}
	for _, one := range d {
		if one.Approved || one.Reason != "Approvals are not available in chat." {
			t.Errorf("decision = %+v", one)
		}
	}
	equal(t, "posts", query[string](r, "SELECT body FROM outbound"))
	equal(t, "question rows", query[string](r, "SELECT kind || ' ' || status FROM questions"), "approval answered")
}

func TestTyping_OffWhileAsking(t *testing.T) {
	r := newRig(t)
	end := make(chan struct{})
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		_, _ = turn.Ask(lunch)
		<-end
	})
	r.message(roomA, "hello")
	r.start()
	r.untilAsked(1)
	r.until("typing off", func() bool { return !r.m.isTyping(roomA) })
	shown := r.m.count("typing " + roomA + " true")
	r.pass(time.Minute)
	if n := r.m.count("typing " + roomA + " true"); n != shown || r.m.isTyping(roomA) {
		t.Errorf("typing was shown %d times while the question waits", n-shown)
	}
	r.message(roomA, "1")
	r.until("typing again", func() bool { return r.m.isTyping(roomA) })
	close(end)
	r.untilEnded(roomA, 1)
	r.until("typing off", func() bool { return !r.m.isTyping(roomA) })
}

// R46: a question that nobody answers ends after 24 hours: the task is cancelled, the room gets
// the sentence, and the answer to an earlier question is a new message again for the next turn.
func TestQuestion_Expires(t *testing.T) {
	r := newRig(t)
	r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "2")
	r.untilAsked(2)
	r.clk.Advance(questionTTL - time.Minute)
	r.pass(10 * time.Second)
	if run := r.runs(roomA)[0]; run.Status != "waiting" {
		t.Fatalf("before the day is over: %+v", run)
	}
	r.clk.Advance(time.Minute)
	run := r.untilEnded(roomA, 1)[0]
	if run.Status != "failed" || *run.Reason != "question_expired" || r.calls("CancelTask") == 0 {
		t.Errorf("run = %+v, %d cancels", run, r.calls("CancelTask"))
	}
	equal(t, "errors", r.posts("error"), errorText)
	r.untilStates(roomA, "ask me: failed question_expired", "2: handled")
	if text := r.prompts(roomA); len(text) != 2 || !strings.Contains(text[1], ">2<") {
		t.Errorf("prompts = %v", text)
	}
}

// R46: while a question waits, the task is read now and then: a cancel on kagent's page or a
// deleted session ends the wait within minutes, without a message in the room.
func TestQuestion_WaitNoticesTheTask(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		posts        []string
		do           func(r *rig, run store.Run)
	}{
		{"cancelled on the page", "cancelled", []string{errorText}, func(r *rig, run store.Run) {
			if err := r.k.Kagent.Cancel(r.t.Context(), chat, *run.TaskID); err != nil {
				r.t.Fatal(err)
			}
		}},
		{"session deleted", "session_gone", nil, func(r *rig, run store.Run) { r.srv.DeleteSession(*run.SessionID) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.asking(lunch)
			r.message(roomA, "ask me")
			r.start()
			r.untilAsked(1)
			r.pass(10 * time.Second)
			at := r.clk.Now()
			tt.do(r, r.untilStatus(roomA, "waiting"))
			run := r.untilEnded(roomA, 1)[0]
			if run.Status != "failed" || *run.Reason != tt.reason || run.FinishedAt.Sub(at) > questionPoll+time.Minute {
				t.Errorf("run = %+v, noticed after %s", run, run.FinishedAt.Sub(at))
			}
			equal(t, "errors", r.posts("error"), tt.posts...)
		})
	}
}

// An ask answered on kagent's page after the room answered its first question: kagent never got
// that answer, so it is a new message again and starts the next turn.
func TestAnswer_GivenOnThePage_AfterAFirstAnswer(t *testing.T) {
	r := newRig(t)
	got := r.asking(lunch, contract.Question{Text: "When?"})
	r.message(roomA, "ask me")
	r.start()
	r.untilAsked(1)
	r.message(roomA, "2")
	r.untilAsked(2)
	run := r.runs(roomA)[0]
	task, err := r.k.Kagent.GetTask(t.Context(), chat, *run.SessionID, *run.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.k.Kagent.Answer(t.Context(), chat, task, uuid.NewString(), [][]string{{"soup"}, {"noon"}}); err != nil {
		t.Fatal(err)
	}
	r.wantAnswers(got, "[[soup] [noon]]")
	r.untilEnded(roomA, 2)
	equal(t, "messages", r.states(roomA), "ask me: handled", "2: handled")
	if text := r.prompts(roomA); len(text) != 2 || !strings.Contains(text[1], ">2<") {
		t.Errorf("prompts = %v", text)
	}
	if n := r.k.answers; n != 0 {
		t.Errorf("%d answers sent", n)
	}
}
