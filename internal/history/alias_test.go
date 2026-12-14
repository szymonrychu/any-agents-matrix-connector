package history

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
)

type (
	configHistory    = config.History
	fakesynapseEvent = fakesynapse.Event
	pgxTx            = pgx.Tx
)

func context_with_cancel(t *testing.T) (context.Context, context.CancelFunc) {
	return context.WithCancel(t.Context())
}
