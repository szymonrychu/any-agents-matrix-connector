package turns

import (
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

// Port of the timeout case of test_failure_and_timeout_notice.
func TestTimeout(t *testing.T) {
	r := newRig(t)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, "endless") {
			turn.Hang()
		}
	})
	r.message(roomA, "endless")
	r.start()
	run := r.untilStatus(roomA, "running")
	if !run.DeadlineAt.Equal(run.AcceptedAt.Add(1800 * time.Second)) {
		t.Errorf("run = %+v", run)
	}
	r.pass(60 * time.Second)
	r.clk.Advance(run.DeadlineAt.Sub(r.clk.Now()) - 5*time.Second)
	time.Sleep(20 * time.Millisecond)
	if n := r.calls("CancelTask"); n != 0 || r.runs(roomA)[0].Status != "running" {
		t.Errorf("%d cancels before the limit", n)
	}
	ended := r.untilEnded(roomA, 1)[0]
	if ended.Status != "failed" || *ended.Reason != "timeout" || ended.FinishedAt.Before(*run.DeadlineAt) {
		t.Errorf("run = %+v", ended)
	}
	if n := r.calls("CancelTask"); n != 1 || r.turns()[0].State() != contract.TaskCanceled {
		t.Errorf("%d cancels, the turn is %s", n, r.turns()[0].State())
	}
	r.until("typing off", func() bool { return !r.m.isTyping(roomA) })
	equal(t, "errors", r.posts("error"), "Sorry, the agent could not answer that message.")
	equal(t, "messages", r.states(roomA), "endless: failed timeout")
	equal(t, "results", r.tm.all(), "timeout")

	r.message(roomA, "next")
	r.untilStates(roomA, "endless: failed timeout", "next: handled")
	if runs := r.runs(roomA); *runs[1].SessionID != *ended.SessionID {
		t.Error("the next message has another session")
	}
	equal(t, "errors", r.posts("error"), errorText)
}

// kagent did not take the cancel: the turn still holds the session, and the next message ends it.
func TestTimeout_LostCancelIsRepeated(t *testing.T) {
	r := newRig(t)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, "endless") {
			turn.Hang()
		}
	})
	var tries atomic.Int32
	r.k.hook(func() {
		r.k.cancel = func(string) error {
			if tries.Add(1) <= cancelTries {
				return contract.ErrUnavailable
			}
			return nil
		}
	})
	r.message(roomA, "endless")
	r.start()
	r.untilStatus(roomA, "running")
	r.clk.Advance(1800 * time.Second)
	r.untilEnded(roomA, 1)
	equal(t, "messages", r.states(roomA), "endless: failed timeout")
	if n := r.calls("CancelTask"); n != 0 {
		t.Fatalf("%d cancels reached kagent", n)
	}
	r.message(roomA, "next")
	r.untilStates(roomA, "endless: failed timeout", "next: handled")
	if turns := r.turns(); len(turns) != 2 || turns[0].State() != contract.TaskCanceled {
		t.Errorf("%d turns, the first is %s", len(turns), turns[0].State())
	}
}

// A turn that ended while the connector was away is judged by its end, not by the clock.
func TestTimeout_EndedWhileAway(t *testing.T) {
	for _, tt := range []struct {
		name, status, reason string
		finish               bool
	}{{"completed", "done", "", true}, {"still runs", "failed", "timeout", false}} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.srv.OnTurn(func(turn fakekagent.Turn) { turn.Hang() })
			r.message(roomA, "hello")
			r.start()
			r.untilStatus(roomA, "running")
			r.stop()
			if tt.finish {
				r.turns()[0].Finish()
			}
			r.clk.Advance(2 * time.Hour)
			r.start()
			run := r.untilEnded(roomA, 1)[0]
			reason := ""
			if run.Reason != nil {
				reason = *run.Reason
			}
			if run.Status != tt.status || reason != tt.reason {
				t.Errorf("run = %s %s, want %s %s", run.Status, reason, tt.status, tt.reason)
			}
		})
	}
}

// The process dies between the cancel and the end of the run: the reason is still the timeout.
func TestTimeout_CrashAfterCancel(t *testing.T) {
	r := newRig(t)
	r.srv.OnTurn(func(turn fakekagent.Turn) { turn.Hang() })
	r.message(roomA, "hello")
	r.start()
	r.untilStatus(roomA, "running")
	r.stop()
	turn := r.turns()[0]
	if err := r.k.Kagent.Cancel(t.Context(), turn.Agent, turn.ID); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(1801 * time.Second)
	r.start()
	if run := r.untilEnded(roomA, 1)[0]; *run.Reason != "timeout" {
		t.Errorf("run = %+v", run)
	}
}

// Port of the other cases of test_failure_and_timeout_notice, of
// test_first_run_message_not_found_fails_with_notice and of test_orchestrator_error_isolated_to_its_run.
func TestTurnFails_OneErrorSentence(t *testing.T) {
	tests := []struct {
		name, reason string
		end          func(r *rig, turn fakekagent.Turn)
		binding      string
	}{
		{"failed", "turn_failed", func(_ *rig, turn fakekagent.Turn) { turn.Fail("secret detail") }, "inbound active"},
		{"cancelled on the page", "cancelled", func(r *rig, turn fakekagent.Turn) {
			if err := r.k.Kagent.Cancel(r.t.Context(), turn.Agent, turn.ID); err != nil {
				r.t.Error(err)
			}
		}, "inbound active"},
		{"session deleted", "session_gone", func(r *rig, turn fakekagent.Turn) {
			r.k.hook(func() { r.k.follow = func(string) error { return contract.ErrNotFound } })
			r.srv.DeleteSession(turn.Session)
		}, "inbound session_gone"},
		{"answer too large", "answer_too_large", func(r *rig, turn fakekagent.Turn) {
			r.k.hook(func() { r.k.follow = func(string) error { return contract.ErrAnswerTooLarge } })
		}, "inbound active"},
		{"refused", "rejected", func(r *rig, turn fakekagent.Turn) {
			r.k.hook(func() { r.k.follow = func(string) error { return contract.ErrRejected } })
		}, "inbound active"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			end := make(chan struct{})
			r.srv.OnTurn(func(turn fakekagent.Turn) {
				if strings.Contains(turn.Text, "bad") {
					<-end
					turn.Hang()
				}
			})
			r.message(roomA, "bad")
			r.message(roomB, "good")
			r.start()
			r.untilStatus(roomA, "running")
			r.untilEnded(roomB, 1)
			// A new engine asks kagent about the turn from the start.
			r.stop()
			tt.end(r, r.srv.Turns(*r.runs(roomA)[0].SessionID)[0])
			close(end)
			r.start()
			run := r.untilEnded(roomA, 1)[0]
			if run.Status != "failed" || *run.Reason != tt.reason {
				t.Errorf("run = %s %s, want %s", run.Status, *run.Reason, tt.reason)
			}
			equal(t, "messages", r.states(roomA), "bad: failed "+tt.reason)
			equal(t, "other room", r.states(roomB), "good: handled")
			equal(t, "errors", r.posts("error"), "Sorry, the agent could not answer that message.")
			equal(t, "bindings", r.bindings(roomA), tt.binding)
			r.until("typing off", func() bool { return !r.m.isTyping(roomA) })
			if strings.Contains(r.log.String(), "secret detail") {
				t.Error("the log has the text of the failure")
			}
			r.k.hook(func() { r.k.follow = nil })
			r.message(roomA, "next")
			r.untilStates(roomA, "bad: failed "+tt.reason, "next: handled")
		})
	}
}

// Port of test_completed_turn_posts_nothing with its leaked texts, and of the same in a room with hidden names.
func TestFinalTextIsNeverPosted(t *testing.T) {
	r := newRig(t)
	r.patch(roomB, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
	finals := []string{
		"The Polish summary is already in the room, and most of the map is finished",
		"\U0001f64f", "You approved proposal P-60", "\U0001f44d", "", "I told admin-abcdefabcdef.",
		"The deck list was checked and two cards are banned.",
	}
	var n atomic.Int32
	r.srv.OnTurn(func(turn fakekagent.Turn) { turn.Say(finals[int(n.Add(1)-1)/2]) })
	r.start()
	for i := range finals {
		for _, room := range []string{roomA, roomB} {
			r.message(room, "hi")
			r.untilEnded(room, i+1)
		}
	}
	r.pass(10 * time.Second)
	equal(t, "posts", query[string](r, "SELECT body FROM outbound"))
	equal(t, "other messages", query[string](r, "SELECT status FROM inbound WHERE status <> 'handled'"))
	for _, text := range finals {
		if text != "" && strings.Contains(r.log.String(), text) {
			t.Errorf("the log has the final text %q", text)
		}
	}
	if r.m.isTyping(roomA) || r.m.isTyping(roomB) {
		t.Error("typing is still shown")
	}
}

// The last event of the stream got lost: the turn still ends.
func TestFollow_LostFinalEvent(t *testing.T) {
	r := newRig(t)
	r.srv.SwallowNextFinalEvent()
	end := make(chan struct{})
	r.srv.OnTurn(func(fakekagent.Turn) { <-end })
	r.message(roomA, "hello")
	r.start()
	r.untilStatus(roomA, "running")
	close(end)
	r.untilStates(roomA, "hello: handled")
}

// Two rooms do not wait for each other, and a new engine goes on with the turns of the old one.
func TestRestart_FollowsTheRunningTurns(t *testing.T) {
	r := newRig(t)
	ends := map[string]chan struct{}{roomA: make(chan struct{}), roomB: make(chan struct{})}
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		for room, end := range ends {
			if strings.Contains(turn.Text, room) {
				<-end
			}
		}
	})
	r.message(roomA, "one")
	r.message(roomB, "two")
	r.start()
	a, b := r.untilStatus(roomA, "running"), r.untilStatus(roomB, "running")
	r.start()
	r.until("typing again", func() bool { return r.m.count("typing "+roomA+" true") > 1 })
	close(ends[roomB])
	r.untilEnded(roomB, 1)
	if got := r.runs(roomA)[0]; got.Status != "running" || *got.TaskID != *a.TaskID {
		t.Errorf("run = %+v", got)
	}
	close(ends[roomA])
	r.untilEnded(roomA, 1)
	if n := len(r.turns()); n != 2 || *b.TaskID == *a.TaskID {
		t.Errorf("%d turns, want 2", n)
	}
	results := r.tm.all()
	slices.Sort(results)
	equal(t, "results", results, "done", "done")
}

// Nothing a person or an agent wrote reaches the log.
func TestLog_HasNoText(t *testing.T) {
	r := newRig(t)
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		turn.Say("secret final")
		_, _ = turn.Ask(contract.Question{Text: "secret question", Choices: []string{"secret choice"}})
	})
	r.exec("INSERT INTO room_note_sections (room_id, section, body, version) VALUES ($1, 'requests', 'secret notes', 1)", roomA)
	r.message(roomA, "secret message")
	r.start()
	r.until("the question", func() bool { return len(r.posts("question")) == 1 && r.posted() })
	r.message(roomA, "secret answer")
	r.untilEnded(roomA, 1)
	for _, word := range []string{"secret", "Alice", "sso.example.com"} {
		if strings.Contains(r.log.String(), word) {
			t.Errorf("the log has %q:\n%s", word, r.log)
		}
	}
}

// memorySource makes the engine of the rig read an in-memory source, which can hold the time limits
// of a room and of an agent that the tables cannot.
func (r *rig) memorySource(change func(*settings.Data)) *settings.Memory {
	r.t.Helper()
	m := settings.NewMemory(r.values)
	m.Update(func(d *settings.Data) {
		d.Connector.DefaultAgent = chat.String()
		d.Connector.Limits.Turns.RunTimeout = 30 * time.Minute
		change(d)
	})
	r.src = m
	return m
}

// The time limit of a turn is the one of its room, else the one of its agent, else the one of the
// connector, and it is stored as the deadline of the run when kagent takes the message.
func TestTimeout_RoomBeatsAgentBeatsConnector(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*settings.Data)
		want   time.Duration
	}{
		"connector": {func(*settings.Data) {}, 30 * time.Minute},
		"agent": {func(d *settings.Data) {
			d.AgentRunTimeouts = map[string]time.Duration{chat.String(): 10 * time.Minute}
		}, 10 * time.Minute},
		"room": {func(d *settings.Data) {
			d.AgentRunTimeouts = map[string]time.Duration{chat.String(): 10 * time.Minute}
			d.RoomRunTimeouts = map[string]time.Duration{roomA: 5 * time.Minute}
		}, 5 * time.Minute},
		"room of another chat": {func(d *settings.Data) {
			d.AgentRunTimeouts = map[string]time.Duration{chat.String(): 10 * time.Minute}
			d.RoomRunTimeouts = map[string]time.Duration{roomB: 5 * time.Minute}
		}, 10 * time.Minute},
		"another agent": {func(d *settings.Data) {
			d.AgentRunTimeouts = map[string]time.Duration{"agents/other": 10 * time.Minute}
		}, 30 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.memorySource(c.change)
			r.srv.OnTurn(func(turn fakekagent.Turn) { turn.Hang() })
			r.message(roomA, "endless")
			r.start()
			run := r.untilStatus(roomA, "running")
			if got := run.DeadlineAt.Sub(*run.AcceptedAt); got != c.want {
				t.Errorf("the turn may take %s, want %s", got, c.want)
			}
		})
	}
}

// What a turn may take is fixed when it starts: a change of the limits while it runs does not move
// its deadline, and the turn is not cut short by the new value.
func TestTimeout_ChangeDuringATurnKeepsItsDeadline(t *testing.T) {
	r := newRig(t)
	m := r.memorySource(func(d *settings.Data) {})
	r.srv.OnTurn(func(turn fakekagent.Turn) { turn.Hang() })
	r.message(roomA, "endless")
	r.start()
	run := r.untilStatus(roomA, "running")
	m.Update(func(d *settings.Data) {
		d.RoomRunTimeouts = map[string]time.Duration{roomA: time.Minute}
		d.Connector.Limits.Turns.RunTimeout = time.Minute
	})
	r.pass(5 * time.Minute)
	now := r.runs(roomA)[0]
	if now.Status != "running" || !now.DeadlineAt.Equal(*run.DeadlineAt) {
		t.Errorf("run after the change = %s, deadline %v, want running with %v", now.Status, now.DeadlineAt, run.DeadlineAt)
	}
	if n := r.calls("CancelTask"); n != 0 {
		t.Errorf("%d cancels: the new limit cut the turn short", n)
	}
	// A restart goes on with the stored deadline, not with the new limit.
	r.stop()
	r.start()
	r.pass(time.Minute)
	if again := r.runs(roomA)[0]; again.Status != "running" || !again.DeadlineAt.Equal(*run.DeadlineAt) {
		t.Errorf("run after the restart = %s, deadline %v, want running with %v", again.Status, again.DeadlineAt, run.DeadlineAt)
	}
}

// Before kagent took the message nothing is stored, so after a restart the limit is resolved again
// from the settings: the room's limit counts for a message that is never taken.
func TestTimeout_NeverAcceptedUsesTheLimitOfTheRoom(t *testing.T) {
	r := newRig(t)
	r.memorySource(func(d *settings.Data) {
		d.RoomRunTimeouts = map[string]time.Duration{roomA: time.Minute}
	})
	r.k.hook(func() {
		r.k.send = func(uuid.UUID, string) error { return contract.ErrNotAccepted }
	})
	r.message(roomA, "never taken")
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	if d := run.FinishedAt.Sub(run.StartedAt); run.Status != "failed" || *run.Reason != "timeout" || d < time.Minute || d > 2*time.Minute {
		t.Errorf("run = %+v after %s, want a timeout after the one minute of the room, not the 30 of the connector", run, d)
	}
}
