package roomops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/cli"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/turns"
)

// runCLI runs the command tree with the settings of a deployment and returns the exit code.
func runCLI(t *testing.T, dbURL string, stdin string, args ...string) (string, int) {
	t.Helper()
	for k, v := range map[string]string{
		"DATABASE_URL": dbURL, "MATRIX_HOMESERVER_URL": "https://matrix.example.com", "MATRIX_USER_ID": bot,
		"MATRIX_ACCESS_TOKEN": "token", "KAGENT_URL": "http://kagent.example.com", "KAGENT_OWNER_ISSUER": "https://sso.example.com/realms/test",
		"KAGENT_OWNER_SUBJECT": "owner", "TOOLS_PUBLIC_URL": "http://connector.example.com:8080",
		"PAGE_PUBLIC_URL": "https://kagent.example.com/matrix/", "PAGE_OIDC_ISSUER": "https://sso.example.com/realms/test",
		"KUBECONFIG": cluster.Kubeconfig(t), "POD_NAMESPACE": cluster.Namespace,
	} {
		t.Setenv(k, v)
	}
	root := cli.Root()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	if err != nil {
		out.WriteString("error: " + err.Error())
	}
	return out.String(), cli.ExitCode(err)
}

// Review focus 5: an unknown event id, and one of another room, change nothing and exit 2.
func TestTakeOver_UnknownMarkerChangesNothing(t *testing.T) {
	d := newDB(t)
	d.msg(roomA, alice, "one", "ignored", "not_allowed")
	d.msg(roomA, alice, "two", "ignored", "not_allowed")
	foreign := d.msg(roomB, bob, "elsewhere", "handled", "")
	url := d.p.Config().ConnString()
	before := d.snapshot()
	for name, marker := range map[string]string{"unknown": "$typo", "other room": foreign} {
		out, code := runCLI(t, url, "", "room", "take-over", "--room", roomA, "--after-event", marker)
		if code != 2 {
			t.Errorf("%s: exit code = %d, want 2; output:\n%s", name, code, out)
		}
		if !strings.Contains(out, "not a message of room") {
			t.Errorf("%s: output does not say why:\n%s", name, out)
		}
		if after := d.snapshot(); after != before {
			t.Errorf("%s: rows changed:\nbefore %s\nafter  %s", name, before, after)
		}
	}
}

// All 25 messages of the gap are answered in turns of the agent: the limit of 20 waiting
// messages drops none.
func TestTakeOver_TwentyFiveMessages(t *testing.T) {
	d := newDB(t)
	ctx := t.Context()
	hs := fakesynapse.New(t)
	hs.AddRoom(roomA, nil, map[string]string{hs.UserID: "Bot", alice: "Alice"})
	fk := fakekagent.New(t)
	ref := contract.AgentRef{Namespace: "kagent", Name: "chat"}
	fk.AddAgent(ref, "chat", true)
	if err := d.sets.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put(ref.String())}); err != nil {
		t.Fatal(err)
	}

	marker := d.msg(roomA, alice, "the last one lab took", "ignored", "not_allowed")
	var gap []string
	for n := range 25 {
		gap = append(gap, d.msg(roomA, alice, fmt.Sprintf("gap %d", n), "ignored", "not_allowed"))
	}
	res, err := roomops.TakeOver(ctx, d.p, d.sets, identity(), roomA, marker)
	if err != nil {
		t.Fatal(err)
	}
	if res.Waiting != 25 {
		t.Errorf("waiting = %d, want 25", res.Waiting)
	}
	if n := scalar[int](t, d.p, "SELECT count(*) FROM inbound WHERE reason = 'queue_full'"); n != 0 {
		t.Errorf("%d messages dropped as queue_full", n)
	}

	kc, err := kagent.New(config.Kagent{URL: fk.URL, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner", SendTimeout: 90 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kc.Close() })
	mx, err := matrix.New(config.Matrix{Identity: config.Identity{UserID: hs.UserID}, HomeserverURL: hs.URL, AccessToken: config.Secret(hs.Token),
		DeviceID: hs.DeviceID, SyncTimeout: time.Second, BackfillMaxEvents: 500})
	if err != nil {
		t.Fatal(err)
	}
	turnValues := testValues()
	turnValues.Limits.InboundMedia = settings.InboundMediaLimits{MaxBytes: 1000, ImageMaxEdge: 2576, ImageMaxPixels: 16000000, AttachMaxBytes: 1000}
	turnValues.Limits.Turns.ReplyChunkChars, turnValues.Limits.Turns.MaxNewSessions, turnValues.Limits.Turns.RunTimeout = 4000, 3, 1800*time.Second
	engine := turns.New(d.p, kc, mx, config.Identity{UserID: hs.UserID, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)},
		d.open(turnValues), contract.NewWake(), contract.NewWake(), noTurnMetrics{})
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- engine.Run(runCtx) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("engine: %v", err)
		}
	}()

	deadline := time.Now().Add(90 * time.Second)
	for scalar[int](t, d.p, "SELECT count(*) FROM inbound WHERE status = 'handled'") != 25 {
		if time.Now().After(deadline) {
			t.Fatal("the 25 messages were not answered")
		}
		time.Sleep(50 * time.Millisecond)
	}
	var prompts strings.Builder
	for _, s := range fk.Sessions() {
		for _, tn := range fk.Turns(s.ID) {
			prompts.WriteString(tn.Text)
		}
	}
	for n := range gap {
		if !strings.Contains(prompts.String(), fmt.Sprintf("gap %d<", n)) {
			t.Errorf("gap %d is in no turn", n)
		}
	}
	if strings.Contains(prompts.String(), "the last one lab took") {
		t.Error("the marker itself was answered")
	}
}

type noTurnMetrics struct{}

func (noTurnMetrics) Turn(string, time.Duration) {}

// Pausing keeps the text of the waiting messages; a message whose text a command withholds has
// no raw event either (the take-over judges again under a new deny rule).
func TestPause_WithheldBodiesHaveNoRaw(t *testing.T) {
	d := newDB(t)
	ctx := t.Context()
	marker := d.msg(roomA, alice, "marker", "handled", "")
	waiting := []string{d.msg(roomA, alice, "waiting one", "new", ""), d.msg(roomA, bob, "waiting two", "new", "")}
	res, err := roomops.Pause(ctx, d.p, d.sets, roomA)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Ignored) != 2 {
		t.Errorf("paused %d messages, want 2", len(res.Ignored))
	}
	for _, e := range waiting {
		var status, reason string
		var body *string
		var hasRaw bool
		if err := d.p.QueryRow(ctx, "SELECT status, reason, body, raw IS NOT NULL FROM inbound WHERE event_id = $1", e).Scan(&status, &reason, &body, &hasRaw); err != nil {
			t.Fatal(err)
		}
		if status != "ignored" || reason != "paused" || body == nil || !hasRaw {
			t.Errorf("%s = %s %s body %v raw %v, want ignored paused with body and raw", e, status, reason, body, hasRaw)
		}
	}
	if !d.room(roomA).Paused {
		t.Error("room not paused")
	}

	if _, err := d.sets.AddRule(ctx, store.AccessRule{List: "deny", Kind: "user", Value: bob}); err != nil {
		t.Fatal(err)
	}
	if _, err := roomops.TakeOver(ctx, d.p, d.sets, identity(), roomA, marker); err != nil {
		t.Fatal(err)
	}
	var reason string
	var body *string
	var hasRaw bool
	if err := d.p.QueryRow(ctx, "SELECT reason, body, raw IS NOT NULL FROM inbound WHERE event_id = $1", waiting[1]).Scan(&reason, &body, &hasRaw); err != nil {
		t.Fatal(err)
	}
	if reason != "denied: user" || body != nil || hasRaw {
		t.Errorf("denied row = %s body %v raw %v, want both withheld", reason, body, hasRaw)
	}
	if st := scalar[string](t, d.p, "SELECT status FROM inbound WHERE event_id = $1", waiting[0]); st != "new" {
		t.Errorf("allowed row = %s, want new", st)
	}
	if n := scalar[int](t, d.p, "SELECT count(*) FROM inbound WHERE body IS NULL AND raw IS NOT NULL"); n != 0 {
		t.Errorf("%d rows keep raw without body", n)
	}
}

// A row whose text the take-over withholds loses the address of its file as well, as when the
// row is stored under a deny rule.
func TestTakeOver_WithheldRowLosesMedia(t *testing.T) {
	d := newDB(t)
	ctx := t.Context()
	marker := d.msg(roomA, alice, "marker", "handled", "")
	e := d.msg(roomA, bob, "photo", "ignored", "paused")
	d.exec(`UPDATE inbound SET media_kind = 'image', media_url = 'mxc://example.com/abc', media_mime = 'image/png', media_size = 5,
		media_name = 'a.png', media_w = 2, media_h = 3 WHERE event_id = $1`, e)
	if _, err := d.sets.AddRule(ctx, store.AccessRule{List: "deny", Kind: "user", Value: bob}); err != nil {
		t.Fatal(err)
	}
	if _, err := roomops.TakeOver(ctx, d.p, d.sets, identity(), roomA, marker); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, d.p, `SELECT count(*) FROM inbound WHERE event_id = $1 AND body IS NULL AND raw IS NULL AND media_kind IS NULL
		AND media_url IS NULL AND media_mime IS NULL AND media_size IS NULL AND media_name IS NULL AND media_w IS NULL AND media_h IS NULL`, e); n != 1 {
		t.Error("the withheld row keeps a media column")
	}
}

// --wait has a bound of its own: a question nobody answers keeps its run open up to 24 hours.
func TestPause_WaitIsBounded(t *testing.T) {
	d := newDB(t)
	d.exec("INSERT INTO runs (room_id, agent, kind, status) VALUES ($1, 'kagent/chat', 'first', 'waiting')", roomA)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := roomops.WaitIdle(ctx, d.p, roomA, 20*time.Millisecond)
	var open *roomops.StillOpenError
	if !errors.As(err, &open) || open.Run.Status != "waiting" {
		t.Fatalf("err = %v, want the open run", err)
	}
	d.exec("UPDATE runs SET status = 'done', finished_at = now()")
	if err := roomops.WaitIdle(t.Context(), d.p, roomA, 20*time.Millisecond); err != nil {
		t.Errorf("err = %v after the run ended", err)
	}
}

// R40: a row of an agent post that is still pending is posted after the pause, so --wait also waits
// for it and names the rows left when the bound is hit.
func TestPause_WaitCoversPendingAgentPosts(t *testing.T) {
	d := newDB(t)
	d.exec("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ($1, 'agent', 'x', 'kmc-t1', 'pending')", roomA)
	d.exec("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ($1, 'notice', 'x', 'kmc-t2', 'pending')", roomA)
	d.exec("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ($1, 'agent', 'x', 'kmc-t3', 'pending')", roomB)
	id := scalar[int64](t, d.p, "SELECT id FROM outbound WHERE txn_id = 'kmc-t1'")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := roomops.WaitIdle(ctx, d.p, roomA, 20*time.Millisecond)
	var left *roomops.PendingPostsError
	if !errors.As(err, &left) || len(left.IDs) != 1 || left.IDs[0] != id {
		t.Fatalf("err = %v, want the one pending agent row %d (not the notice, not the other room)", err, id)
	}
	d.exec("UPDATE outbound SET status = 'sent' WHERE id = $1", id)
	if err := roomops.WaitIdle(t.Context(), d.p, roomA, 20*time.Millisecond); err != nil {
		t.Errorf("err = %v after the row was sent", err)
	}
}

// The command line of pause: the time and id of each message nobody will answer, the text only
// with --show-text.
func TestPause_PrintsUnanswered(t *testing.T) {
	d := newDB(t)
	e := d.msg(roomA, alice, "please answer", "new", "")
	out, code := runCLI(t, d.p.Config().ConnString(), "", "room", "pause", "--room", roomA)
	if code != 0 || !strings.Contains(out, e) || strings.Contains(out, "please answer") {
		t.Errorf("pause = %d:\n%s", code, out)
	}
	e = d.msg(roomB, bob, "answer me too", "new", "")
	out, code = runCLI(t, d.p.Config().ConnString(), "", "room", "pause", "--room", roomB, "--show-text")
	if code != 0 || !strings.Contains(out, e) || !strings.Contains(out, "answer me too") {
		t.Errorf("pause --show-text = %d:\n%s", code, out)
	}
}

// import and export carry the settings and the notes of a room; the agent comes from --agent.
func TestTransfer_RoundTrip(t *testing.T) {
	d := newDB(t)
	in := `{"settings": {"trigger": "all", "agent_aliases": ["assistant", "bot"], "anonymize_names": true, "agents_may_initiate": true, "agents_may_send_files": false},
		"notes": [{"section": "preferences", "body": "plain text", "version": 3}, {"section": "requests", "body": "none", "version": 1}]}`
	url := d.p.Config().ConnString()
	if out, code := runCLI(t, url, in, "room", "import", "--room", roomA, "--agent", "kagent/chat"); code != 0 {
		t.Fatalf("import = %d: %s", code, out)
	}
	if got := d.room(roomA).Agent; got == nil || *got != "kagent/chat" {
		t.Errorf("agent = %v", got)
	}
	out, code := runCLI(t, url, "", "room", "export", "--room", roomA)
	if code != 0 || compact(t, out) != compact(t, in) {
		t.Errorf("export = %d:\n%s\nwant %s", code, out, in)
	}
	for name, bad := range map[string]string{
		"section": `{"settings": {"agent_aliases": []}, "notes": [{"section": "diary", "body": "x", "version": 1}]}`,
		"trigger": `{"settings": {"trigger": "always", "agent_aliases": []}, "notes": []}`,
		"field":   `{"settings": {"agent_aliases": [], "preset": 1}, "notes": []}`,
		"json":    `{"settings": `,
		"two":     `{"settings": {"agent_aliases": []}, "notes": []} {}`,
	} {
		before := d.roomState()
		if out, code := runCLI(t, url, bad, "room", "import", "--room", roomA, "--agent", "kagent/chat"); code != 2 {
			t.Errorf("import of a bad %s = %d, want 2: %s", name, code, out)
		}
		after := d.roomState()
		if before != after {
			t.Errorf("a bad %s changed the room", name)
		}
	}
	if out, code := runCLI(t, url, in, "room", "import", "--room", roomA, "--agent", "not an agent"); code != 2 {
		t.Errorf("import with a bad agent = %d: %s", code, out)
	}
}

func compact(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// room list names each room with its agent, the pause and the active session.
func TestList(t *testing.T) {
	d := newDB(t)
	if err := d.sets.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Agent: store.Put("kagent/chat"), Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	out, code := runCLI(t, d.p.Config().ConnString(), "", "room", "list")
	if code != 0 {
		t.Fatalf("list = %d: %s", code, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], roomA) || !strings.Contains(lines[1], "kagent/chat") || !strings.Contains(lines[1], "paused") ||
		!strings.Contains(lines[2], roomB) || strings.Contains(lines[2], "paused") {
		t.Errorf("list:\n%s", out)
	}
}

// The inviter's claim about a room's name is not part of the list the owner reads in a terminal.
func TestRoomList_NeverShowsTheInvitersName(t *testing.T) {
	d := newDB(t)
	d.exec("INSERT INTO rooms (room_id, membership) VALUES ('!inv:example.com', 'invite')")
	d.exec("INSERT INTO room_invites (room_id, name) VALUES ('!inv:example.com', 'Claimed name')")
	out, code := runCLI(t, d.p.Config().ConnString(), "", "room", "list")
	if code != 0 || !strings.Contains(out, "!inv:example.com") || strings.Contains(out, "Claimed name") {
		t.Errorf("code %d, output %q", code, out)
	}
}

// An agent that is not namespace/name is refused with a clear error and nothing is stored: a
// store that keeps agents as references would otherwise keep a placeholder.
func TestImport_AnAgentThatIsNotNamespaceSlashNameIsRefused(t *testing.T) {
	d := newDB(t)
	before := d.roomState()
	for _, agent := range []string{"nonsense", "ns/", "/name", "a/b/c", ""} {
		err := roomops.Import(t.Context(), d.p, d.sets, roomA, agent, roomops.Transfer{})
		if err == nil || !strings.Contains(err.Error(), "namespace/name") {
			t.Errorf("agent %q: error = %v, want one that says namespace/name", agent, err)
		}
	}
	if d.roomState() != before {
		t.Error("a refused import changed something")
	}
}
