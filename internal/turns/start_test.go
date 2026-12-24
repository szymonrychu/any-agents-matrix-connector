package turns

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func TestCrash_EachPoint(t *testing.T) {
	for _, point := range []string{"after-run-open", "after-create-session", "after-session-stored", "after-send-accepted", "after-task-stored", "after-task-done"} {
		t.Run(point, func(t *testing.T) {
			r := newRig(t)
			r.message(roomA, "hello")
			var hit atomic.Bool
			// The engine stops where a killed process would: nothing after the point runs.
			restore := crash.Set(func(name string) {
				if name == point && hit.CompareAndSwap(false, true) {
					r.cancel()
					runtime.Goexit()
				}
			})
			defer restore()
			r.start()
			r.until("the crash", hit.Load)
			r.stop()
			if open := r.runs(roomA); len(open) != 1 || slices.Contains(finals, open[0].Status) {
				t.Fatalf("after the crash the runs are %+v", open)
			}

			r.start()
			runs := r.untilEnded(roomA, 1)
			r.pass(10 * time.Second)
			if runs[0].Status != "done" {
				t.Errorf("run = %+v", runs[0])
			}
			if n, m := len(r.srv.Sessions()), len(r.turns()); n != 1 || m != 1 {
				t.Errorf("%d sessions and %d turns, want 1 and 1", n, m)
			}
			equal(t, "messages", r.states(roomA), "hello: handled")
			equal(t, "bindings", r.bindings(roomA), "inbound active")
			equal(t, "posts", query[string](r, "SELECT kind FROM outbound"))
			r.message(roomA, "again")
			r.untilStates(roomA, "hello: handled", "again: handled")
			if n, m := len(r.srv.Sessions()), len(r.turns()); n != 1 || m != 2 {
				t.Errorf("%d sessions and %d turns, want 1 and 2", n, m)
			}
		})
	}
}

func TestLostAnswerFromSend(t *testing.T) {
	r := newRig(t)
	r.srv.DropNextResponse("SendMessage")
	r.message(roomA, "hello")
	r.start()
	runs := r.untilEnded(roomA, 1)
	ids := r.sentIDs()
	if len(ids) != 2 || ids[0] != ids[1] || ids[0] != runs[0].MessageID.String() {
		t.Errorf("sent message ids %v, want twice %s", ids, runs[0].MessageID)
	}
	if turns := r.turns(); len(turns) != 1 || *runs[0].TaskID != turns[0].ID {
		t.Errorf("%d turns, run %+v", len(turns), runs[0])
	}
	equal(t, "messages", r.states(roomA), "hello: handled")
}

func TestNotAccepted_ResendsSameMessageID(t *testing.T) {
	r := newRig(t)
	r.srv.RefuseNextSend()
	r.message(roomA, "hello")
	r.start()
	runs := r.untilEnded(roomA, 1)
	ids := r.sentIDs()
	if len(ids) != 2 || ids[0] != ids[1] || ids[0] != runs[0].MessageID.String() {
		t.Errorf("sent message ids %v, want twice %s", ids, runs[0].MessageID)
	}
	if n := len(r.turns()); n != 1 {
		t.Errorf("%d turns, want 1", n)
	}
	equal(t, "messages", r.states(roomA), "hello: handled")
}

func TestSend_WaitsInStarting(t *testing.T) {
	r := newRig(t)
	r.srv.HoldNextSend(80 * time.Second)
	r.message(roomA, "hello")
	r.start()
	// The timers: the loop, the typing notice, the limit of the send, and the hold itself.
	r.until("the held send", func() bool { return r.calls("SendMessage") == 1 && r.clk.Timers() >= 4 })
	if !r.m.isTyping(roomA) {
		t.Error("typing is off while the message waits for a worker")
	}
	for range 79 {
		r.clk.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if run := r.runs(roomA)[0]; run.Status != "starting" || run.AcceptedAt != nil {
		t.Errorf("run = %+v", run)
	}
	if n := r.m.count("typing " + roomA + " true"); n < 5 || !r.m.isTyping(roomA) {
		t.Errorf("typing was shown %d times, on = %v", n, r.m.isTyping(roomA))
	}
	equal(t, "receipts before the task", r.m.receipts())
	r.clk.Advance(time.Second)
	if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	equal(t, "messages", r.states(roomA), "hello: handled")
	if n := len(r.sentIDs()); n != 1 {
		t.Errorf("%d sends, want 1", n)
	}
}

func TestForeignTurn_RoomWaits(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	session := *r.untilEnded(roomA, 1)[0].SessionID
	foreign := r.srv.StartForeignTurn(session)
	r.message(roomA, "two")
	r.until("a refused send", func() bool { return len(r.sentIDs()) == 2 })
	r.pass(10 * time.Minute)
	if run := r.runs(roomA)[1]; run.Status != "starting" || run.TaskID != nil {
		t.Errorf("run = %+v", run)
	}
	if got := r.srv.Reverted(); len(got) != 0 {
		t.Errorf("reverted %v while somebody writes there", got)
	}
	foreign.Finish()
	runs := r.untilEnded(roomA, 2)
	turns := r.srv.Turns(session)
	if len(turns) != 3 || *runs[1].TaskID != turns[2].ID || *runs[1].SessionID != session {
		t.Errorf("%d turns, run %+v", len(turns), runs[1])
	}
	equal(t, "messages", r.states(roomA), "one: handled", "two: handled")
	equal(t, "bindings", r.bindings(roomA), "inbound active")
}

// A person on kagent's page may leave a question open there: the room waits, and nothing of it
// reaches the chat.
func TestForeignTurn_QuestionStaysOnThePage(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	session := *r.untilEnded(roomA, 1)[0].SessionID
	foreign := r.srv.StartForeignTurn(session)
	go func() { _, _ = foreign.Ask(contract.Question{Text: "For the page only?"}) }()
	r.until("the question", func() bool { return foreign.State() == contract.TaskInputRequired })
	r.message(roomA, "two")
	r.until("a refused send", func() bool { return len(r.sentIDs()) == 2 })
	r.pass(5 * time.Minute)
	if run := r.runs(roomA)[1]; run.Status != "starting" {
		t.Errorf("run = %+v", run)
	}
	equal(t, "questions", r.posts("question"))
	foreign.Finish()
	r.untilStates(roomA, "one: handled", "two: handled")
}

// Somebody at work in the session shows that it is not locked: the two minutes start again.
func TestForeignTurn_StartsTheLockTimeAgain(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	session := *r.untilEnded(roomA, 1)[0].SessionID
	var free atomic.Bool
	r.k.hook(func() {
		r.k.send = func(uuid.UUID, string) error {
			if free.Load() {
				return nil
			}
			return contract.ErrBusy
		}
	})
	r.message(roomA, "two")
	r.pass(90 * time.Second)
	foreign := r.srv.StartForeignTurn(session)
	r.pass(time.Minute)
	foreign.Finish()
	r.pass(90 * time.Second)
	free.Store(true)
	r.untilStates(roomA, "one: handled", "two: handled")
	if n := len(r.srv.Reverted()) + len(r.srv.Sessions()); n != 1 {
		t.Errorf("%d reverts and sessions, want the one session", n)
	}
}

// lockedSession starts a room with a session that refuses every message and has no task.
func lockedSession(t *testing.T, unlockedBy func(r *rig) bool) (r *rig, session uuid.UUID, since time.Time) {
	r = newRig(t)
	r.message(roomA, "one")
	r.start()
	session = *r.untilEnded(roomA, 1)[0].SessionID
	r.k.hook(func() {
		r.k.send = func(s uuid.UUID, _ string) error {
			if s == session && !unlockedBy(r) {
				return contract.ErrBusy
			}
			return nil
		}
	})
	since = r.clk.Now()
	r.message(roomA, "two")
	return r, session, since
}

func TestLockedSession_IsReplaced(t *testing.T) {
	r, session, since := lockedSession(t, func(*rig) bool { return false })
	r.until("the revert", func() bool { return len(r.srv.Reverted()) > 0 })
	if d := r.clk.Now().Sub(since); d < 2*time.Minute || d > 2*time.Minute+20*time.Second {
		t.Errorf("reverted after %s, want 2 minutes", d)
	}
	runs := r.untilEnded(roomA, 3)
	if d := r.clk.Now().Sub(since); d < 4*time.Minute || d > 4*time.Minute+40*time.Second {
		t.Errorf("replaced after %s, want 4 minutes", d)
	}
	equal(t, "reverted", r.srv.Reverted(), session)
	if runs[1].Status != "failed" || *runs[1].Reason != "session_locked" || runs[2].Status != "done" || *runs[2].SessionID == session || runs[2].Kind != "first" {
		t.Errorf("runs = %+v", runs)
	}
	equal(t, "bindings", r.bindings(roomA), "inbound session_locked", "inbound active")
	equal(t, "messages", r.states(roomA), "one: handled", "two: handled")
	equal(t, "errors", r.posts("error"))
	if n := len(r.turns()); n != 2 {
		t.Errorf("%d turns, want 2", n)
	}
}

func TestLockedSession_RevertHelps(t *testing.T) {
	r, session, _ := lockedSession(t, func(r *rig) bool { return len(r.srv.Reverted()) > 0 })
	runs := r.untilEnded(roomA, 2)
	if runs[1].Status != "done" || *runs[1].SessionID != session || len(r.srv.Turns(session)) != 2 {
		t.Errorf("run = %+v", runs[1])
	}
	equal(t, "bindings", r.bindings(roomA), "inbound active")
}

// Port of test_session_gone_falls_back and test_session_gone_releases_binding.
func TestSessionGone_SameMessagesNewSession(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	first := r.untilEnded(roomA, 1)[0]
	r.stop()
	r.srv.DeleteSession(*first.SessionID)
	r.message(roomA, "two")
	r.message(roomA, "three")
	r.start()
	runs := r.untilEnded(roomA, 3)
	if runs[1].Kind != "follow" || runs[1].Status != "failed" || *runs[1].Reason != "session_gone" || runs[1].TaskID != nil {
		t.Errorf("second run = %+v", runs[1])
	}
	if runs[2].Kind != "first" || runs[2].Status != "done" || *runs[2].SessionID == *first.SessionID {
		t.Errorf("third run = %+v", runs[2])
	}
	turns := r.srv.Turns(*runs[2].SessionID)
	if len(turns) != 1 || len(r.srv.Sessions()) != 2 {
		t.Fatalf("%d turns in the new session, %d sessions", len(turns), len(r.srv.Sessions()))
	}
	text := turns[0].Text
	if !strings.HasPrefix(text, "This conversation is") || !strings.Contains(text, ">two<") || strings.Index(text, ">two<") > strings.Index(text, ">three<") {
		t.Errorf("prompt = %s", text)
	}
	equal(t, "bindings", r.bindings(roomA), "inbound session_gone", "inbound active")
	equal(t, "messages", r.states(roomA), "one: handled", "two: handled", "three: handled")
	equal(t, "errors", r.posts("error"))
}

// Port of test_gone_bound_session_released: without an agent of its own the room turns silent.
func TestSessionGone_NoAgentLeft(t *testing.T) {
	r := newRig(t)
	r.connector(settings.ConnectorPatch{DefaultAgent: store.Put("")})
	gone := r.bindAgent(roomA, other)
	r.srv.DeleteSession(gone)
	r.message(roomA, "nobody")
	r.start()
	r.untilStates(roomA, "nobody: ignored no_agent")
	equal(t, "bindings", r.bindings(roomA), "agent session_gone")
}

// Port of test_orchestrator_unavailable_retries_with_stored_ids.
func TestUnavailable_RetriesWithStoredIDs(t *testing.T) {
	r := newRig(t)
	for range 3 {
		r.srv.DropNextResponse("CreateSession")
	}
	r.message(roomA, "one")
	r.start()
	r.until("the reservation", func() bool { return len(r.bindings(roomA)) == 1 })
	runs := r.untilEnded(roomA, 1)
	if n := len(r.srv.Sessions()); n != 1 || r.calls("CreateSession") != 4 {
		t.Errorf("%d sessions after %d calls", n, r.calls("CreateSession"))
	}
	if n := strings.Count(r.log.String(), "kagent unavailable"); n != 1 {
		t.Errorf("logged %d times within a minute, want once:\n%s", n, r.log)
	}
	for range 2 {
		r.srv.DropNextResponse("SendMessage")
	}
	r.message(roomA, "two")
	r.untilEnded(roomA, 2)
	if n := len(r.srv.Turns(*runs[0].SessionID)); n != 2 {
		t.Errorf("%d turns, want 2", n)
	}
}

// Port of test_no_and_unknown_preset, test_failed_first_run_releases_reservation and
// test_no_receipt_without_handoff: kagent refuses the session.
func TestReleaseReservation_ForgottenRunFreesRoom(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "refused")
	// A reservation of a run that has ended, as a crash of an older release could leave it.
	old := query[int64](r, "INSERT INTO runs (room_id, agent, kind, status) VALUES ($1, 'agents/chat', 'first', 'failed') RETURNING id", roomB)[0]
	r.exec("INSERT INTO bindings (room_id, origin, run_id) VALUES ($1, 'inbound', $2)", roomB, old)
	var refused atomic.Bool
	r.k.hook(func() {
		r.k.create = func(string) error {
			if refused.CompareAndSwap(false, true) {
				return fmt.Errorf("%w: no such agent", contract.ErrRejected)
			}
			return nil
		}
	})
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	if run.Status != "failed" || *run.Reason != "rejected" || run.SessionID != nil {
		t.Errorf("run = %+v", run)
	}
	equal(t, "messages", r.states(roomA), "refused: failed rejected")
	equal(t, "bindings", r.bindings(roomA), "inbound run_failed")
	equal(t, "errors", r.posts("error"), "Sorry, the agent could not answer that message.")
	r.message(roomB, "after a forgotten run")
	r.untilStates(roomB, "after a forgotten run: handled")
	equal(t, "bindings of the forgotten run", r.bindings(roomB), "inbound run_failed", "inbound active")
	if got := r.m.receipts(); len(got) != 1 || !strings.HasPrefix(got[0], roomB) {
		t.Errorf("receipts = %v, want only room b", got)
	}

	r.message(roomA, "again")
	r.untilStates(roomA, "refused: failed rejected", "again: handled")
	equal(t, "bindings", r.bindings(roomA), "inbound run_failed", "inbound active")
}

// The reservation can be gone when the session is there: the session is dropped, the messages are not.
func TestReservationGone_StartsAgain(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "hello")
	restore := crash.Set(func(name string) {
		if name == "after-create-session" && len(r.runs(roomA)) == 1 {
			r.exec("UPDATE bindings SET released_at = now(), release_reason = 'new_conversation' WHERE room_id = $1", roomA)
		}
	})
	defer restore()
	r.start()
	runs := r.untilEnded(roomA, 2)
	if *runs[0].Reason != "no_reservation" || runs[1].Status != "done" {
		t.Errorf("runs = %+v", runs)
	}
	if n := len(r.turns()); n != 1 {
		t.Errorf("%d turns, want 1", n)
	}
}

func TestSend_Rejected(t *testing.T) {
	r := newRig(t)
	r.k.hook(func() { r.k.send = func(uuid.UUID, string) error { return contract.ErrRejected } })
	r.message(roomA, "hello")
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	if run.Status != "failed" || *run.Reason != "rejected" {
		t.Errorf("run = %+v", run)
	}
	equal(t, "errors", r.posts("error"), errorText)
	equal(t, "receipts", r.m.receipts())
}

// kagent took the message but its answer is too large to read: the message is never sent again.
func TestSend_AnswerTooLarge(t *testing.T) {
	tooLarge := func(contract.Task, error) (contract.Task, error) { return contract.Task{}, contract.ErrAnswerTooLarge }
	t.Run("the turn runs", func(t *testing.T) {
		r := newRig(t)
		release := make(chan struct{})
		r.srv.OnTurn(func(fakekagent.Turn) { <-release })
		r.k.hook(func() { r.k.after = tooLarge })
		r.message(roomA, "hello")
		r.start()
		run := r.untilStatus(roomA, "running")
		close(release)
		r.untilStates(roomA, "hello: handled")
		if turns := r.turns(); len(turns) != 1 || *run.TaskID != turns[0].ID || len(r.sentIDs()) != 1 {
			t.Errorf("%d turns, %d sends, run %+v", len(turns), len(r.sentIDs()), run)
		}
	})
	t.Run("the turn has ended", func(t *testing.T) {
		r := newRig(t)
		r.k.hook(func() {
			r.k.after = func(task contract.Task, err error) (contract.Task, error) {
				for _, turn := range r.turns() {
					<-turn.Stopped()
				}
				return tooLarge(task, err)
			}
		})
		r.message(roomA, "hello")
		r.start()
		run := r.untilEnded(roomA, 1)[0]
		if run.Status != "done" || run.TaskID != nil || run.AcceptedAt == nil || len(r.sentIDs()) != 1 || len(r.turns()) != 1 {
			t.Errorf("run = %+v, %d sends", run, len(r.sentIDs()))
		}
		equal(t, "messages", r.states(roomA), "hello: handled")
		equal(t, "receipts", r.m.receipts(), roomA+" $e1")
	})
}

// After a resent message id the client may name the newest task of the session. A task that
// belongs to another turn is never taken for ours.
func TestSend_TaskOfAnotherTurnIsNotOurs(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	first := r.untilEnded(roomA, 1)[0]
	r.k.hook(func() {
		r.k.after = func(task contract.Task, err error) (contract.Task, error) {
			task.ID = *first.TaskID
			return task, err
		}
	})
	r.message(roomA, "two")
	run := r.untilEnded(roomA, 2)[1]
	if run.Status != "done" || run.TaskID != nil {
		t.Errorf("run = %+v", run)
	}
	if n := len(r.turns()); n != 2 {
		t.Errorf("%d turns, want 2", n)
	}
}

// Port of test_receipt_on_sent_once, test_no_receipt_while_queued and
// test_receipt_sent_when_completed_between_ticks_and_nothing_posted.
func TestReceipt_OnceWhenAccepted(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.srv.OnTurn(func(fakekagent.Turn) { <-release })
	r.srv.HoldNextSend(30 * time.Second)
	// The newest by the time of its sender: a message without a time is the oldest.
	r.message(roomA, "newest", func(in *store.NewInbound) { in.At = t0.Add(time.Hour) })
	r.message(roomA, "older")
	r.message(roomA, "no time", func(in *store.NewInbound) { in.At = time.Time{} })
	r.start()
	r.until("the held send", func() bool { return r.calls("SendMessage") == 1 && r.clk.Timers() >= 4 })
	equal(t, "receipts while the message waits", r.m.receipts())
	r.clk.Advance(30 * time.Second)
	r.until("the receipt", func() bool { return r.runs(roomA)[0].ReceiptSent })
	r.pass(time.Minute)
	equal(t, "receipts", r.m.receipts(), roomA+" $e1")
	r.start() // a new process sends none again
	r.pass(10 * time.Second)
	close(release)
	r.untilEnded(roomA, 1)
	equal(t, "receipts", r.m.receipts(), roomA+" $e1")
}

// Port of test_receipt_failure_does_not_fail_run and test_tracker_receipt_failure_logged_once.
func TestReceipt_FailureIsLoggedOnceAndNotRetried(t *testing.T) {
	r := newRig(t)
	r.m.receiptErr = contract.ErrForbidden
	release := make(chan struct{})
	r.srv.OnTurn(func(fakekagent.Turn) { <-release })
	r.message(roomA, "hello")
	r.start()
	r.untilStatus(roomA, "running")
	r.pass(30 * time.Second)
	close(release)
	if run := r.untilEnded(roomA, 1)[0]; run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	if n, m := len(r.m.receipts()), strings.Count(r.log.String(), "receipt failed"); n != 1 || m != 1 {
		t.Errorf("%d tries and %d log lines, want 1 and 1", n, m)
	}
}

// Port of test_typing_refreshed and test_typing_on_after_dispatch.
func TestTyping_RefreshedAndOffAtTheEnd(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.srv.OnTurn(func(fakekagent.Turn) { <-release })
	r.message(roomA, "hello")
	r.start()
	r.untilStatus(roomA, "running")
	before := r.m.count("typing " + roomA + " true")
	r.pass(30 * time.Second)
	if n := r.m.count("typing "+roomA+" true") - before; n < 5 || n > 11 {
		t.Errorf("typing was shown %d times in 30 s, want about 10", n)
	}
	// A failure is logged and ignored.
	r.m.mu.Lock()
	r.m.typingErr = contract.ErrForbidden
	r.m.mu.Unlock()
	r.pass(10 * time.Second)
	r.m.mu.Lock()
	r.m.typingErr = nil
	r.m.mu.Unlock()
	if got := r.runs(roomA)[0].Status; got != "running" {
		t.Errorf("run is %s", got)
	}
	close(release)
	r.untilEnded(roomA, 1)
	r.until("typing off", func() bool { return !r.m.isTyping(roomA) })
	off := r.m.count("typing " + roomA + " true")
	r.pass(10 * time.Second)
	if n := r.m.count("typing " + roomA + " true"); n != off {
		t.Error("typing is shown after the end of the turn")
	}
}

// The room's first session was made by an agent: FillBinding never sees it.
func TestBoundByAgent_GetsTheMessage(t *testing.T) {
	r := newRig(t)
	session := r.bindAgent(roomA, other)
	r.message(roomA, "my answer")
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	if run.Kind != "follow" || *run.SessionID != session || run.Agent != other.String() || run.Status != "done" {
		t.Errorf("run = %+v", run)
	}
	equal(t, "bindings", r.bindings(roomA), "agent active")
	if n := len(r.srv.Sessions()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	var b *store.Binding
	if err := store.InTx(t.Context(), r.db, func(tx pgx.Tx) (err error) {
		b, err = store.ActiveBindingForRoom(t.Context(), tx, roomA)
		return err
	}); err != nil || *b.SessionID != session {
		t.Errorf("binding = %+v, %v", b, err)
	}
}

// R45: a message that kagent never takes ends the run after the run time limit, counted from its
// start. Typing stops, and the place in MATRIX_MAX_NEW_SESSIONS is free for the next room.
func TestStart_NeverAcceptedEndsAtTheLimit(t *testing.T) {
	r := newRig(t)
	r.change(func(v *settings.Values) { v.Limits.Turns.MaxNewSessions, v.Limits.Turns.RunTimeout = 1, time.Minute })
	var refuse atomic.Bool
	refuse.Store(true)
	r.k.hook(func() {
		r.k.send = func(uuid.UUID, string) error {
			if refuse.Load() {
				return contract.ErrNotAccepted
			}
			return nil
		}
	})
	r.message(roomA, "never taken")
	r.message(roomB, "waits for a place")
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	refuse.Store(false)
	if run.Status != "failed" || *run.Reason != "timeout" || run.FinishedAt.Sub(run.StartedAt) < time.Minute {
		t.Errorf("run = %+v", run)
	}
	if r.m.isTyping(roomA) {
		t.Error("typing is still on")
	}
	equal(t, "messages", r.states(roomA), "never taken: failed timeout")
	equal(t, "errors", r.posts("error"), errorText)
	r.untilStates(roomB, "waits for a place: handled")
	if b := r.runs(roomB)[0]; b.StartedAt.Before(*run.FinishedAt) {
		t.Errorf("room b started at %s, before room a ended at %s", b.StartedAt, *run.FinishedAt)
	}
}

// R45: after a crash the resend of an accepted message can get ErrBusy from the very turn it
// started, which no run knows. That task asks on kagent's page. The run waits at most the run time
// from the first sight of the task, then leaves the session to it; a new turn takes the messages,
// once, and nothing is posted.
func TestForeignTask_OwnTaskAfterCrashEndsAtTheLimit(t *testing.T) {
	r := newRig(t)
	r.change(func(v *settings.Values) { v.Limits.Turns.RunTimeout = time.Minute })
	var asked atomic.Bool
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if asked.CompareAndSwap(false, true) {
			_, _ = turn.Ask(lunch)
		}
	})
	r.message(roomA, "hello")
	var hit atomic.Bool
	restore := crash.Set(func(name string) {
		if name == "after-send-accepted" && hit.CompareAndSwap(false, true) {
			r.cancel()
			runtime.Goexit()
		}
	})
	defer restore()
	r.start()
	r.until("the crash", hit.Load)
	r.stop()
	first := *r.runs(roomA)[0].SessionID
	r.k.hook(func() {
		r.k.send = func(session uuid.UUID, _ string) error {
			if session == first {
				return contract.ErrBusy
			}
			return nil
		}
	})
	r.start()
	runs := r.untilEnded(roomA, 2)
	if runs[0].Status != "failed" || *runs[0].Reason != "timeout" || runs[1].Status != "done" || *runs[1].SessionID == first {
		t.Errorf("runs = %+v", runs)
	}
	if d := runs[0].FinishedAt.Sub(runs[0].StartedAt); d > 2*time.Minute {
		t.Errorf("the run waited %s, want about the run time", d)
	}
	equal(t, "messages", r.states(roomA), "hello: handled")
	equal(t, "bindings", r.bindings(roomA), "inbound session_busy", "inbound active")
	equal(t, "posts", query[string](r, "SELECT kind FROM outbound"))
	if n := len(r.turns()); n != 2 {
		t.Errorf("%d turns, want the lost one and the new one", n)
	}
}

// A new session that kagent does not know either ends the run: no loop of new sessions.
func TestSessionGone_NewSessionAlsoGone(t *testing.T) {
	r := newRig(t)
	r.bindAgent(roomA, chat)
	before := len(r.srv.Sessions())
	r.k.hook(func() {
		r.k.send = func(uuid.UUID, string) error { return contract.ErrNotFound }
	})
	r.message(roomA, "hello")
	r.start()
	r.untilEnded(roomA, 2)
	r.pass(30 * time.Second)
	runs := r.runs(roomA)
	if len(runs) != 2 || runs[0].Kind != "follow" || runs[1].Kind != "first" || *runs[1].Reason != "session_gone" {
		t.Errorf("runs = %+v", runs)
	}
	if n := len(r.srv.Sessions()) - before; n != 1 {
		t.Errorf("%d new sessions, want 1", n)
	}
	equal(t, "messages", r.states(roomA), "hello: failed session_gone")
	equal(t, "errors", r.posts("error"), errorText)
	equal(t, "bindings", r.bindings(roomA), "agent session_gone", "inbound session_gone")
}
