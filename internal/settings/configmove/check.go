package configmove

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrNotMoved says that the tables hold configuration that was never moved into the objects.
var ErrNotMoved = errors.New("the configuration is still in the tables: run config migrate")

// CheckMoved is for the start of serve. It fails with ErrNotMoved when the mark is missing and
// one of the old tables holds configuration; it only reads.
func CheckMoved(ctx context.Context, url string) error {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	mark, err := readMark(ctx, conn)
	if err != nil || mark != nil {
		return err
	}
	for table, where := range map[string]string{"access_rules": "true", "room_settings": "true", "agent_permissions": "true",
		"settings": "default_agent IS NOT NULL OR preamble IS NOT NULL"} {
		var has, holds bool
		if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&has); err != nil {
			return err
		}
		if !has {
			continue
		}
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM "+table+" WHERE "+where+")").Scan(&holds); err != nil {
			return err
		}
		if holds {
			return ErrNotMoved
		}
	}
	return nil
}
