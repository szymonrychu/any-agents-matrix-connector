// Package roomops holds the room commands of the operator: take a room over from the old
// connector, pause it for a rollback, and move its settings and notes.
package roomops

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// ErrUnknownMarker is the error of TakeOver for an event id that is no stored message of the room.
var ErrUnknownMarker = errors.New("the event is not a message of room")

// ErrUnknownRoom is the error of a command for a room that the connector does not know.
var ErrUnknownRoom = errors.New("unknown room")

// TakeOverResult says how many messages after the marker wait for an answer now.
type TakeOverResult struct {
	Waiting int
}

// TakeOver allows the room, ends its pause and decides again, by the normal rules, every message
// that arrived after the marker and was not answered. The limit of waiting messages per room
// does not apply: the gap of a switch is answered whole. An unknown marker changes nothing: the
// marker and the room are checked before anything is written.
//
// The settings come first (the allow rule, then the end of the pause), and the messages are
// decided again in one transaction afterwards. A crash in between leaves a room that answers what
// comes next, and running the command again decides the messages that are still waiting.
func TakeOver(ctx context.Context, p *pgxpool.Pool, st settings.Store, id config.Identity, roomID, afterEvent string) (TakeOverResult, error) {
	intake := policy.NewIntake(id)
	var res TakeOverResult
	var markerID int64
	var markerAt time.Time
	err := p.QueryRow(ctx, "SELECT id, COALESCE(origin_ts, received_at) FROM inbound WHERE event_id = $1 AND room_id = $2",
		afterEvent, roomID).Scan(&markerID, &markerAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, fmt.Errorf("%s: %w %s", afterEvent, ErrUnknownMarker, roomID)
	}
	if err != nil {
		return res, fmt.Errorf("take-over: %w", err)
	}
	room, err := roomOf(ctx, p, roomID)
	if err != nil {
		return res, err
	}
	if _, err := st.AddRule(ctx, store.AccessRule{List: "allow", Kind: "room", Value: roomID}); err != nil && !errors.Is(err, settings.ErrRuleExists) {
		return res, fmt.Errorf("take-over: allow rule: %w", err)
	}
	if err := st.PatchRoom(ctx, roomID, store.RoomSettingsPatch{Paused: store.Put(false)}, nil); err != nil {
		return res, fmt.Errorf("take-over: %w", err)
	}
	snap, err := st.Current(ctx)
	if err != nil {
		return res, fmt.Errorf("take-over: %w", err)
	}
	snap = snap.WithLimits(func(l *settings.Limits) { l.Turns.MaxQueuedPerRoom = math.MaxInt32 })
	err = store.InTx(ctx, p, func(tx pgx.Tx) error {
		if err := decideAgain(ctx, tx, intake, snap, room, markerAt, markerID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM inbound WHERE room_id = $1 AND status = 'new'
			AND (COALESCE(origin_ts, received_at), id) > ($2, $3)`, roomID, markerAt, markerID).Scan(&res.Waiting)
	})
	return res, err
}

// decideAgain judges each unanswered message of the sync after the marker, oldest first. A
// message whose new reason withholds its text loses its text and its raw event together.
func decideAgain(ctx context.Context, tx pgx.Tx, intake *policy.Intake, snap *settings.Snapshot, room store.Room, markerAt time.Time, markerID int64) error {
	rows, err := tx.Query(ctx, `SELECT id, event_id, COALESCE(body, ''), raw FROM inbound
		WHERE room_id = $1 AND source = 'sync' AND status = 'ignored' AND raw IS NOT NULL
		AND (COALESCE(origin_ts, received_at), id) > ($2, $3)
		ORDER BY COALESCE(origin_ts, received_at), id`, room.RoomID, markerAt, markerID)
	if err != nil {
		return fmt.Errorf("take-over: %w", err)
	}
	type row struct {
		id          int64
		event, body string
		raw         []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var v row
		err := r.Scan(&v.id, &v.event, &v.body, &v.raw)
		return v, err
	})
	if err != nil {
		return fmt.Errorf("take-over: %w", err)
	}
	for _, r := range list {
		m, err := matrix.ParseMessage(r.raw)
		if err != nil {
			continue // stored before a change of the parser; it stays as it is
		}
		m.EventID, m.RoomID, m.Body = r.event, room.RoomID, r.body
		v, err := intake.Decide(ctx, tx, snap, room, m)
		if err != nil {
			return fmt.Errorf("take-over: decide %s: %w", r.event, err)
		}
		keep := v.Status == "new" || policy.StoresBody(v.Reason)
		if _, err := tx.Exec(ctx, `UPDATE inbound SET status = $2, reason = $3, rule_id = $4, mentioned = $5,
			body = CASE WHEN $6 THEN body END, raw = CASE WHEN $6 THEN raw END,
			media_kind = CASE WHEN $6 THEN media_kind END, media_url = CASE WHEN $6 THEN media_url END,
			media_mime = CASE WHEN $6 THEN media_mime END, media_size = CASE WHEN $6 THEN media_size END,
			media_name = CASE WHEN $6 THEN media_name END, media_w = CASE WHEN $6 THEN media_w END,
			media_h = CASE WHEN $6 THEN media_h END WHERE id = $1`,
			r.id, v.Status, nilIfEmpty(v.Reason), v.RuleID, v.Mentioned, keep); err != nil {
			return fmt.Errorf("take-over: %w", err)
		}
	}
	return nil
}

func roomOf(ctx context.Context, db store.DB, roomID string) (store.Room, error) {
	rows, err := db.Query(ctx, "SELECT * FROM rooms WHERE room_id = $1", roomID)
	if err != nil {
		return store.Room{}, fmt.Errorf("room: %w", err)
	}
	room, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[store.Room])
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Room{}, fmt.Errorf("%w %s", ErrUnknownRoom, roomID)
	}
	if err != nil {
		return store.Room{}, fmt.Errorf("room: %w", err)
	}
	return room, nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
