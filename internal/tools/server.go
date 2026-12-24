// Package tools is the MCP server the agents call.
package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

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
