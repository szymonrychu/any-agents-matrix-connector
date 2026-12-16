package configmove_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// afterTheMove makes the changes that the page makes once the objects are the truth.
func afterTheMove(t *testing.T, e *env, s seeded) (added v1alpha1.MatrixAccessRule) {
	t.Helper()
	// A new rule, a room that is paused no more and gets a time limit, a removed rule, a new default agent.
	added = v1alpha1.MatrixAccessRule{Spec: v1alpha1.MatrixAccessRuleSpec{List: v1alpha1.PolicyDeny, Kind: v1alpha1.RuleKindUser, Value: "@new-bad:example.com", Note: "added later"}}
	added.Name, added.Namespace = v1alpha1.RuleName(added.Spec.List, added.Spec.Kind, added.Spec.Value), e.c.Namespace
	if err := e.c.Client.Create(t.Context(), &added); err != nil {
		t.Fatal(err)
	}
	room := e.getRoom(v1alpha1.RoomName("!r1:example.com"))
	room.Spec.Paused = false
	room.Spec.RunTimeout = &metaDuration{Duration: 4 * time.Hour}
	room.Spec.Description = "my own chat"
	if err := e.c.Client.Update(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Client.Delete(t.Context(), e.getRule(ruleName(s.denyUser))); err != nil {
		t.Fatal(err)
	}
	c := e.getConnector()
	c.Spec.DefaultAgent = &v1alpha1.AgentRef{Namespace: "kagent", Name: "newer"}
	if err := e.c.Client.Update(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	return added
}

func TestWayBack_WritesTheObjectsIntoTheTablesAndKeepsTheNumbers(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	e.chart()
	e.mustMigrate(configmove.Mode{})
	added := afterTheMove(t, e, s)

	e.out.Reset()
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if e.mark() != nil {
		t.Error("the mark is still set")
	}
	rules, err := store.Rules(t.Context(), e.pool)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	byValue := map[string]store.AccessRule{}
	for _, r := range rules {
		got = append(got, r.Value)
		byValue[r.Value] = r
	}
	slices.Sort(got)
	want := []string{"!r1:example.com", "@alice:example.com", "@new-bad:example.com", "Mallory Example", "1234567890"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("rules = %v, want %v (the deleted rule gone, the added one there)", got, want)
	}
	for _, r := range []store.AccessRule{s.allowUser, s.allowRoom, s.denyName, s.allowFB} {
		if byValue[r.Value].ID != r.ID {
			t.Errorf("rule %q has number %d, want its old number %d", r.Value, byValue[r.Value].ID, r.ID)
		}
	}
	addedNumber, err := store.RuleNumber(t.Context(), e.pool, string(added.UID))
	if err != nil || byValue["@new-bad:example.com"].ID != addedNumber {
		t.Errorf("the added rule has number %d, the numbers table says %d, %v", byValue["@new-bad:example.com"].ID, addedNumber, err)
	}
	if byValue["Mallory Example"].CreatedAt.IsZero() {
		t.Error("no created_at")
	}
	// The release before this one adds a rule: its number is above every number that exists.
	next, err := store.AddRule(t.Context(), e.pool, store.AccessRule{List: "deny", Kind: "user", Value: "@later:example.com"})
	if err != nil || next.ID <= addedNumber || next.ID <= s.allowFB.ID {
		t.Errorf("the next rule of 0.1.2 got number %d, %v", next.ID, err)
	}
	room, err := store.RoomSettingsFor(t.Context(), e.pool, "!r1:example.com")
	if err != nil || room.Paused || room.Agent == nil || *room.Agent != "kagent/chat" || !room.AnonymizeNames || !slices.Equal(room.AgentAliases, []string{"bot", "helper"}) {
		t.Errorf("room = %+v, %v", room, err)
	}
	set, err := store.GetSettings(t.Context(), e.pool)
	if err != nil || set.DefaultAgent == nil || *set.DefaultAgent != "kagent/newer" || set.Preamble == nil || *set.Preamble != "Welcome {{.Sender}}" {
		t.Errorf("settings = %+v, %v", set, err)
	}
	rights, err := store.AllAgentPermissions(t.Context(), e.pool)
	if err != nil || !rights["kagent/chat"] {
		t.Errorf("rights = %v, %v", rights, err)
	}
	// What 0.1.2 does not know is listed, by field, never by value.
	out := e.out.String()
	for _, lost := range []string{"spec.runTimeout", "spec.description", "spec.agents.runTimeout", "spec.turns"} {
		if !strings.Contains(out, lost) {
			t.Errorf("the output does not list %q as lost:\n%s", lost, out)
		}
	}
	if strings.Contains(out, "my own chat") || strings.Contains(out, "Mallory") {
		t.Errorf("the output holds values:\n%s", out)
	}
}

// What 0.1.2 reads, with its own queries (git show v0.1.2:internal/store/rules.go, internal/admin and
// internal/roomops), copied as they are. The rows that the way back wrote must be what it expects.
func TestWayBack_IsReadByTheQueriesOfRelease012(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	e.chart()
	e.mustMigrate(configmove.Mode{})
	afterTheMove(t, e, s)
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()

	type accessRule struct {
		ID        int64
		List      string
		Kind      string
		Value     string
		Note      *string
		Preamble  *string
		CreatedAt time.Time
	}
	rows, err := e.pool.Query(ctx, "SELECT * FROM access_rules ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	rules, err := pgx.CollectRows(rows, pgx.RowToStructByName[accessRule])
	if err != nil || len(rules) != 5 || !slices.IsSortedFunc(rules, func(a, b accessRule) int { return int(a.ID - b.ID) }) {
		t.Fatalf("access_rules: %v, %v", rules, err)
	}
	type roomSettings struct {
		RoomID             string
		Agent              *string
		Trigger            *string
		AgentsMayInitiate  bool
		AgentsMaySendFiles bool
		AnonymizeNames     bool
		AgentAliases       []string
		Paused             bool
		UpdatedAt          time.Time
	}
	rows, err = e.pool.Query(ctx, "SELECT * FROM room_settings")
	if err != nil {
		t.Fatal(err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByName[roomSettings])
	if err != nil || len(all) != 3 {
		t.Fatalf("room_settings: %v, %v", all, err)
	}
	rows, err = e.pool.Query(ctx, "SELECT * FROM room_settings WHERE room_id = $1", "!r1:example.com")
	if err != nil {
		t.Fatal(err)
	}
	one, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[roomSettings])
	if err != nil || one.Agent == nil || *one.Agent != "kagent/chat" {
		t.Fatalf("room_settings of one room: %+v, %v", one, err)
	}
	if v := scalar[string](t, e.pool, "SELECT md5(rs::text) FROM room_settings rs WHERE room_id = $1", "!r1:example.com"); v == "" {
		t.Error("no version")
	}
	if anonymize := scalar[bool](t, e.pool, "SELECT anonymize_names FROM room_settings WHERE room_id = $1", "!r1:example.com"); !anonymize {
		t.Error("anonymize_names lost")
	}
	type settingsRow struct {
		ID           int
		DefaultAgent *string
		Preamble     *string
		UpdatedAt    time.Time
	}
	rows, err = e.pool.Query(ctx, "SELECT * FROM settings WHERE id = 1")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[settingsRow]); err != nil || st.DefaultAgent == nil {
		t.Fatalf("settings: %+v, %v", st, err)
	}
	rows, err = e.pool.Query(ctx, "SELECT agent, may_request_rooms FROM agent_permissions")
	if err != nil {
		t.Fatal(err)
	}
	rights := map[string]bool{}
	var agent string
	var may bool
	if _, err := pgx.ForEachRow(rows, []any{&agent, &may}, func() error { rights[agent] = may; return nil }); err != nil || !rights["kagent/chat"] {
		t.Fatalf("agent_permissions: %v, %v", rights, err)
	}
	// 0.1.2 adds a rule with its own statement: the sequence is above every number.
	var id int64
	err = e.pool.QueryRow(ctx, `
		INSERT INTO access_rules (list, kind, value, note, preamble) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (list, kind, value) DO NOTHING RETURNING id`, "deny", "user", "@release012:example.com", nil, nil).Scan(&id)
	if err != nil || id <= rules[len(rules)-1].ID {
		t.Errorf("0.1.2 rule number = %d, %v, want above %d", id, err, rules[len(rules)-1].ID)
	}
	// And its own migrate finds nothing to do on the schema: the new table does not matter to it.
	if err := store.Migrate(ctx, e.url); err != nil {
		t.Error(err)
	}
}

func TestWayBack_AlertsAreHiddenAndUnsentOnesEnded(t *testing.T) {
	e := newEnv(t)
	e.seed()
	e.chart()
	e.mustMigrate(configmove.Mode{})
	for i, status := range []string{"sent", "pending"} {
		e.sql("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!o:example.com', 'notice', 'SECRET TEXT', $1, $2)", fmt.Sprintf("kmc-a%d-0", i), status)
		e.sql("INSERT INTO alerts (idem_key, body_digest, link, outbound_id) VALUES ($1, 'd', 'https://agents.example.com/a', (SELECT id FROM outbound WHERE txn_id = $2))", fmt.Sprintf("key-0000000%d", i), fmt.Sprintf("kmc-a%d-0", i))
	}
	e.sql("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!o:example.com', 'agent', 'ordinary', 'kmc-s1-0', 'pending')")
	e.out.Reset()
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if n := scalar[int](t, e.pool, "SELECT count(*) FROM outbound WHERE body = $1", store.AlertWords); n != 2 {
		t.Errorf("%d alert texts replaced, want 2", n)
	}
	if n := scalar[int](t, e.pool, "SELECT count(*) FROM outbound WHERE kind = 'notice' AND status = 'pending'"); n != 0 {
		t.Errorf("%d alerts still pending", n)
	}
	if n := scalar[int](t, e.pool, "SELECT count(*) FROM outbound WHERE body = 'ordinary' AND status = 'pending'"); n != 1 {
		t.Errorf("another message was touched")
	}
	if !strings.Contains(e.out.String(), "2 texts replaced, 1 not sent") {
		t.Errorf("output: %s", e.out)
	}
}
