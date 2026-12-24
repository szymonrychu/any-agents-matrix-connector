package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

// apiError is an answer that is not 200. Message and Detail never hold a name.
type apiError struct {
	status     int
	retryAfter string
	Code       string `json:"code"`
	Message    string `json:"message"`
	Detail     string `json:"detail"`
	Retryable  bool   `json:"retryable"`
	Item       any    `json:"item,omitempty"`
}

func (e *apiError) Error() string { return e.Code }

func fail(status int, code, message string) *apiError {
	return &apiError{status: status, Code: code, Message: message, Retryable: status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests}
}

func (e *apiError) detail(d string) *apiError { e.Detail = d; return e }

func writeError(w http.ResponseWriter, err error) {
	var e *apiError
	if !errors.As(err, &e) {
		e = fail(http.StatusServiceUnavailable, "database_unavailable", "The data could not be read or written. Nothing was done.")
	}
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	writeJSON(w, e.status, e)
}

// writeFailure turns the error of a change of the settings or of the database into an answer.
func writeFailure(err error) *apiError {
	switch {
	case errors.Is(err, settings.ErrManagedElsewhere):
		return fail(http.StatusConflict, "managed_in_git", "This value is set in git. Change it there.")
	case errors.Is(err, settings.ErrUnavailable):
		return fail(http.StatusServiceUnavailable, "cluster_unavailable", "The cluster cannot be reached. Nothing was changed.")
	case errors.Is(err, settings.ErrStale):
		return fail(http.StatusConflict, "changed", "The settings changed meanwhile. Nothing was changed.")
	}
	return fail(http.StatusServiceUnavailable, "database_unavailable", "The data could not be read or written. Nothing was done.")
}

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }
