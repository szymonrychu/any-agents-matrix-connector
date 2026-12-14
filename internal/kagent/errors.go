package kagent

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
)

// JSON-RPC codes of kagent 1.0.2, measured live.
const (
	codeNotFound  = -32001 // unknown task, session or agent
	codeBusy      = -32004 // the session runs a turn, or the send was not accepted
	codeInternal  = -32603
	codeServerErr = -32000
	// reasonNotAccepted is in error.data[0].metadata.reason; error.data[0].reason alone says
	// UNSUPPORTED_OPERATION for both kinds of -32004.
	reasonNotAccepted = "KAGENT_SEND_NOT_ACCEPTED"
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    []struct {
		Reason   string            `json:"reason"`
		Metadata map[string]string `json:"metadata"`
	} `json:"data"`
}

// err maps a JSON-RPC error to the errors of contract.Kagent. The kagent message is kept for the log.
func (e *rpcError) err() error {
	var base error
	switch e.Code {
	case codeNotFound:
		base = contract.ErrNotFound
	case codeBusy:
		base = contract.ErrBusy
		if len(e.Data) > 0 && e.Data[0].Metadata["reason"] == reasonNotAccepted {
			base = contract.ErrNotAccepted
		}
	case codeInternal, codeServerErr:
		base = contract.ErrUnavailable
	default:
		base = contract.ErrRejected
	}
	return fmt.Errorf("%w: code %d: %s", base, e.Code, e.Message)
}

// grpcErr maps a gRPC error. With unauth, the codes that say "this caller is not known" become
// contract.ErrUnauthenticated (the lookup of a tool call's identity); otherwise they are ErrRejected.
func grpcErr(err error, unauth bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("%w: %v", contract.ErrUnavailable, err)
	}
	switch st.Code() {
	case codes.NotFound:
		if unauth {
			return fmt.Errorf("%w: %s", contract.ErrUnauthenticated, st.Message())
		}
		return fmt.Errorf("%w: %s", contract.ErrNotFound, st.Message())
	case codes.Unauthenticated, codes.PermissionDenied, codes.InvalidArgument:
		if unauth {
			return fmt.Errorf("%w: %s", contract.ErrUnauthenticated, st.Message())
		}
		return fmt.Errorf("%w: %s: %s", contract.ErrRejected, st.Code(), st.Message())
	case codes.FailedPrecondition, codes.AlreadyExists, codes.OutOfRange, codes.Unimplemented:
		return fmt.Errorf("%w: %s: %s", contract.ErrRejected, st.Code(), st.Message())
	default: // Unavailable, DeadlineExceeded, Internal, Unknown, Aborted, ResourceExhausted, Canceled
		return fmt.Errorf("%w: %s: %s", contract.ErrUnavailable, st.Code(), st.Message())
	}
}
