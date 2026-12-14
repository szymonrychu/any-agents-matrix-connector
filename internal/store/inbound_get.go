package store

import "context"

// InboundByID returns one message; the error is pgx.ErrNoRows when there is none.
func InboundByID(ctx context.Context, db DB, id int64) (Inbound, error) {
	return one[Inbound](ctx, db, "SELECT * FROM inbound WHERE id = $1", id)
}
