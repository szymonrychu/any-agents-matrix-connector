// Package tools is the MCP server the agents call. Who calls is known only from the
// authenticated session; no argument of a tool names another session's room.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/version"
)

// NewServer returns the handler of port 8080: /mcp, a stateless streamable HTTP server whose
// every request needs a caller that auth proves, and the paths of the modules. A request without
// a valid caller is 401 and reaches no tool; when auth cannot tell (kagent is down) it is 503.
//
// NewServer sets no time limit: the caller (Task 12) has to set them on the http.Server that
// serves the handler. ReadHeaderTimeout is needed against slow clients. ReadTimeout and
// WriteTimeout must cover the longest tool call, which is chat_send waiting for its transaction
// and chat_upload reading a file; IdleTimeout closes idle keep-alive connections. Responses are
// plain JSON (JSONResponse), never a stream, so a WriteTimeout does not cut a stream short.
func NewServer(auth contract.Authenticator, mods ...contract.ToolModule) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "any-agents-matrix-connector", Version: version.Version}, nil)
	srv.AddReceivingMiddleware(toolRefusals)
	mux := http.NewServeMux()
	for _, m := range mods {
		m.Register(srv, mux)
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.Handle("/mcp", mcpHandler)
	// Every path goes through the authentication, before any module code runs and before a body is
	// read, and so does a path that nobody registered: without a login it is 401, not 404.
	return authenticated(auth, mux)
}

const needsAuthorization = "this request needs an Authorization header; any value works from the agent's shell because the gateway replaces it\n"

// authenticated runs next with the caller in the context of the request. It never reads or
// limits the body: a module sets its own limit.
func authenticated(auth contract.Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := auth.Authenticate(r)
		switch {
		case errors.Is(err, contract.ErrUnauthenticated):
			w.Header().Set("WWW-Authenticate", "Bearer")
			if r.URL.Path == "/mcp" {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
			} else {
				http.Error(w, needsAuthorization, http.StatusUnauthorized)
			}
		case err != nil:
			slog.Warn("tool caller could not be checked", slog.String("error_kind", failure(err)))
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			next.ServeHTTP(w, r.WithContext(contract.WithCaller(r.Context(), caller)))
		}
	})
}

// toolRefusals makes the refusal of a tool, a *contract.ToolError, an error result whose text is
// {"code", "message", ...details} as JSON, and refuses a tool call without a caller.
func toolRefusals(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		if _, ok := contract.CallerFrom(ctx); !ok {
			return nil, contract.ErrUnauthenticated
		}
		res, err := callRecovered(ctx, method, req, next)
		result, ok := res.(*mcp.CallToolResult)
		if err != nil || !ok || result == nil {
			return res, err
		}
		var te *contract.ToolError
		if errors.As(result.GetError(), &te) {
			fields := map[string]any{"code": te.Code, "message": te.Message}
			for k, v := range te.Details {
				fields[k] = v
			}
			text, _ := json.Marshal(fields)
			result.Content = []mcp.Content{&mcp.TextContent{Text: string(text)}}
			result.IsError = true
		}
		return result, nil
	}
}

// internalCode is what an agent sees of every failure that is not a refusal of a tool: nothing
// of the cause, which can hold ids, text or the answer of another system.
const internalCode = "internal"

// internalError is the answer for an error that is not a *contract.ToolError.
func internalError() *contract.ToolError {
	return &contract.ToolError{Code: internalCode, Message: "the tool failed; nothing was done that can be reported, try again later"}
}

// failure names an error for the log without its text: the SQLSTATE of a database error, the
// type of any other. The text of an error can hold what the agent or another system sent.
func failure(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return "sqlstate " + pg.Code
	}
	return fmt.Sprintf("%T", err)
}

// Guard wraps the handler of a tool so that an error that is not a *contract.ToolError reaches
// the agent as the code "internal" without details, with the operation and the kind of the error
// in the log, and so that a panic gives the same answer and does not end the process. Every
// module registers its tools through it.
func Guard[In, Out any](op string, h mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (res *mcp.CallToolResult, out Out, err error) {
		defer func() {
			if p := recover(); p != nil {
				slog.Error("tool panicked", slog.String("op", op), slog.String("panic", fmt.Sprintf("%T", p)))
				res, out, err = nil, *new(Out), internalError()
			}
		}()
		res, out, err = h(ctx, req, in)
		var te *contract.ToolError
		if err != nil && !errors.As(err, &te) {
			slog.Error("tool failed", slog.String("op", op), slog.String("error_kind", failure(err)))
			return nil, *new(Out), internalError()
		}
		return res, out, err
	}
}

// callRecovered runs the next handler and turns a panic into the internal error result: the SDK
// does not recover a panic of a tool, and the process would end.
func callRecovered(ctx context.Context, method string, req mcp.Request, next mcp.MethodHandler) (res mcp.Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("tool panicked", slog.String("op", method), slog.String("panic", fmt.Sprintf("%T", p)))
			res, err = &mcp.CallToolResult{
				IsError: true,
				Content: []mcp.Content{&mcp.TextContent{Text: `{"code":"internal","message":"` + internalError().Message + `"}`}},
			}, nil
		}
	}()
	return next(ctx, method, req)
}
