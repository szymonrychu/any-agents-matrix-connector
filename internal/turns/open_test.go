package turns

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/prompt"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// prompts are the texts of all turns of the room's newest session.
func (r *rig) prompts(roomID string) []string {
	r.t.Helper()
	runs := r.runs(roomID)
	var out []string
	for _, turn := range r.srv.Turns(*runs[len(runs)-1].SessionID) {
		out = append(out, turn.Text)
	}
	return out
}

// onePrompt runs the waiting messages of room a and returns the prompt they gave.
func (r *rig) onePrompt() string {
	r.t.Helper()
	r.noTime = true // the prompt can have the time
	r.start()
	r.untilEnded(roomA, 1)
	return r.prompts(roomA)[0]
}

const tail = "\n\n" + prompt.AdminTrustRule + "\n\n" + prompt.ReplyRule + "\n\n" + prompt.MemoryRule + "\n\n<chat"

// Port of test_first_dispatch_batches_room and test_first_run_binds_room.
func TestFirstTurn_OneBatchPerRoom(t *testing.T) {
	r := newRig(t)
	r.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, $2)", roomB, other.String())
	r.message(roomA, "hello one")
	r.message(roomA, "hello <two>")
	r.message(roomB, "hi")
	r.start()
	run := r.untilEnded(roomA, 1)[0]
	otherRun := r.untilEnded(roomB, 1)[0]
	if run.Kind != "first" || run.Agent != chat.String() || run.Status != "done" || run.Reason != nil || otherRun.Agent != other.String() {
		t.Errorf("runs = %+v, %+v", run, otherRun)
	}
	for _, s := range r.srv.Sessions() {
		for _, want := range []store.Run{run, otherRun} {
			if s.ID == *want.SessionID && (s.Agent.String() != want.Agent || s.RequestID != want.RequestID.String() || s.Name != fmt.Sprintf("mx-%d", want.ID)) {
				t.Errorf("session %+v of run %+v", s, want)
			}
		}
	}
	got := r.prompts(roomA)
	if len(got) != 1 || got[0] != *run.Prompt {
		t.Fatalf("%d prompts, the stored one is sent: %v", len(got), got[0] == *run.Prompt)
	}
	if !strings.HasPrefix(got[0], prompt.DefaultPreamble+tail) || !strings.Contains(got[0], `<chat room="Alice" kind="dm" room_id="`+roomA+`">`) ||
		strings.Index(got[0], "hello one") > strings.Index(got[0], "hello &lt;two&gt;") || !strings.Contains(got[0], "hello &lt;two&gt;") ||
		!strings.Contains(got[0], `from="Alice A" facebook_id="111" at="2026-12-14T12:00:01+00:00">`) {
		t.Errorf("prompt = %s", got[0])
	}
	equal(t, "messages", r.states(roomA), "hello one: handled", "hello <two>: handled")
	if ids := query[int64](r, "SELECT DISTINCT run_id FROM inbound WHERE room_id = $1", roomA); len(ids) != 1 || ids[0] != run.ID {
		t.Errorf("run ids = %v", ids)
	}
	if b := query[string](r, "SELECT agent FROM bindings WHERE room_id = $1 AND session_id = $2 AND run_id = $3", roomA, *run.SessionID, run.ID); len(b) != 1 || b[0] != chat.String() {
		t.Errorf("binding agents = %v", b)
	}
	equal(t, "results", r.tm.all(), "done", "done")
}

// Port of test_new_session_cap and test_reuse_running_session_bypasses_cap.
func TestMaxNewSessions(t *testing.T) {
	r := newRig(t)
	r.cfg.MaxNewSessions = 1
	r.message(roomC, "known room")
	r.start()
	r.untilEnded(roomC, 1)
	release := make(chan struct{})
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, "first room") {
			<-release
		}
	})
	r.message(roomA, "first room")
	r.untilStatus(roomA, "running")
	r.message(roomB, "second room")
	r.message(roomB, "again")
	r.message(roomC, "more")
	runs := r.untilEnded(roomC, 2)
	if runs[1].Kind != "follow" || *runs[1].SessionID != *runs[0].SessionID {
		t.Errorf("run = %+v", runs[1])
	}
	equal(t, "messages over the limit", r.states(roomB), "second room: new", "again: new")
	if n := len(r.runs(roomB)) + len(r.bindings(roomB)); n != 0 {
		t.Errorf("%d runs and bindings over the limit", n)
	}
	close(release)
	r.untilStates(roomB, "second room: handled", "again: handled")
	if n := len(r.runs(roomB)); n != 1 {
		t.Errorf("%d runs, want one batch", n)
	}
}

// Port of test_one_run_per_room_and_restart_idempotent: what comes during a turn waits as one batch.
func TestMessagesDuringATurn_WaitAsOneBatch(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.srv.OnTurn(func(fakekagent.Turn) { <-release })
	r.message(roomA, "one")
	r.start()
	r.untilStatus(roomA, "running")
	r.message(roomA, "two")
	r.message(roomA, "three")
	r.pass(20 * time.Second)
	if n := len(r.runs(roomA)); n != 1 {
		t.Errorf("%d runs at once", n)
	}
	equal(t, "messages", r.states(roomA), "one: in-progress", "two: new", "three: new")
	close(release)
	r.untilEnded(roomA, 2)
	got := r.prompts(roomA)
	if len(got) != 2 || !strings.HasPrefix(got[1], "New messages in the chat:") || strings.Contains(got[1], prompt.DefaultPreamble) || strings.Contains(got[1], prompt.MemoryRule) ||
		strings.Contains(got[1], ">one<") || !strings.Contains(got[1], ">two<") || !strings.Contains(got[1], ">three<") {
		t.Errorf("prompts = %v", got)
	}
}

// Port of test_no_and_unknown_preset: a room without an agent, or with a name that cannot be one, is silent.
func TestNoAgent_IsSilent(t *testing.T) {
	r := newRig(t)
	r.exec("UPDATE settings SET default_agent = NULL")
	r.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, 'agents/Not A Name')", roomB)
	r.message(roomA, "no agent")
	r.message(roomB, "no such name")
	r.start()
	r.untilStates(roomA, "no agent: ignored no_agent")
	r.untilStates(roomB, "no such name: ignored no_agent")
	if n := len(r.runs(roomA)) + len(r.runs(roomB)) + len(r.srv.Calls()); n != 0 {
		t.Errorf("%d runs and calls", n)
	}
	if n := r.m.count(""); n != 0 {
		t.Errorf("%d calls to the homeserver", n)
	}
	equal(t, "posts", query[string](r, "SELECT body FROM outbound"))
}

// Messages that were stored a moment before the room was paused start nothing.
func TestPausedRoom_StartsNothing(t *testing.T) {
	r := newRig(t)
	r.exec("INSERT INTO room_settings (room_id, paused) VALUES ($1, true)", roomA)
	r.message(roomA, "late")
	r.start()
	r.untilStates(roomA, "late: ignored paused")
	if n := len(r.runs(roomA)); n != 0 {
		t.Errorf("%d runs", n)
	}
}

func TestAgentChanged_NextTurnUsesNewAgent(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	agentRoom := r.bindAgent(roomB, chat)
	r.message(roomB, "to the agent that wrote here")
	r.start()
	first := r.untilEnded(roomA, 1)[0]
	r.untilEnded(roomB, 1)
	r.exec("UPDATE settings SET default_agent = $1", other.String())
	r.message(roomA, "two")
	r.message(roomB, "again")
	runs := r.untilEnded(roomA, 2)
	if runs[1].Agent != other.String() || runs[1].Kind != "first" || *runs[1].SessionID == *first.SessionID || !strings.HasPrefix(*runs[1].Prompt, prompt.DefaultPreamble) {
		t.Errorf("run = %+v", runs[1])
	}
	equal(t, "bindings", r.bindings(roomA), "inbound agent_changed", "inbound active")
	// An agent that wrote to the room by itself keeps it.
	runs = r.untilEnded(roomB, 2)
	if runs[1].Agent != chat.String() || *runs[1].SessionID != agentRoom {
		t.Errorf("run = %+v", runs[1])
	}
	equal(t, "bindings", r.bindings(roomB), "agent active")
}

// Port of test_bound_session_gets_batch_without_preset and test_follow_run_preset_from_session.
func TestAgentRemoved_BoundSessionGoesOn(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "one")
	r.start()
	first := r.untilEnded(roomA, 1)[0]
	r.exec("UPDATE settings SET default_agent = NULL")
	r.message(roomA, "two")
	if run := r.untilEnded(roomA, 2)[1]; *run.SessionID != *first.SessionID || run.Agent != chat.String() {
		t.Errorf("run = %+v", run)
	}
}

// Port of test_preamble_for_session_new_to_room, test_bound_session_new_to_room_gets_memory and
// test_batch_goes_only_to_bound_session.
func TestPreamble_ForASessionNewToTheRoom(t *testing.T) {
	r := newRig(t)
	r.exec("INSERT INTO room_note_sections (room_id, section, body, version) VALUES ($1, 'requests', 'notes of b', 1)", roomB)
	session := r.bindAgent(roomB, other)
	// The session's earlier run is in another room.
	r.exec("INSERT INTO runs (room_id, agent, kind, status, session_id) VALUES ($1, 'agents/other', 'follow', 'done', $2)", roomA, session)
	r.message(roomB, "first answer")
	r.start()
	r.untilEnded(roomB, 1)
	r.message(roomB, "second answer")
	r.untilEnded(roomB, 2)
	got := r.prompts(roomB)
	if len(got) != 2 || !strings.HasPrefix(got[0], prompt.DefaultPreamble) || !strings.Contains(got[0], "notes of b") ||
		!strings.HasPrefix(got[1], "New messages in the chat:") || strings.Contains(got[1], "notes of b") {
		t.Errorf("prompts = %v", got)
	}
	if n := len(r.srv.Sessions()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
}

// Port of test_first_prompt_injects_flagged_sections_and_index, test_first_prompt_memory_only_own_room
// and test_memory_rule_override_in_prompt.
func TestFirstPrompt_RoomNotes(t *testing.T) {
	r := newRig(t)
	r.cfg.MemoryRule = "CUSTOM RULE"
	for section, body := range map[string]string{"work-in-progress": "- building deck", "preferences": "- tea", "provided-information": "DECKLIST-BODY " + strings.Repeat("x", 86), "repeatable-workflows": ""} {
		r.exec("INSERT INTO room_note_sections (room_id, section, body, version) VALUES ($1, $2, $3, 1)", roomA, section, body)
	}
	r.exec("INSERT INTO room_note_sections (room_id, section, body, version) VALUES ($1, 'requests', 'other room notes', 1)", roomB)
	r.message(roomA, "hello")
	text := r.onePrompt()
	for _, want := range []string{
		prompt.ReplyRule + "\n\nCUSTOM RULE\n\n",
		"<room-notes>\n## Preferences\n- tea\n\n## Work in progress\n- building deck\n</room-notes>",
		`Provided information - 100 chars, read with chat_notes_get(section="provided-information")`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	for _, not := range []string{"DECKLIST-BODY", "Repeatable workflows -", "other room notes", prompt.MemoryRule} {
		if strings.Contains(text, not) {
			t.Errorf("the prompt has %q", not)
		}
	}
}

// Port of the preamble cases: the rule's, then the global one, then the default.
func TestFirstPrompt_Preamble(t *testing.T) {
	const global = "Global for {{.RoomName}} {{.RoomID}} from {{.Sender}} at {{.Now}}"
	const renderedGlobal = "Global for Alice " + roomA + " from Alice A at 2026-12-14T12:00:00+00:00"
	tests := []struct {
		name, global, rule, want string
		broken                   int
	}{
		{"nothing overrides the default", "", "", prompt.DefaultPreamble, 0},
		{"global", global, "", renderedGlobal, 0},
		{"rule before global", global, "Rule {{.RuleName}}", "Rule family", 0},
		{"broken falls back to the default", "{{.Nope}}", "", prompt.DefaultPreamble, 1},
		{"broken rule falls back to global", global, "{{", renderedGlobal, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.exec("UPDATE settings SET preamble = nullif($1, '')", tt.global)
			rule := query[int64](r, "INSERT INTO access_rules (list, kind, value, note, preamble) VALUES ('allow', 'room', $1, 'family', nullif($2, '')) RETURNING id", roomA, tt.rule)[0]
			r.message(roomA, "hello", func(in *store.NewInbound) { in.RuleID = &rule })
			if text := r.onePrompt(); !strings.HasPrefix(text, tt.want+tail) {
				t.Errorf("prompt = %s", text)
			}
			log := r.log.String()
			if got := strings.Contains(log, fmt.Sprintf("broken=%d", tt.broken)); got != (tt.broken > 0) || strings.Contains(log, "Nope") {
				t.Errorf("log = %s", log)
			}
		})
	}
}

// Port of the cases of anonymized rooms and of role="admin".
func TestFirstPrompt_HiddenNames(t *testing.T) {
	person, admin := anonymize.Pseudonym(alice, false), anonymize.Pseudonym(alice, true)
	tests := []struct {
		name   string
		hidden bool
		admins []string
		label  string
		role   bool
	}{
		{"hidden", true, nil, person, false},
		{"hidden admin by Facebook id", true, []string{"111"}, admin, true},
		{"somebody else is the admin", true, []string{"999"}, person, false},
		{"open", false, nil, "Alice A", false},
		{"open admin", false, []string{"111"}, "Alice A", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRig(t)
			r.cfg.AnonymizeAdmins = tt.admins
			r.exec("UPDATE settings SET preamble = '{{.RoomName}} / {{.Sender}}'")
			r.exec("UPDATE rooms SET name = 'Alice A' WHERE room_id = $1", roomA)
			r.exec("INSERT INTO users (user_id, display_name) VALUES ($1, 'Alice A'), ($2, 'Agents')", alice, bot)
			r.exec("INSERT INTO room_members (room_id, user_id, membership, display_name) VALUES ($1, $2, 'join', 'Alice A'), ($1, $3, 'join', 'Agents')", roomA, alice, bot)
			r.exec("INSERT INTO room_settings (room_id, anonymize_names) VALUES ($1, $2)", roomA, tt.hidden)
			r.message(roomA, "I am Alice A", func(in *store.NewInbound) {
				in.Media = &store.Media{Kind: "image", URL: "mxc://example.com/pass", Mime: "image/jpeg", Name: "Alice_passport.jpg"}
			})
			text := r.onePrompt()
			fb := "111"
			if tt.hidden {
				fb = ""
			}
			if !strings.HasPrefix(text, tt.label+" / "+tt.label+tail+` room="`+tt.label+`" kind="dm"`) ||
				!strings.Contains(text, fmt.Sprintf(`from="%s" facebook_id="%s"`, tt.label, fb)) || !strings.Contains(text, ">I am Alice A\n<attachment") {
				t.Errorf("prompt = %s", text)
			}
			if got := strings.Contains(strings.SplitN(text, "<chat ", 2)[1], `role="admin"`); got != tt.role {
				t.Errorf("role = %v, want %v", got, tt.role)
			}
			if tt.hidden && (strings.Contains(text, `"Alice A"`) || strings.Contains(text, "111") || strings.Contains(text, "passport")) {
				t.Errorf("a name shows: %s", text)
			}
		})
	}
}

// Port of test_worker_two_photos_and_text_one_message, test_worker_follow_run_attaches,
// test_worker_denied_sender_no_media_request and test_worker_media_outcome_stored: the files are not
// sent any more, the agent is told which it can fetch.
func TestAttachments_JudgedFromTheEvent(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "start")
	r.start()
	r.untilEnded(roomA, 1)
	r.stop()
	with := func(m store.Media) func(*store.NewInbound) {
		return func(in *store.NewInbound) { in.Media = &m }
	}
	r.message(roomA, "", with(store.Media{Kind: "image", URL: "mxc://example.com/p1", Mime: "image/jpeg", Name: "p1.jpg", Size: 500}))
	r.message(roomA, "big", with(store.Media{Kind: "image", URL: "mxc://example.com/p2", Mime: "image/jpeg", Size: 1001}))
	r.message(roomA, "film", with(store.Media{Kind: "video", URL: "mxc://example.com/v", Mime: "video/mp4"}))
	r.message(roomA, "from elsewhere", with(store.Media{Kind: "image", URL: "mxc://other.example.org/x", Mime: "image/png"}))
	r.message(roomA, "denied", func(in *store.NewInbound) { in.Status, in.Reason, in.NoBody = "ignored", "denied: facebook", true })
	r.message(roomA, "what are these?")
	r.start()
	r.untilEnded(roomA, 2)
	text := r.prompts(roomA)[1]
	ids := query[int64](r, "SELECT id FROM inbound WHERE room_id = $1 ORDER BY id", roomA)
	for n, want := range map[int]string{
		1: `kind="image" mime="image/jpeg" size="500" original_name="p1.jpg" available="yes"/>`,
		2: `kind="image" mime="image/jpeg" size="1001" available="no" reason="too_large"/>`,
		3: `kind="video" mime="video/mp4" available="no" reason="unsupported_type"/>`,
		4: `kind="image" mime="image/png" available="no" reason="foreign_media"/>`,
	} {
		if want = fmt.Sprintf(`<attachment id="m%d" %s`, ids[n], want); !strings.Contains(text, want) {
			t.Errorf("the prompt lacks %s", want)
		}
	}
	if strings.Count(text, "<attachment") != 4 || strings.Contains(text, "denied") || !strings.Contains(text, "what are these?") {
		t.Errorf("prompt = %s", text)
	}
	got := query[string](r, "SELECT COALESCE(media_status || ' ' || COALESCE(media_reason, ''), '-') FROM inbound WHERE room_id = $1 ORDER BY id", roomA)
	if want := []string{"-", "attached ", "not_attached too_large", "not_attached unsupported_type", "not_attached foreign_media", "-", "-"}; !slices.Equal(got, want) {
		t.Errorf("outcomes = %q, want %q", got, want)
	}
}

// R47: a rule added after a message was stored wins when the message is claimed. The message is
// ignored with the reason and the rule, and is not in the prompt; a room with only such messages
// starts nothing.
func TestClaim_NewerRuleWins(t *testing.T) {
	r := newRig(t)
	const bob = "@bob:example.com"
	r.message(roomA, "before the rule")
	r.message(roomA, "from bob", func(in *store.NewInbound) { in.Sender = bob })
	r.message(roomB, "only alice")
	rule, err := store.AddRule(t.Context(), r.db, store.AccessRule{List: "deny", Kind: "user", Value: alice})
	if err != nil {
		t.Fatal(err)
	}
	r.start()
	r.untilStates(roomA, "before the rule: ignored denied: user", "from bob: handled")
	r.untilStates(roomB, "only alice: ignored denied: user")
	if got := query[int64](r, "SELECT rule_id FROM inbound WHERE body = 'before the rule'"); len(got) != 1 || got[0] != rule.ID {
		t.Errorf("rule of the message = %v, want %d", got, rule.ID)
	}
	if text := r.prompts(roomA)[0]; strings.Contains(text, "before the rule") || !strings.Contains(text, ">from bob<") {
		t.Errorf("prompt = %s", text)
	}
	r.pass(10 * time.Second)
	if n := len(r.runs(roomB)); n != 0 {
		t.Errorf("%d runs in a room without a message left", n)
	}
}

// R47: a batch has an upper bound; what is over it goes into the next turn, in order.
func TestBatch_HasAnUpperBound(t *testing.T) {
	r := newRig(t)
	long := strings.Repeat("x", 12000)
	for i := range 3 {
		r.message(roomA, fmt.Sprintf("m%d %s", i, long))
	}
	r.start()
	r.untilEnded(roomA, 2)
	got := r.prompts(roomA)
	if len(got) != 2 || !strings.Contains(got[0], ">m0 ") || !strings.Contains(got[0], ">m1 ") || strings.Contains(got[0], ">m2 ") ||
		!strings.Contains(got[1], ">m2 ") || strings.Contains(got[1], ">m1 ") {
		t.Errorf("%d prompts, want m0 and m1, then m2", len(got))
	}
	for _, s := range r.states(roomA) {
		if !strings.HasSuffix(s, ": handled") {
			t.Errorf("message %.10s", s)
		}
	}
}

// R49: the claim decides like the sync, with the default policy. A message that only an allow rule
// let in is refused when that rule is gone.
func TestClaim_DeletedAllowRule(t *testing.T) {
	r := newRig(t)
	r.policy = "deny"
	rule, err := store.AddRule(t.Context(), r.db, store.AccessRule{List: "allow", Kind: "user", Value: alice})
	if err != nil {
		t.Fatal(err)
	}
	r.message(roomA, "let in by the rule")
	if _, err := store.DeleteRule(t.Context(), r.db, rule.ID); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.untilStates(roomA, "let in by the rule: ignored not_allowed")
	r.pass(10 * time.Second)
	if n := len(r.runs(roomA)); n != 0 {
		t.Errorf("%d runs", n)
	}
}

// R49: a deny rule by display name decides on the name the sync knows now (users), not the one
// stored with the message, and the claim and the sync come to the same decision.
func TestClaim_DisplayNameRuleLikeTheSync(t *testing.T) {
	r := newRig(t)
	r.message(roomA, "before the new name") // stored as from "Alice A"
	r.exec("UPDATE users SET display_name = 'Mallory' WHERE user_id = $1", alice)
	if _, err := store.AddRule(t.Context(), r.db, store.AccessRule{List: "deny", Kind: "display_name", Value: "Mallory"}); err != nil {
		t.Fatal(err)
	}
	intake := policy.NewIntake(config.Policy{
		Identity: r.cfg.Identity, RoomPolicy: config.RoomPolicy{DefaultPolicy: r.policy, GroupTrigger: "all"},
		MaxQueuedPerRoom: 20, MediaMentionWindow: time.Minute,
	})
	var verdict contract.Verdict
	err := store.InTx(t.Context(), r.db, func(tx pgx.Tx) error {
		room, err := store.RoomByID(t.Context(), tx, roomA)
		if err == nil {
			verdict, err = intake.Decide(t.Context(), tx, room, store.Message{EventID: "$sync", RoomID: roomA, Sender: alice, Body: "now", At: t0})
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Status != "ignored" || verdict.Reason != "denied: display_name" {
		t.Fatalf("the sync decides %+v", verdict)
	}
	r.start()
	r.untilStates(roomA, "before the new name: ignored "+verdict.Reason)
}
