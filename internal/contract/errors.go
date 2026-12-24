package contract

import (
	"errors"
	"fmt"
	"time"
)

// ErrUnauthenticated is the answer to a request without a valid caller.
var ErrUnauthenticated = errors.New("unauthenticated")

// Errors of Matrix, beside *Unavailable.
var (
	ErrMatrixAuth     = errors.New("matrix: token refused")
	ErrForbidden      = errors.New("matrix: forbidden")
	ErrMatrixNotFound = errors.New("matrix: not found")
	ErrTooLarge       = errors.New("matrix: media too large")
	ErrMatrixRefused  = errors.New("matrix: request refused") // any other refusal
)

// ErrOperatorNotFound says that the pool, the session or the token for it is not there.
var ErrOperatorNotFound = errors.New("operator: not found")

// OperatorRefused is a request of the operator that will never succeed.
type OperatorRefused struct {
	Status int
	Code   string
}

func (e *OperatorRefused) Error() string {
	return fmt.Sprintf("operator: refused, HTTP %d %s", e.Status, e.Code)
}

// Unavailable says that the other side cannot be reached or asks to wait; a later try may succeed.
type Unavailable struct {
	RetryAfter time.Duration // the wait the server asked for, 0 when it named none
}

func (e *Unavailable) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("unavailable, retry after %s", e.RetryAfter)
	}
	return "unavailable"
}

// ToolError is a refusal the agent sees as an isError result. Code is one of the fixed refusal
// codes, Details holds extra fields of the answer.
type ToolError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *ToolError) Error() string { return e.Code + ": " + e.Message }
