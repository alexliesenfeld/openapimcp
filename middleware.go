package goapitomcp

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpInvocationKey struct{}

type mcpInvocation struct {
	op                  *Operation
	arguments           map[string]any
	result              *mcp.CallToolResult
	response            *mcpResponse
	validateHTTP        bool
	checkBody           bool
	changedPathTemplate string
}

// MCPValidationMiddleware enforces the effective tool contract for calls
// dispatched by this package. Ordinary HTTP requests go directly to next.
func MCPValidationMiddleware(next http.Handler) http.Handler {
	if _, ok := next.(*mcpValidationHandler); ok {
		return next
	}
	return &mcpValidationHandler{next: next}
}

type mcpValidationHandler struct{ next http.Handler }

func (h *mcpValidationHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	runMCPValidationMiddleware(r, func(req *http.Request) { h.next.ServeHTTP(w, req) })
}

// Local and remote dispatch share the validation policy. Each adapter owns its
// writer and receives the request context that should reach the upstream.
func runMCPValidationMiddleware(r *http.Request, serve func(*http.Request)) {
	call, _ := r.Context().Value(mcpInvocationKey{}).(*mcpInvocation)
	if call == nil {
		serve(r)
		return
	}
	if err := call.validateArguments(r); err != nil {
		call.result = toolError(0, "text/plain", err.Error())
		return
	}
	// Dispatch owns the bounded writer until validation finishes. Retain the
	// operation in context so nested middleware can pass the call through.
	ctx := context.WithValue(r.Context(), mcpInvocationKey{}, call.op)
	serve(r.WithContext(ctx))
	call.result = call.op.validateToolResponse(r, call.response)
}
