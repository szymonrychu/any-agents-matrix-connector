package errkind_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
)

// The kind never carries the text of the error: it can hold values, names or what a server sent.
func TestOf(t *testing.T) {
	secret := "detail with @someone:example.com and a token"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"cancelled", fmt.Errorf("%s: %w", secret, context.Canceled), "cancelled"},
		{"deadline", context.DeadlineExceeded, "deadline"},
		{"token", fmt.Errorf("%s: %w", secret, contract.ErrMatrixAuth), "matrix_auth"},
		{"forbidden", contract.ErrForbidden, "matrix_forbidden"},
		{"not found", contract.ErrMatrixNotFound, "matrix_not_found"},
		{"unavailable", &contract.Unavailable{}, "unavailable"},
		{"refused", fmt.Errorf("%s: %w", secret, contract.ErrMatrixRefused), "matrix_refused"},
		{"other", errors.New(secret), "other"},
	}
	for _, tc := range cases {
		if got := errkind.Of(tc.err); got != tc.want {
			t.Errorf("%s: kind = %q, want %q", tc.name, got, tc.want)
		}
	}
}
