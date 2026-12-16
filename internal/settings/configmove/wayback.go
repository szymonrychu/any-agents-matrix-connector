package configmove

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

type objects struct {
	conns []v1alpha1.MatrixConnector
	rooms []v1alpha1.MatrixRoom
	rules []v1alpha1.MatrixAccessRule
}

func readObjects(ctx context.Context, c client.Client, o Options) (objects, error) {
	var out objects
	var conns v1alpha1.MatrixConnectorList
	var rooms v1alpha1.MatrixRoomList
	var rules v1alpha1.MatrixAccessRuleList
	for _, l := range []client.ObjectList{&conns, &rooms, &rules} {
		if err := c.List(ctx, l, client.InNamespace(o.Namespace)); err != nil {
			return out, err
		}
	}
	out.conns, out.rooms, out.rules = conns.Items, rooms.Items, rules.Items
	return out, nil
}

// Export writes every object as YAML, without status and the fields that the server sets, so that
// kubectl apply restores them. It takes no lock.
func Export(ctx context.Context, o Options) error {
	o.defaults()
	c, err := o.Client()
	if err != nil {
		return err
	}
	objs, err := readObjects(ctx, c, o)
	if err != nil {
		return err
	}
	var docs []string
	add := func(kind string, obj client.Object, spec any) error {
		meta := map[string]any{"name": obj.GetName(), "namespace": obj.GetNamespace()}
		if l := obj.GetLabels(); len(l) > 0 {
			meta["labels"] = l
		}
		ann := map[string]string{}
		for k, v := range obj.GetAnnotations() {
			if k != "kubectl.kubernetes.io/last-applied-configuration" {
				ann[k] = v
			}
		}
		if len(ann) > 0 {
			meta["annotations"] = ann
		}
		raw, err := yaml.Marshal(map[string]any{"apiVersion": v1alpha1.GroupVersion.String(), "kind": kind, "metadata": meta, "spec": spec})
		docs = append(docs, string(raw))
		return err
	}
	for i := range objs.conns {
		if err := add("MatrixConnector", &objs.conns[i], objs.conns[i].Spec); err != nil {
			return err
		}
	}
	for i := range objs.rooms {
		if err := add("MatrixRoom", &objs.rooms[i], objs.rooms[i].Spec); err != nil {
			return err
		}
	}
	for i := range objs.rules {
		if err := add("MatrixAccessRule", &objs.rules[i], objs.rules[i].Spec); err != nil {
			return err
		}
	}
	_, err = fmt.Fprint(o.Out, strings.Join(docs, "---\n"))
	return err
}

// lost lists, by field, what release 0.1.2 cannot hold.
func lost(objs objects) []string {
	var out []string
	for _, r := range objs.rooms {
		if r.Spec.Description != "" {
			out = append(out, "MatrixRoom "+r.Name+" spec.description")
		}
		if r.Spec.RunTimeout != nil {
			out = append(out, "MatrixRoom "+r.Name+" spec.runTimeout")
		}
	}
	for _, c := range objs.conns {
		s := c.Spec
		for field, set := range map[string]bool{"defaultPolicy": s.DefaultPolicy != "", "groupTrigger": s.GroupTrigger != "", "ownerRoomID": s.OwnerRoomID != "",
			"turns": s.Turns != nil, "agentLimits": s.AgentLimits != nil, "inboundMedia": s.InboundMedia != nil, "notes": s.Notes != nil, "history": s.History != nil} {
			if set {
				out = append(out, "MatrixConnector "+c.Name+" spec."+field)
			}
		}
		if slices.ContainsFunc(s.Agents, func(a v1alpha1.AgentSpec) bool { return a.RunTimeout != nil }) {
			out = append(out, "MatrixConnector "+c.Name+" spec.agents.runTimeout")
		}
	}
	slices.Sort(out)
	return out
}

// ExportToDatabase writes the objects into the old tables in one transaction, keeps the number of
// every rule, and removes the mark, so that release 0.1.2 can run on the tables again.
func ExportToDatabase(ctx context.Context, o Options) error {
	o.defaults()
	pool, err := store.Open(ctx, o.URL)
	if err != nil {
		return err
	}
	defer pool.Close()
	lock, err := takeLock(ctx, o.URL, o.LockWait)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close(context.WithoutCancel(ctx)) }()
	mark, err := readMark(ctx, pool)
	if err != nil {
		return err
	}
	if mark == nil {
		return errors.New("export to the database: no mark: nothing was moved, or the way back was done already")
	}
	c, err := o.Client()
	if err != nil {
		return err
	}
	var conn v1alpha1.MatrixConnector
	if err := c.Get(ctx, o.connectorKey(), &conn); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.New("export to the database: the MatrixConnector object is missing: the objects are not there, nothing is written")
		}
		return err
	}
	objs, err := readObjects(ctx, c, o)
	if err != nil {
		return err
	}
	var data settings.Data
	var findings []kube.Finding
	var hidden, ended int
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		data, findings, err = kube.BuildData(o.Instance, settings.DefaultValues(), objs.conns, objs.rooms, objs.rules,
			func(uid string) (int64, error) { return store.RuleNumber(ctx, tx, uid) })
		if err != nil {
			return err
		}
		if err := replaceTables(ctx, tx, data); err != nil {
			return err
		}
		hidden, ended, err = settleAlerts(ctx, tx)
		return err
	})
	if err != nil {
		return fmt.Errorf("export to the database: %w", err)
	}
	_, _ = fmt.Fprintf(o.Out, "written: %d rules, %d rooms, %d agent rights\n", len(data.Rules), len(data.Rooms), len(data.AgentRights))
	_, _ = fmt.Fprintf(o.Out, "alerts: %d texts replaced, %d not sent yet ended as failed\n", hidden, ended)
	for _, f := range findings {
		switch f.Reason {
		case v1alpha1.ReasonDuplicate:
			_, _ = fmt.Fprintf(o.Out, "not written (duplicate): %s %s\n", f.Object.Kind, f.Object.Name)
		case v1alpha1.ReasonPreambleInvalid:
			_, _ = fmt.Fprintf(o.Out, "lost: %s %s spec.preamble\n", f.Object.Kind, f.Object.Name)
		default:
			_, _ = fmt.Fprintf(o.Out, "finding: %s %s %s %s\n", f.Reason, f.Object.Kind, f.Object.Name, f.Group)
		}
	}
	for _, l := range lost(objs) {
		_, _ = fmt.Fprintf(o.Out, "lost: %s\n", l)
	}
	return nil
}

func replaceTables(ctx context.Context, tx pgx.Tx, d settings.Data) error {
	for _, t := range []string{"access_rules", "room_settings", "agent_permissions"} {
		if _, err := tx.Exec(ctx, "DELETE FROM "+t); err != nil {
			return err
		}
	}
	for _, r := range d.Rules {
		created := r.CreatedAt
		if created.IsZero() {
			created = time.Now()
		}
		if _, err := tx.Exec(ctx, "INSERT INTO access_rules (id, list, kind, value, note, preamble, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
			r.ID, r.List, r.Kind, r.Value, r.Note, r.Preamble, created); err != nil {
			return err
		}
	}
	for _, r := range d.Rooms {
		aliases := r.AgentAliases
		if aliases == nil {
			aliases = []string{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO room_settings (room_id, agent, trigger, agents_may_initiate, agents_may_send_files, anonymize_names, agent_aliases, paused)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, r.RoomID, r.Agent, r.Trigger, r.AgentsMayInitiate, r.AgentsMaySendFiles, r.AnonymizeNames, aliases, r.Paused); err != nil {
			return err
		}
	}
	for agent, may := range d.AgentRights {
		if _, err := tx.Exec(ctx, "INSERT INTO agent_permissions (agent, may_request_rooms) VALUES ($1, $2)", agent, may); err != nil {
			return err
		}
	}
	c := d.Connector
	if _, err := tx.Exec(ctx, "UPDATE settings SET default_agent = NULLIF($1, ''), preamble = NULLIF($2, ''), updated_at = now() WHERE id = 1", c.DefaultAgent, c.Preamble); err != nil {
		return err
	}
	if err := raiseSequence(ctx, tx, "access_rules", "access_rule_ids"); err != nil {
		return err
	}
	return store.ClearConfigMigration(ctx, tx)
}

// settleAlerts makes the alerts safe for release 0.1.2, which knows nothing of them: the row of
// each alert says only the words that agents may read, and an alert not sent yet is ended.
func settleAlerts(ctx context.Context, tx pgx.Tx) (hidden, ended int, err error) {
	tag, err := tx.Exec(ctx, "UPDATE outbound SET body = $1 WHERE id IN (SELECT outbound_id FROM alerts WHERE outbound_id IS NOT NULL)", store.AlertWords)
	if err != nil {
		return 0, 0, err
	}
	hidden = int(tag.RowsAffected())
	tag, err = tx.Exec(ctx, `UPDATE outbound SET status = 'failed', reason = 'alerts need a newer release'
		WHERE status = 'pending' AND id IN (SELECT outbound_id FROM alerts WHERE outbound_id IS NOT NULL)`)
	if err != nil {
		return 0, 0, err
	}
	return hidden, int(tag.RowsAffected()), nil
}
