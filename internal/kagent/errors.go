package kagent

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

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
