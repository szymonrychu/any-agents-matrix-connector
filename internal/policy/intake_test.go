package policy_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot    = "@assistant:example.com"
	selfFB = "@facebook_999:example.com"
	bridge = "@facebookbot:example.com"
	alice  = "@facebook_1:example.com"
	bob    = "@facebook_2:example.com"
	dm     = "!dm:example.com"
	group  = "!group:example.com"
)

var t0 = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

func identity() config.Identity {
	return config.Identity{
		UserID: bot, SelfIdentities: []string{selfFB}, BridgeBots: []string{bridge},
		PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`),
	}
}

type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	cfg    *settings.Tables
	intake *policy.Intake
	events int
}

// newWorld makes a world; mod changes the connector values (the default policy, the limits).
func newWorld(t *testing.T, mod ...func(*settings.Values)) *world {
	t.Helper()
	v := settings.DefaultValues()
	for _, f := range mod {
		f(&v)
	}
	pool := storetest.New(t)
	return &world{t: t, pool: pool, cfg: settingstest.Tables(t, pool, v), intake: policy.NewIntake(identity())}
}

// snap is the snapshot of the configuration now; each decision of a test takes its own.
func (w *world) snap() *settings.Snapshot {
	w.t.Helper()
	s, err := w.cfg.Current(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(w.t.Context(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

// addRoom stores a joined room and its joined members (id and display name pairs), and returns it.
func (w *world) addRoom(id, kind string, people ...string) store.Room {
	w.t.Helper()
	w.exec("INSERT INTO rooms (room_id, kind, membership, member_count) VALUES ($1, $2, 'join', $3)", id, kind, len(people)/2)
	for n := 0; n < len(people); n += 2 {
		w.addMember(id, people[n], people[n+1], "join")
	}
	return w.room(id)
}

func (w *world) addMember(room, user, name, membership string) {
	w.t.Helper()
	w.exec("INSERT INTO users (user_id, display_name) VALUES ($1, $2) ON CONFLICT (user_id) DO UPDATE SET display_name = $2", user, name)
	w.exec("INSERT INTO room_members (room_id, user_id, membership, display_name) VALUES ($1, $2, $3, $4)", room, user, membership, name)
}

func (w *world) room(id string) store.Room {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), "SELECT * FROM rooms WHERE room_id = $1", id)
	if err != nil {
		w.t.Fatal(err)
	}
	r, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[store.Room])
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func (w *world) rule(list, kind, value string) int64 {
	w.t.Helper()
	r, err := policy.ValidateRule(list, kind, value)
	if err != nil {
		w.t.Fatal(err)
	}
	added, err := w.cfg.AddRule(w.t.Context(), store.AccessRule{List: r.List, Kind: r.Kind, Value: r.Value})
	if err != nil {
		w.t.Fatal(err)
	}
	return added.ID
}

func (w *world) settings(room string, p store.RoomSettingsPatch) {
	w.t.Helper()
	if err := w.cfg.PatchRoom(w.t.Context(), room, p, nil); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) aliases(room string, aliases ...string) {
	w.settings(room, store.RoomSettingsPatch{AgentAliases: store.Put(aliases)})
}

// receive does what the sync loop does with a message: decide it and store the row with the verdict.
func (w *world) receive(room store.Room, from, body string, at time.Time, mod ...func(*store.Message)) contract.Verdict {
	w.t.Helper()
	w.events++
	m := store.Message{EventID: fmt.Sprintf("$e%d", w.events), RoomID: room.RoomID, Sender: from, Body: body, At: at}
	for _, f := range mod {
		f(&m)
	}
	var v contract.Verdict
	err := store.InTx(w.t.Context(), w.pool, func(tx pgx.Tx) (err error) {
		if v, err = w.intake.Decide(w.t.Context(), tx, w.snap(), room, m); err != nil {
			return err
		}
		var kind, url *string
		if m.Media != nil {
			kind, url = &m.Media.Kind, &m.Media.URL
		}
		_, err = tx.Exec(w.t.Context(), `
			INSERT INTO inbound (event_id, room_id, sender, body, mentioned, origin_ts, status, reason, rule_id, media_kind, media_url)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			m.EventID, m.RoomID, m.Sender, m.Body, v.Mentioned, m.At, v.Status, nilIfEmpty(v.Reason), v.RuleID, kind, url)
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func photo(id string) func(*store.Message) {
	return func(m *store.Message) { m.Media = &store.Media{Kind: "image", URL: "mxc://example.com/" + id} }
}

func mentions(ids ...string) func(*store.Message) {
	return func(m *store.Message) { m.MentionIDs = ids }
}

// statuses lists status and reason of the stored rows as "status/reason", in the order received.
func (w *world) statuses() []string {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), "SELECT status || '/' || COALESCE(reason, '') FROM inbound ORDER BY id")
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

func equal(t *testing.T, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func sameVerdict(t *testing.T, got contract.Verdict, status, reason string) {
	t.Helper()
	if got.Status != status || got.Reason != reason {
		t.Errorf("verdict %s/%s, want %s/%s", got.Status, got.Reason, status, reason)
	}
}

func TestIntake_DefaultDenyThenAllow(t *testing.T) {
	w := newWorld(t)
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	sameVerdict(t, w.receive(dmRoom, alice, "hello", t0), "ignored", "not_allowed")
	id := w.rule("allow", "room", dm)
	v := w.receive(dmRoom, alice, "hello agent", t0)
	sameVerdict(t, v, "new", "")
	if v.RuleID == nil || *v.RuleID != id {
		t.Errorf("the verdict names the rule that decided: %v", v.RuleID)
	}
}

func TestIntake_DeniedSendersAreIgnoredWithTheDecidingRule(t *testing.T) {
	w := newWorld(t)
	dmRoom := w.addRoom(dm, "dm", alice, "Alice", bob, "Bob", "@facebook_3:example.com", "Mallory")
	w.rule("allow", "room", dm)
	byFacebook := w.rule("deny", "facebook", "1")
	byName := w.rule("deny", "display_name", "mallory")
	v := w.receive(dmRoom, alice, "secret", t0)
	sameVerdict(t, v, "ignored", "denied: facebook")
	if v.RuleID == nil || *v.RuleID != byFacebook {
		t.Errorf("rule %v", v.RuleID)
	}
	v = w.receive(dmRoom, "@facebook_3:example.com", "secret", t0)
	sameVerdict(t, v, "ignored", "denied: display_name")
	if v.RuleID == nil || *v.RuleID != byName {
		t.Errorf("rule %v", v.RuleID)
	}
	sameVerdict(t, w.receive(dmRoom, bob, "hi", t0), "new", "")
}

func TestIntake_ForeignGhostCannotUseFacebookRule(t *testing.T) {
	w := newWorld(t)
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	w.addMember(dm, "@facebook_1:evil.example", "Alice", "join")
	w.rule("allow", "facebook", "1")
	sameVerdict(t, w.receive(dmRoom, "@facebook_1:evil.example", "from another server", t0), "ignored", "not_allowed")
	sameVerdict(t, w.receive(dmRoom, alice, "from the bridge", t0), "new", "")
}

func TestIntake_EncryptedAndInfrastructureRefused(t *testing.T) {
	w := newWorld(t)
	w.rule("allow", "user", alice)
	w.exec("INSERT INTO rooms (room_id, kind, membership, encrypted) VALUES ('!enc:example.com', 'dm', 'join', true)")
	w.exec("INSERT INTO rooms (room_id, kind, membership) VALUES ('!infra:example.com', 'infrastructure', 'join')")
	sameVerdict(t, w.receive(w.room("!enc:example.com"), alice, "x", t0), "ignored", "room_encrypted")
	sameVerdict(t, w.receive(w.room("!infra:example.com"), alice, "x", t0), "ignored", "room_infrastructure")
}

func TestIntake_QueueCap(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.Limits.Turns.MaxQueuedPerRoom = 2 })
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	w.rule("allow", "room", dm)
	for range 3 {
		w.receive(dmRoom, alice, "m", t0)
	}
	equal(t, w.statuses(), []string{"new/", "new/", "ignored/queue_full"})
}

func TestIntake_GroupMentionTrigger(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice", bob, "Bob", selfFB, "Assistant Bot", bot, "assistant")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant bot")
	sameVerdict(t, w.receive(g, alice, "hello everyone", t0), "ignored", "not_mentioned")
	v := w.receive(g, alice, "hey assistant bot, a question", t0)
	sameVerdict(t, v, "new", "")
	if !v.Mentioned {
		t.Error("an alias is a mention")
	}
	v = w.receive(g, bob, "ping", t0, mentions(selfFB))
	sameVerdict(t, v, "new", "")
	if !v.Mentioned {
		t.Error("m.mentions is a mention")
	}
	w.settings(group, store.RoomSettingsPatch{Trigger: store.Put("all")})
	v = w.receive(g, bob, "no mention now", t0)
	sameVerdict(t, v, "new", "")
	if v.Mentioned {
		t.Error("nothing mentions the bot here")
	}
}

func TestIntake_OwnerTagDoesNotWakeMentionRoom(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice", selfFB, "Alice Example", bot, "assistant")
	w.rule("allow", "room", group)
	v := w.receive(g, alice, "@Alice Example", t0, func(m *store.Message) {
		m.FormattedBody = `<a href="https://matrix.to/#/@owner-puppet:example.com">Alice Example</a>`
	})
	sameVerdict(t, v, "ignored", "not_mentioned")
	if v.Mentioned {
		t.Error("an owner tag is no mention")
	}
}

func TestIntake_PausedRoomKeepsText(t *testing.T) {
	w := newWorld(t)
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	w.rule("allow", "room", dm)
	w.settings(dm, store.RoomSettingsPatch{Paused: store.Put(true)})
	v := w.receive(dmRoom, alice, "are you there", t0)
	sameVerdict(t, v, "ignored", "paused")
	if !policy.StoresBody(v.Reason) {
		t.Error("a message in a paused room keeps its body and raw event")
	}
	if v.RuleID == nil {
		t.Error("the rule that let the sender in is kept")
	}
	// A paused room does not make a denied sender's text worth keeping.
	w.rule("deny", "user", alice)
	v = w.receive(dmRoom, alice, "secret", t0)
	sameVerdict(t, v, "ignored", "denied: user")
	if policy.StoresBody(v.Reason) {
		t.Error("a denied sender keeps no body")
	}
	w.settings(dm, store.RoomSettingsPatch{Paused: store.Put(false)})
	sameVerdict(t, w.receive(dmRoom, bob, "x", t0), "new", "")
}

func TestStoresBody(t *testing.T) {
	for reason, want := range map[string]bool{
		"": true, "not_allowed": true, "paused": true, "not_mentioned": true, "queue_full": true,
		"denied: user": false, "denied: facebook": false, "room_encrypted": false, "room_infrastructure": false,
		"unsupported_content": false, "policy_error": false, "anything new": false,
	} {
		if got := policy.StoresBody(reason); got != want {
			t.Errorf("%q: %v", reason, got)
		}
	}
}

func TestIntake_MediaBeforeMentionJoinsIt(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice", bob, "Bob")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant")
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	w.receive(g, alice, "", ms(-130_000), photo("old"))
	w.receive(g, alice, "", ms(-100_000), photo("a"))
	w.receive(g, bob, "", ms(-90_000), photo("bob"))
	w.receive(g, alice, "", ms(-30_000), photo("b"))
	sameVerdict(t, w.receive(g, alice, "assistant look at these", t0), "new", "")
	equal(t, w.statuses(), []string{"ignored/not_mentioned", "new/", "ignored/not_mentioned", "new/", "new/"})
}

func TestIntake_MediaBeforeMentionRespectsQueueCap(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.Limits.Turns.MaxQueuedPerRoom = 2 })
	g := w.addRoom(group, "group", alice, "Alice")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant")
	for n := range 3 {
		w.receive(g, alice, "", t0.Add(-30*time.Second+time.Duration(n)*time.Millisecond), photo(fmt.Sprint("p", n)))
	}
	w.receive(g, alice, "assistant look", t0)
	equal(t, w.statuses(), []string{"ignored/not_mentioned", "ignored/not_mentioned", "new/", "new/"})
}

func TestIntake_MediaAfterMentionIsAccepted(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice", bob, "Bob")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant")
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	w.receive(g, alice, "assistant what is this", t0)
	w.receive(g, alice, "", ms(60_000), photo("soon"))
	w.receive(g, bob, "", ms(61_000), photo("bob"))
	w.receive(g, alice, "", ms(130_000), photo("late"))
	w.receive(g, alice, "unrelated chatter", ms(62_000))
	equal(t, w.statuses(), []string{"new/", "new/", "ignored/not_mentioned", "ignored/not_mentioned", "ignored/not_mentioned"})
}

func TestIntake_MediaAfterDeniedMentionIsIgnored(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice", bob, "Bob")
	w.rule("allow", "room", group)
	w.rule("deny", "facebook", "2")
	w.aliases(group, "assistant")
	w.receive(g, bob, "assistant look", t0)
	w.receive(g, bob, "", t0.Add(10*time.Second), photo("b1"))
	equal(t, w.statuses(), []string{"ignored/denied: facebook", "ignored/denied: facebook"})
}

func TestIntake_MediaAfterQueueFullMentionIsIgnored(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.Limits.Turns.MaxQueuedPerRoom = 1 })
	g := w.addRoom(group, "group", alice, "Alice", bob, "Bob")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant")
	w.receive(g, bob, "assistant first", t0.Add(-time.Second))
	w.receive(g, alice, "assistant look", t0)
	w.receive(g, alice, "", t0.Add(10*time.Second), photo("a1"))
	equal(t, w.statuses(), []string{"new/", "ignored/queue_full", "ignored/not_mentioned"})
}

func TestIntake_MediaInDMNeedsNoWindow(t *testing.T) {
	w := newWorld(t)
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	w.rule("allow", "room", dm)
	sameVerdict(t, w.receive(dmRoom, alice, "", t0, photo("p")), "new", "")
}

func TestIntake_ErrorNeverLetsAnyoneIn(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.DefaultPolicy = "allow" })
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := store.InTx(t.Context(), w.pool, func(tx pgx.Tx) error {
		v, err := w.intake.Decide(ctx, tx, w.snap(), dmRoom, store.Message{EventID: "$x", RoomID: dm, Sender: alice, Body: "hi"})
		if err == nil {
			t.Error("the error is returned")
		}
		sameVerdict(t, v, "ignored", policy.ReasonError)
		return errors.New("rollback")
	})
	if err == nil {
		t.Fatal("rolled back")
	}
}

func TestIntake_UnknownDefaultPolicyDenies(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.DefaultPolicy = "" })
	dmRoom := w.addRoom(dm, "dm", alice, "Alice")
	sameVerdict(t, w.receive(dmRoom, alice, "hi", t0), "ignored", "not_allowed")
}

func TestIntake_MayJoin(t *testing.T) {
	w := newWorld(t)
	invited := func(id string) store.Room {
		w.exec("INSERT INTO rooms (room_id, membership, kind, alias) VALUES ($1, 'invite', 'dm', $2)", id, "#"+id[1:])
		return w.room(id)
	}
	may := func(r store.Room) bool {
		ok, err := w.intake.MayJoin(t.Context(), w.pool, w.snap(), r)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	unapproved, approved, other, denied := invited("!u:example.com"), invited("!a:example.com"), invited("!o:example.com"), invited("!d:example.com")
	if may(unapproved) {
		t.Error("an invite without a rule stays pending")
	}
	w.rule("allow", "room", "!a:example.com")
	w.rule("allow", "user", bridge)
	w.rule("allow", "alias", "#o:example.com")
	w.rule("allow", "room", "!d:example.com")
	w.rule("deny", "room", "!d:example.com")
	if !may(approved) {
		t.Error("an allow rule for the room id joins it")
	}
	if may(other) {
		t.Error("an allow rule of another kind does not join")
	}
	if may(denied) {
		t.Error("a deny rule beats the allow rule")
	}
	w.rule("deny", "alias", "#a:example.com")
	if may(approved) {
		t.Error("a deny rule for the alias beats the allow rule")
	}
}

func maySend(t *testing.T, w *world, room string) string {
	t.Helper()
	reason, err := w.intake.AgentMaySend(t.Context(), w.pool, w.snap(), room)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

func TestIntake_IsSendPolicy(t *testing.T) {
	var _ contract.SendPolicy = (*policy.Intake)(nil)
	var _ contract.Intake = (*policy.Intake)(nil)
	w := newWorld(t) // the default policy of the config is deny
	w.addRoom(dm, "dm", alice, "Alice", bot, "assistant")
	var sp contract.SendPolicy = w.intake
	reason, err := sp.AgentMaySend(t.Context(), w.pool, w.snap(), dm)
	if err != nil || reason != "not_allowed" {
		t.Errorf("default deny: %q, %v", reason, err)
	}
}

func TestAgentMaySend_DenyBeatsAllow(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", alice, "Alice")
	w.rule("allow", "room", dm)
	equal(t, maySend(t, w, dm), "")
	w.rule("deny", "room", dm)
	equal(t, maySend(t, w, dm), "denied: room")
}

func TestAgentMaySend_RoomRefusals(t *testing.T) {
	w := newWorld(t)
	w.exec("INSERT INTO rooms (room_id, kind, membership, encrypted) VALUES ('!enc:example.com', 'dm', 'join', true)")
	w.exec("INSERT INTO rooms (room_id, kind, membership) VALUES ('!infra:example.com', 'infrastructure', 'join')")
	w.rule("allow", "room", "!enc:example.com")
	w.rule("allow", "room", "!infra:example.com")
	equal(t, maySend(t, w, "!enc:example.com"), "room_encrypted")
	equal(t, maySend(t, w, "!infra:example.com"), "room_infrastructure")
	equal(t, maySend(t, w, "!nowhere:example.com"), "room_not_allowed")
}

func TestAgentMaySend_MembersCount(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", alice, "Alice", bob, "Bob")
	equal(t, maySend(t, w, group), "not_allowed")
	w.rule("allow", "facebook", "1")
	equal(t, maySend(t, w, group), "")
	w.rule("deny", "display_name", "bob")
	equal(t, maySend(t, w, group), "denied: display_name")
}

func TestAgentMaySend_OnlyCurrentPeopleCount(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", alice, "Alice", bot, "Agents", selfFB, "Me", bridge, "Bridge")
	w.addMember(group, bob, "Bob", "leave")
	w.addMember(group, "@facebook_4:example.com", "Dan", "invite")
	w.rule("allow", "facebook", "1")
	for _, noise := range []string{bob, selfFB, bridge, bot, "@facebook_4:example.com"} {
		w.rule("deny", "user", noise)
	}
	w.rule("deny", "facebook", "4")
	equal(t, maySend(t, w, group), "")
}

func TestAgentMaySend_AllowRuleOfNonCountedPersonAllowsNothing(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", alice, "Alice", selfFB, "Me")
	w.rule("allow", "user", selfFB)
	equal(t, maySend(t, w, group), "not_allowed")
}

func TestAgentMaySend_DeniedFacebookIDOfForeignServerDoesNotMatch(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", alice, "Alice", "@facebook_7:evil.example", "Mallory")
	w.rule("deny", "facebook", "7")
	w.rule("allow", "facebook", "1")
	equal(t, maySend(t, w, group), "")
}

func TestAgentMaySend_PausedRoom(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", alice, "Alice")
	w.rule("allow", "room", dm)
	w.settings(dm, store.RoomSettingsPatch{Paused: store.Put(true)})
	equal(t, maySend(t, w, dm), "room_paused")
	w.exec("INSERT INTO runs (room_id, agent, kind, status) VALUES ($1, 'ns/agent', 'first', 'running')", dm)
	equal(t, maySend(t, w, dm), "")
	w.exec("UPDATE runs SET status = 'done'")
	equal(t, maySend(t, w, dm), "room_paused")
	w.settings(dm, store.RoomSettingsPatch{Paused: store.Put(false)})
	equal(t, maySend(t, w, dm), "")
}

func TestAgentMaySend_ErrorRefuses(t *testing.T) {
	w := newWorld(t, func(v *settings.Values) { v.DefaultPolicy = "allow" })
	w.addRoom(dm, "dm", alice, "Alice")
	equal(t, maySend(t, w, dm), "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reason, err := w.intake.AgentMaySend(ctx, w.pool, w.snap(), dm)
	if err == nil || reason == "" {
		t.Errorf("a database error refuses: %q, %v", reason, err)
	}
}

func TestIntake_MediaPromotionStaysInRoomAndOnMedia(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice")
	other := w.addRoom("!other:example.com", "group", alice, "Alice")
	w.rule("allow", "room", group)
	w.rule("allow", "room", "!other:example.com")
	w.aliases(group, "assistant")
	w.receive(other, alice, "", t0.Add(-10*time.Second), photo("elsewhere"))
	w.receive(g, alice, "plain text before", t0.Add(-10*time.Second))
	w.receive(g, alice, "assistant look", t0)
	equal(t, w.statuses(), []string{"ignored/not_mentioned", "ignored/not_mentioned", "new/"})
}

func TestIntake_MediaAfterHandledMentionIsStillAccepted(t *testing.T) {
	w := newWorld(t)
	g := w.addRoom(group, "group", alice, "Alice")
	w.rule("allow", "room", group)
	w.aliases(group, "assistant")
	w.receive(g, alice, "assistant look", t0)
	w.exec("UPDATE inbound SET status = 'handled'")
	w.receive(g, alice, "", t0.Add(30*time.Second), photo("after"))
	equal(t, w.statuses(), []string{"handled/", "new/"})
}
