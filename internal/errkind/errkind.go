// Package errkind names an error for a log line without its text.
package errkind

import (
	"context"
	"errors"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// Of names an error for the log without its text, which can hold message text, addresses, names
// or values: the SQLSTATE of a database error, else its kind.
func Of(err error) string {
	var pg *pgconn.PgError
	var nerr net.Error
	switch {
	case errors.As(err, &pg):
		return "sqlstate " + pg.Code
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, contract.ErrMatrixAuth):
		return "matrix_auth"
	case errors.Is(err, contract.ErrForbidden):
		return "matrix_forbidden"
	case errors.Is(err, contract.ErrMatrixNotFound):
		return "matrix_not_found"
	case errors.Is(err, pgx.ErrNoRows):
		return "no_rows"
	case errors.As(err, &nerr):
		return "network"
	}
	return "other"
}
