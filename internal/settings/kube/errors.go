package kube

import (
	"context"
	"errors"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
)

// errReason names an error for a log line without its text: what the API server or a database
// answered can hold an object name or a value of the objects.
func errReason(err error) string {
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return "api " + string(apierrors.ReasonForError(err))
	}
	var nerr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &nerr):
		return "network"
	}
	return errkind.Of(err)
}
