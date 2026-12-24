// Package tools is the MCP server the agents call. The room of a call is that of the calling
// session; no argument of a tool names a room.
package tools

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/version"
)

// NewServer returns the handler of the tools: /mcp, a stateless streamable HTTP server with JSON
// answers. Every request needs the bearer token; a tool call needs a session that r finds a room
// for. The caller sets the time limits of the http.Server: they must cover the longest tool call.
func NewServer(token config.Secret, r *Resolver, mods ...contract.ToolModule) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "any-agents-matrix-connector", Version: version.Version}, nil)
	srv.AddReceivingMiddleware(toolCalls(r))
	for _, m := range mods {
		m.Register(srv)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	return authenticated(token, mux)
}

// authenticated runs next only with the right token. It decides before the body is read.
func authenticated(token config.Secret, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token.Value() == "" || subtle.ConstantTimeCompare([]byte(got), []byte(token.Value())) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// toolCalls finds the target of every tool call and puts it into the context, and makes a refusal,
// a *contract.ToolError, an error result whose text is {"code", "message", ...details} as JSON.
func toolCalls(r *Resolver) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (res mcp.Result, err error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			defer func() {
				// The SDK does not recover a panic, and the process would end.
				if p := recover(); p != nil {
					slog.Error("tool panicked", slog.String("op", method), slog.String("panic", fmt.Sprintf("%T", p)))
					res, err = refusalResult(&mcp.CallToolResult{}, internalError()), nil
				}
			}()
			var header http.Header
			if extra := req.GetExtra(); extra != nil {
				header = extra.Header
			}
			target, err := r.Target(ctx, header)
			if err != nil {
				var te *contract.ToolError
				if !errors.As(err, &te) {
					slog.Error("tool caller could not be checked", slog.String("error_kind", failure(err)))
					te = internalError()
				}
				slog.Info("tool call refused", slog.String("code", te.Code))
				return refusalResult(&mcp.CallToolResult{}, te), nil
			}
			res, err = next(contract.WithTarget(ctx, target), method, req)
			result, ok := res.(*mcp.CallToolResult)
			if err != nil || !ok || result == nil {
				return res, err
			}
			var te *contract.ToolError
			if errors.As(result.GetError(), &te) {
				slog.Info("tool call refused", slog.String("namespace", target.Namespace), slog.String("room", target.Room.Name),
					slog.String("session", target.Session), slog.String("code", te.Code))
				return refusalResult(result, te), nil
			}
			return result, nil
		}
	}
}

func refusalResult(result *mcp.CallToolResult, te *contract.ToolError) *mcp.CallToolResult {
	fields := map[string]any{"code": te.Code, "message": te.Message}
	for k, v := range te.Details {
		fields[k] = v
	}
	text, _ := json.Marshal(fields) // strings and numbers cannot fail
	result.Content = []mcp.Content{&mcp.TextContent{Text: string(text)}}
	result.IsError = true
	return result
}

// internalCode is what an agent sees of every failure that is not a refusal of a tool: nothing
// of the cause, which can hold ids, text or the answer of another system.
const internalCode = "internal"

// internalError is the answer for an error that is not a *contract.ToolError.
func internalError() *contract.ToolError {
	return &contract.ToolError{Code: internalCode, Message: "the tool failed; nothing was done that can be reported, try again later"}
}

// failure names an error for the log by its type only. The text of an error can hold what the
// agent or another system sent.
func failure(err error) string { return fmt.Sprintf("%T", err) }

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
