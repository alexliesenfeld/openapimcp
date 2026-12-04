package goapitomcp

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
)

// Config controls how an OpenAPI document is exposed as an MCP server.
type Config struct {
	Spec        io.Reader
	SpecBaseURI *url.URL
	RefRoot     string
	RefFS       fs.FS
	// ReadRemoteRef resolves HTTP(S) references at catalog load time. The
	// caller controls allowed origins, credentials and download limits.
	ReadRemoteRef       func(context.Context, *url.URL) ([]byte, error)
	Name                string
	Version             string
	ToolNamePrefix      string
	Filter              *OperationFilter
	BaseURL             *url.URL
	HTTPClient          *http.Client
	StaticHeaders       http.Header
	ForwardHeaders      []string
	UseSecurityDefaults bool
	SkipValidation      bool
	// SkipResponseDocumentation leaves the response field documentation out of
	// tool descriptions. The output schema still describes the response. Use it
	// when the tools go to a model whose context is limited: the documentation
	// is often most of a description's length.
	SkipResponseDocumentation bool
	// SkipSchemaExtensions leaves OpenAPI's specification extensions, the
	// "x-" keywords such as x-enumDescriptions, out of the tools' input and
	// output schemas. They are not JSON Schema, and an extension that describes
	// each value of a long enum can be most of a schema's length. Use it when
	// the tools go to a model whose context is limited.
	SkipSchemaExtensions bool
	BeforeRequest        func(context.Context, OperationContext, *http.Request) error
	Logger               *slog.Logger
	// APIHandler dispatches MCP calls directly to the application HTTP handler.
	APIHandler http.Handler
	// DisableToolEnforcement publishes effective tool definitions while using
	// the REST contract for calls and passing upstream response bodies through.
	DisableToolEnforcement bool
}

// OperationContext describes the OpenAPI operation behind an MCP tool call.
type OperationContext struct {
	ToolName    string
	OperationID string
	Method      string
	Path        string
}
