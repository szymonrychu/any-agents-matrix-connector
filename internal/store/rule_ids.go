package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// RuleNumber returns the number of the access rule that the cluster object with this uid holds,
// and gives it one when it has none. It is safe when several processes ask at once: the unique
// uid decides, and every caller gets the number that won. The numbers are never used again.
func RuleNumber(ctx context.Context, db DB, objectUID string) (int64, error) {
	// Look first: an INSERT that conflicts still takes a number from the sequence, and the objects
	// are asked about again at every rebuild of a snapshot.
	var id int64
	err := db.QueryRow(ctx, "SELECT id FROM access_rule_ids WHERE object_uid = $1", objectUID).Scan(&id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return id, err
	}
	err = db.QueryRow(ctx,
		"INSERT INTO access_rule_ids (object_uid) VALUES ($1) ON CONFLICT (object_uid) DO NOTHING RETURNING id", objectUID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) { // another caller gave it meanwhile, and its row is committed by now
		err = db.QueryRow(ctx, "SELECT id FROM access_rule_ids WHERE object_uid = $1", objectUID).Scan(&id)
	}
	return id, err
}

// RuleObjectUID returns the uid of the object that holds the rule with this number, and false when
// no object ever had it.
func RuleObjectUID(ctx context.Context, db DB, number int64) (string, bool, error) {
	var uid string
	err := db.QueryRow(ctx, "SELECT object_uid FROM access_rule_ids WHERE id = $1", number).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return uid, err == nil, err
}
