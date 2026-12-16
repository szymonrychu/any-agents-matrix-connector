package configmove

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// Migrate moves the configuration of the tables into the cluster objects. A dry run takes no lock
// and writes nothing; the move holds the lock of the working process from the first object to the
// mark.
func Migrate(ctx context.Context, o Options, mode Mode) error {
	o.defaults()
	pool, err := store.Open(ctx, o.URL)
	if err != nil {
		return err
	}
	defer pool.Close()
	mark, err := readMark(ctx, pool)
	if err != nil {
		return err
	}
	if mark != nil && !mode.Again {
		_, _ = fmt.Fprintf(o.Out, "the configuration was moved already (%s, version %s)\n", mark.MigratedAt.Format("2006-01-02 15:04:05"), mark.Version)
		return nil
	}
	if mode.DryRun {
		return dryRun(ctx, o, pool)
	}
	lock, err := takeLock(ctx, o.URL, o.LockWait)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(context.WithoutCancel(ctx)) }()
	// Another process may have finished the move while this one waited.
	if mark, err = readMark(ctx, pool); err != nil {
		return err
	}
	if mark != nil && !mode.Again {
		_, _ = fmt.Fprintf(o.Out, "the configuration was moved already (%s, version %s)\n", mark.MigratedAt.Format("2006-01-02 15:04:05"), mark.Version)
		return nil
	}
	return move(ctx, o, pool, lock)
}

// readAll reads the tables in one read-only transaction of one moment.
func readAll(ctx context.Context, pool *pgxpool.Pool) (src source, nums numbers, err error) {
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		if src, err = readSource(ctx, tx); err != nil {
			return err
		}
		nums, err = readNumbers(ctx, tx)
		return err
	})
	return
}

func dryRun(ctx context.Context, o Options, pool *pgxpool.Pool) error {
	src, nums, err := readAll(ctx, pool)
	if err != nil {
		return err
	}
	c, err := o.Client()
	if err != nil {
		return err
	}
	p, err := planObjects(ctx, c, o, src, nums)
	if err != nil {
		return err
	}
	if err := validate(ctx, c, p); err != nil {
		return err
	}
	items := p.items()
	if w := connectorWant(src); !w.empty() {
		it, err := dryConnector(ctx, c, o, w)
		if err != nil {
			return err
		}
		items = append(items, it)
	}
	sortItems(items)
	printItems(o, items)
	if anyStops(items) {
		return ErrStopped
	}
	return nil
}

func move(ctx context.Context, o Options, pool *pgxpool.Pool, lock *pgx.Conn) error {
	src, nums, err := readAll(ctx, pool)
	if err != nil {
		return err
	}
	c, err := o.Client()
	if err != nil {
		return err
	}
	p, err := planObjects(ctx, c, o, src, nums)
	if err != nil {
		return err
	}
	if err := validate(ctx, c, p); err != nil {
		return err
	}
	items := p.items()
	sortItems(items)
	printItems(o, items)
	if anyStops(items) {
		return ErrStopped
	}
	if err := p.create(ctx, c, o); err != nil {
		return err
	}
	if err := storeNumbers(ctx, c, o, pool, p); err != nil {
		return err
	}
	point("after-numbers")
	want := connectorWant(src)
	if !want.empty() {
		it, err := writeConnector(ctx, c, o, want)
		if err != nil {
			return err
		}
		printItems(o, []item{it})
		if it.stops() {
			return ErrStopped
		}
	}
	point("after-connector")
	return verifyAndMark(ctx, c, o, pool, lock, want)
}

// create makes the objects: deny rules first, so that a stop never leaves an allow rule without
// the deny rules that go with it.
func (p *plan) create(ctx context.Context, c client.Client, o Options) error {
	makeRule := func(w *ruleWant) error {
		if w.item.action == "create" {
			if err := c.Create(ctx, w.obj, client.FieldOwner(kube.FieldManager)); err != nil {
				return err
			}
			w.uid = string(w.obj.UID)
		}
		return nil
	}
	for _, deny := range []bool{true, false} {
		for _, w := range p.rules {
			if (w.obj.Spec.List == v1alpha1.PolicyDeny) == deny {
				if err := makeRule(w); err != nil {
					return err
				}
			}
		}
		if deny {
			point("after-deny-rules")
		} else {
			point("after-rules")
		}
	}
	for _, w := range p.rooms {
		if w.item.action == "create" {
			if err := c.Create(ctx, w.obj, client.FieldOwner(kube.FieldManager)); err != nil {
				return err
			}
		}
	}
	point("after-rooms")
	return nil
}

// storeNumbers gives each rule object the number that the rule had, and sets the sequence above
// every number of both tables.
func storeNumbers(ctx context.Context, c client.Client, o Options, pool *pgxpool.Pool, p *plan) error {
	var rules v1alpha1.MatrixAccessRuleList
	if err := c.List(ctx, &rules, client.InNamespace(o.Namespace)); err != nil {
		return err
	}
	live := map[string]bool{}
	for _, r := range rules.Items {
		live[string(r.UID)] = true
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, w := range p.rules {
			var holder string
			err := tx.QueryRow(ctx, "SELECT object_uid FROM access_rule_ids WHERE id = $1", w.row.ID).Scan(&holder)
			switch {
			case err == pgx.ErrNoRows:
				_, err = tx.Exec(ctx, "INSERT INTO access_rule_ids (id, object_uid) OVERRIDING SYSTEM VALUE VALUES ($1, $2)", w.row.ID, w.uid)
			case err != nil:
			case holder == w.uid:
			case !live[holder]: // the object that held the number is gone
				_, err = tx.Exec(ctx, "UPDATE access_rule_ids SET object_uid = $2 WHERE id = $1", w.row.ID, w.uid)
			default:
				err = fmt.Errorf("the number %d belongs to another object", w.row.ID)
			}
			if err != nil {
				return err
			}
		}
		return raiseSequence(ctx, tx, "access_rule_ids", "access_rules", "access_rule_ids")
	})
}

// raiseSequence sets the sequence of table.id above every id of the tables and every number that
// their sequences gave; it never lowers it.
func raiseSequence(ctx context.Context, tx pgx.Tx, table string, tables ...string) error {
	seqOf := func(t string) (string, error) {
		var seq string
		err := tx.QueryRow(ctx, "SELECT pg_get_serial_sequence($1, 'id')", t).Scan(&seq)
		return seq, err
	}
	own, err := seqOf(table)
	if err != nil {
		return err
	}
	var cur int64
	high := int64(0)
	for _, t := range append([]string{table}, tables...) {
		seq, err := seqOf(t)
		if err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT CASE WHEN is_called THEN last_value ELSE last_value - 1 END FROM %s", seq)).Scan(&last); err != nil {
			return err
		}
		var m int64
		if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT COALESCE(max(id), 0) FROM %s", pgx.Identifier{t}.Sanitize())).Scan(&m); err != nil {
			return err
		}
		high = max(high, last, m)
		if t == table {
			cur = last
		}
	}
	if high < 1 || high == cur {
		return nil
	}
	_, err = tx.Exec(ctx, "SELECT setval($1::regclass, $2, true)", own, high)
	return err
}

// verifyAndMark reads the tables and the objects once more, compares every field, and sets the
// mark in the same transaction. The tables are locked against writers meanwhile.
func verifyAndMark(ctx context.Context, c client.Client, o Options, pool *pgxpool.Pool, lock *pgx.Conn, want connWant) error {
	point("before-mark")
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, "LOCK TABLE access_rules, room_settings, settings, agent_permissions IN SHARE MODE"); err != nil {
		return err
	}
	src, err := readSource(ctx, tx)
	if err != nil {
		return err
	}
	var conns v1alpha1.MatrixConnectorList
	var rooms v1alpha1.MatrixRoomList
	var rules v1alpha1.MatrixAccessRuleList
	for _, l := range []client.ObjectList{&conns, &rooms, &rules} {
		if err := c.List(ctx, l, client.InNamespace(o.Namespace)); err != nil {
			return err
		}
	}
	data, _, err := kube.BuildData(o.Instance, settings.DefaultValues(), conns.Items, rooms.Items, rules.Items, func(uid string) (int64, error) {
		var id int64
		err := tx.QueryRow(ctx, "SELECT id FROM access_rule_ids WHERE object_uid = $1", uid).Scan(&id)
		if err == pgx.ErrNoRows {
			return 0, nil
		}
		return id, err
	})
	if err != nil {
		return err
	}
	if items := compare(src, data, want); len(items) > 0 {
		printItems(o, items)
		return ErrStopped
	}
	if _, err := lock.Exec(ctx, "SELECT 1"); err != nil {
		return fmt.Errorf("the lock of the working process is lost: %w", err)
	}
	if err := store.SetConfigMigration(ctx, tx, o.Version); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// compare lists every row of the tables that the objects, read as the connector reads them, do
// not hold exactly.
func compare(src source, data settings.Data, want connWant) []item {
	var out []item
	diff := func(kind kube.Kind, name string, fields []string) {
		if len(fields) > 0 {
			out = append(out, item{kind: kind, name: name, action: "different", fields: fields})
		}
	}
	for _, row := range src.rooms {
		name, got := v1alpha1.RoomName(row.RoomID), data.Rooms[row.RoomID]
		if got.RoomID == "" {
			diff(kube.KindRoom, name, []string{"missing"})
			continue
		}
		var f []string
		add := func(bad bool, field string) {
			if bad {
				f = append(f, field)
			}
		}
		add(deref(got.Agent) != deref(row.Agent), "agent")
		add(deref(got.Trigger) != deref(row.Trigger), "trigger")
		add(got.Paused != row.Paused, "paused")
		add(got.AgentsMayInitiate != row.AgentsMayInitiate, "agentsMayInitiate")
		add(got.AgentsMaySendFiles != row.AgentsMaySendFiles, "agentsMaySendFiles")
		add(got.AnonymizeNames != row.AnonymizeNames, "anonymizeNames")
		add(!slices.Equal(got.AgentAliases, append([]string{}, row.AgentAliases...)) && len(got.AgentAliases)+len(row.AgentAliases) > 0, "agentAliases")
		diff(kube.KindRoom, name, f)
	}
	for _, row := range src.rules {
		name := fmt.Sprintf("rule-%d", row.ID)
		i := slices.IndexFunc(data.Rules, func(r store.AccessRule) bool { return r.List == row.List && r.Kind == row.Kind && r.Value == row.Value })
		if i < 0 {
			diff(kube.KindRule, name, []string{"missing"})
			continue
		}
		got := data.Rules[i]
		var f []string
		if got.ID != row.ID {
			f = append(f, "number")
		}
		if deref(got.Note) != deref(row.Note) {
			f = append(f, "note")
		}
		if deref(got.Preamble) != deref(row.Preamble) {
			f = append(f, "preamble")
		}
		diff(kube.KindRule, name, f)
	}
	var f []string
	if a := src.settings.DefaultAgent; want.agent != nil && deref(a) != data.Connector.DefaultAgent {
		f = append(f, "defaultAgent")
	}
	if want.preamble != "" && data.Connector.Preamble != want.preamble {
		f = append(f, "preamble")
	}
	for _, r := range want.rights {
		if !data.AgentRights[r.Namespace+"/"+r.Name] {
			f = append(f, "agents")
		}
	}
	diff(kube.KindConnector, "connector", f)
	return out
}
