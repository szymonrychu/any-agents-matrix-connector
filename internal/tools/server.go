// Package tools is the MCP server the agents call. Who calls is known only from the
// authenticated session; no argument of a tool names another session's room.
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/version"
)

// NewServer returns the handler of port 8080: /mcp, a stateless streamable HTTP server whose
// every request needs a caller that auth proves, and the paths of the modules. A request without
// a valid caller is 401 and reaches no tool; when auth cannot tell (kagent is down) it is 503.
func NewServer(auth contract.Authenticator, mods ...contract.ToolModule) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "kagent-matrix-connector", Version: version.Version}, nil)
	srv.AddReceivingMiddleware(toolRefusals)
	mux := http.NewServeMux()
	for _, m := range mods {
		m.Register(srv, mux)
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.Handle("/mcp", authenticated(auth, mcpHandler))
	return mux
}

// authenticated runs next with the caller in the context of the request.
func authenticated(auth contract.Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, err := auth.Authenticate(r)
		switch {
		case errors.Is(err, contract.ErrUnauthenticated):
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
		case err != nil:
			slog.Warn("tool caller could not be checked", slog.String("error", err.Error()))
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
		res, err := next(ctx, method, req)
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
