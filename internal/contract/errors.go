package contract

import (
	"errors"
	"fmt"
	"time"
)

// ErrUnauthenticated is the answer of Authenticator to a request without a valid caller.
var ErrUnauthenticated = errors.New("unauthenticated")

// Errors of Kagent.
var (
	ErrBusy        = errors.New("kagent: the session already runs a turn")       // -32004
	ErrNotFound    = errors.New("kagent: not found")                             // -32001
	ErrNotAccepted = errors.New("kagent: message not accepted, nothing started") // -32004 with reason KAGENT_SEND_NOT_ACCEPTED: send again with the same message id
	ErrUnavailable = errors.New("kagent: unavailable")
	ErrRejected    = errors.New("kagent: request rejected")
	// ErrAnswerTooLarge: kagent's answer is over the size the client reads (10 MiB), also without the
	// artifacts of the task. It is not ErrUnavailable: the request was taken, and sending again
	// would start a second turn.
	ErrAnswerTooLarge = errors.New("kagent: answer too large")
)

// Errors of Matrix, beside *Unavailable.
var (
	ErrMatrixAuth     = errors.New("matrix: token refused")
	ErrForbidden      = errors.New("matrix: forbidden")
	ErrMatrixNotFound = errors.New("matrix: not found")
	ErrTooLarge       = errors.New("matrix: media too large")
)

// Unavailable says that Synapse cannot be reached or asks to wait; a later try may succeed.
type Unavailable struct {
	RetryAfter  time.Duration // the wait the server asked for, 0 when it named none
	RateLimited bool          // HTTP 429: the call was refused and did nothing
}

func (e *Unavailable) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("matrix: unavailable, retry after %s", e.RetryAfter)
	}
	return "matrix: unavailable"
}

// ToolError is a refusal the agent sees as an isError result. Code is one of the fixed refusal
// codes, Details holds extra fields of the answer.
type ToolError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *ToolError) Error() string { return e.Code + ": " + e.Message }
