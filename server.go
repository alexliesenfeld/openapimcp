package goapitomcp

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewServer creates an MCP server populated with tools derived from the
// configured OpenAPI document.
func NewServer(ctx context.Context, cfg Config) (*mcp.Server, error) {
	catalog, err := LoadCatalog(ctx, cfg)
	if err != nil {
		return nil, err
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    catalog.Name,
		Version: catalog.Version,
	}, &mcp.ServerOptions{})

	for _, op := range catalog.Operations {
		server.AddTool(&mcp.Tool{
			Name:         op.ToolName,
			Title:        op.Title,
			Description:  op.Description,
			InputSchema:  op.InputSchema,
			OutputSchema: op.OutputSchema,
			Annotations:  toolAnnotations(op.Method, op.Title, op.labels),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return catalog.callOperation(ctx, op, req)
		})
	}

	return server, nil
}

// toolAnnotations derives a tool's annotations from its HTTP method, unless
// the operation's x-mcp sets them. An API operation works on the API's own
// data, so it is not open world unless x-mcp says so.
func toolAnnotations(method string, title string, labels toolLabels) *mcp.ToolAnnotations {
	readOnly := labelOr(labels.ReadOnly, method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions || method == "QUERY" || method == http.MethodTrace)
	destructive := labelOr(labels.Destructive, !readOnly)
	openWorld := labelOr(labels.OpenWorld, false)
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    readOnly,
		IdempotentHint:  labelOr(labels.Idempotent, readOnly || method == http.MethodPut || method == http.MethodDelete),
		OpenWorldHint:   &openWorld,
		DestructiveHint: &destructive,
	}
}

func labelOr(label *bool, fallback bool) bool {
	if label == nil {
		return fallback
	}
	return *label
}

type forwardedHeadersContextKey struct{}

// NewHandler creates a standard net/http handler that serves a Streamable HTTP
// MCP endpoint.
func NewHandler(ctx context.Context, cfg Config) (http.Handler, error) {
	server, err := NewServer(ctx, cfg)
	if err != nil {
		return nil, err
	}

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
	if len(cfg.ForwardHeaders) == 0 {
		return handler, nil
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := make(http.Header, len(cfg.ForwardHeaders))
		for _, name := range cfg.ForwardHeaders {
			values := r.Header.Values(name)
			if len(values) == 0 {
				continue
			}
			headers[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
		}
		if len(headers) > 0 {
			r = r.WithContext(context.WithValue(r.Context(), forwardedHeadersContextKey{}, headers))
		}
		handler.ServeHTTP(w, r)
	}), nil
}
