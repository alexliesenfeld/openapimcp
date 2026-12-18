# goapitomcp

`goapitomcp` exposes operations from OpenAPI 3.0, 3.1 and 3.2 documents as runtime MCP tools over a standard Go `http.Handler`.

No code generation is required: pass an OpenAPI document reader to the library, mount the returned handler wherever your application already serves HTTP, and agents can discover/call the API through MCP.

```sh
go get github.com/alexliesenfeld/openapimcp
```

## Handler Usage

```go
specFile, err := os.Open("openapi.yaml")
if err != nil {
    log.Fatal(err)
}
defer specFile.Close()

apiBase, _ := url.Parse("https://api.example.com")
mcpHandler, err := goapitomcp.NewHandler(context.Background(), goapitomcp.Config{
    Spec:        specFile,
    SpecBaseURI: &url.URL{Scheme: "file", Path: "/absolute/path/openapi.yaml"},
    BaseURL:     apiBase,
    StaticHeaders: http.Header{
        "X-Service": []string{"my-app"},
    },
    ForwardHeaders: []string{"Authorization"},
})
if err != nil {
    log.Fatal(err)
}

mux := http.NewServeMux()
mux.Handle("/mcp", mcpHandler)
log.Fatal(http.ListenAndServe(":8080", mux))
```

If your spec is on disk, the file helpers set `SpecBaseURI` automatically so
relative `$ref`s resolve from the spec directory:

```go
apiBase, _ := url.Parse("https://api.example.com")
mcpHandler, err := goapitomcp.NewHandlerFromFile(ctx, "openapi.yaml", goapitomcp.Config{
    BaseURL: apiBase,
})
```

If your spec is embedded, the FS helpers resolve relative `$ref`s from the same
filesystem:

```go
//go:embed api/*
var apiFiles embed.FS

apiBase, _ := url.Parse("https://api.example.com")
mcpHandler, err := goapitomcp.NewHandlerFromFS(ctx, apiFiles, "api/openapi.yaml", goapitomcp.Config{
    BaseURL: apiBase,
})
```

## Opting operations into MCP

Set `x-mcp.tool: true` on each HTTP method you want to expose. A document
without any marked methods produces an empty tool catalog. This also applies
when migrating an existing document or using an include-only filter.

```yaml
x-mcp:
  tool: true
  maxResponseBytes: 4096
  overlay:
    actions:
      - target: "$.parameters[?@.name == 'heatingSystemId']"
        update: {required: true}
      - target: "$.parameters[?@.name == 'dataPointSlug'].schema.enum[?@ == 'some-slug']"
        remove: true
      - target: "$.responses['200'].content['application/json'].schema.items.properties.internalNote"
        remove: true
```

Speakeasy evaluates each target as RFC 9535 JSONPath when the catalog loads.
Here `$` is a private copy of the current operation with inherited parameters,
servers, security requirements and resolved references. Actions apply in order. A valid target that matches
zero nodes has no effect, so the same action can apply to different shapes.
[OpenAPI Overlay 1.1 actions](https://spec.openapis.org/overlay/v1.1.0.html#action-object)

Tool discovery uses the resulting operation. Runtime behavior depends on what
the overlay changes.

- Removing `some-slug` from an enum rejects that input before the API runs.
  A disallowed value in a response produces a tool error with the upstream
  HTTP status and omits the rejected body.
- Removing a declared request property rejects inputs that supply it, even
  when the object allows additional properties. Removing a declared response
  property strips it from both the text and structured MCP result. In the
  example, every element of the response array loses `internalNote`. Unrelated
  fields and other uses of the same component keep their own contracts.
- Updating a description changes tool discovery. Changing a constraint such
  as `maxItems` changes which values pass validation. The middleware selects
  the response schema by actual HTTP status and media type.

These checks and field filtering are enabled by default. Set
`Config.DisableToolEnforcement` to `true` for overlaid tool definitions with
ordinary REST dispatch and unfiltered upstream data. Tool opt-in still applies.

`maxResponseBytes` bounds both the upstream body and the serialized MCP result,
including its text and structured content. The default is 10 MiB. Disabling
enforcement uses the transport's 10 MiB upstream body limit.

Each tool selects one request media type at startup, preferring JSON. For
multipart requests, pass objects as JSON, arrays as repeated parts and binary
values as base64 strings. Required custom part headers need a schema default.
Responses use the media type returned by the API. Field filtering requires a
structured representation. For an opaque body such as XML, a tool that would
have to redact a nested property returns an error without exposing the body.

An embedded overlay edits one operation. Document-wide overlays must be
applied before loading the catalog. Speakeasy's pinned Overlay package handles
versions 1.0 and 1.1. Overlay 1.2 reusable actions are unavailable. Authentication
and OAuth scope checks belong in the application's existing HTTP middleware.
The adapter does not invoke callbacks or follow OpenAPI links.

The library requires Go 1.26.7 or later.

### Sharing a REST handler

Pass the application's REST handler, including its authentication middleware,
as `Config.APIHandler` to dispatch in process. Mount the same handler for
ordinary REST clients.

```go
apiHandler := goapitomcp.MCPValidationMiddleware(restRouter)
mcpHandler, err := goapitomcp.NewHandler(ctx, goapitomcp.Config{
    Spec:       spec,
    APIHandler: apiHandler,
})
if err != nil {
    return err
}
mux.Handle("/mcp", mcpHandler)
mux.Handle("/", apiHandler)
```

MCP dispatch sets a private Go context value for the selected operation.
Ordinary REST requests pass through after one context lookup, with their
original request and response writer. With a remote upstream, the MCP proxy
performs validation locally. The marker stays in the Go process. The
[runnable example](examples/basic/main.go) shows both entry points.

### Tool annotations

Each tool carries the MCP tool annotations `readOnlyHint`,
`destructiveHint`, `idempotentHint` and `openWorldHint`. They follow from
the HTTP method, and `x-mcp` can set each of them for one operation:

```yaml
x-mcp:
  tool: true
  readOnly: false   # a GET that changes data
  openWorld: true   # an operation that reaches systems outside the API
```

| Key | Annotation | Default |
| --- | --- | --- |
| `readOnly` | `readOnlyHint` | `true` for GET, HEAD, OPTIONS, QUERY and TRACE, otherwise `false` |
| `destructive` | `destructiveHint` | the opposite of `readOnly` |
| `idempotent` | `idempotentHint` | `true` when read-only, or for PUT and DELETE |
| `openWorld` | `openWorldHint` | `false`: an operation works on the API's own data |

`destructive` and `idempotent` default from the effective `readOnly`, so
`readOnly: true` on a POST also makes it non-destructive and idempotent.
A value that is not a boolean fails catalog loading. Clients may decide on
annotations, for example whether a call needs a person's approval, so
setting `readOnly: true` on a method that writes is a decision about
permissions.


## Filtering

Use `Config.Filter` to narrow the operations marked with `x-mcp.tool: true`.
Include-only rules run first; exclude rules run second.

```go
mcpHandler, err := goapitomcp.NewHandlerFromFile(ctx, "openapi.yaml", goapitomcp.Config{
    Filter: &goapitomcp.OperationFilter{
        ExcludeInternal:     true,
        ExcludePathPatterns: []string{"/admin/*", "/internal/*"},
        ExcludeMethods:      []string{"DELETE", "PATCH"},
        ExcludeTags:         []string{"debug", "internal"},
        IncludeOnlyMethods:  []string{"GET", "POST"},
    },
})
```

Path patterns support `*` within a path segment and OpenAPI-style `{param}`
segments.

`ExcludeNonJSONResponses` removes operations whose successful response has
content but no JSON media type, such as file downloads, which an agent cannot
read as text.

## Tool Descriptions

Each tool's description ends with documentation of the response fields. For a
model with a limited context, `SkipResponseDocumentation` leaves it out; the
tool's output schema still describes the response:

```go
mcpServer, err := goapitomcp.NewServerFromFile(ctx, "openapi.yaml", goapitomcp.Config{
    SkipResponseDocumentation: true,
})
```

Tool input and output schemas inline resolved OpenAPI references. Recursive
branches use JSON Pointers into the published tool schema, so constraints
continue to apply at every depth.

The schemas keep the OpenAPI specification extensions of the document, the
`x-` keywords. They are not JSON Schema, and one that describes each value of a
long enum, such as `x-enumDescriptions`, can be most of a schema's length.
`SkipSchemaExtensions` leaves them out of the input and output schemas,
including nested schemas under OpenAPI 3.1 keywords such as `patternProperties`.

## CORS

`NewHandler` returns the raw MCP handler. Applications can keep using their
existing middleware stack, or wrap it with the built-in helper:

```go
mux.Handle("/mcp", goapitomcp.WithCORS(mcpHandler, goapitomcp.CORSOptions{
    AllowedOrigins: []string{"https://agent.example.com"},
}))
```

## Features

- Dynamic OpenAPI-to-MCP conversion at startup.
- Standard `http.Handler` and `*mcp.Server` constructors, including file and `fs.FS` helpers.
- OpenAPI 3.0, 3.1 and 3.2 document loading.
- Local multi-file `$ref` support with `SpecBaseURI`, `RefRoot`, and embedded `fs.FS` specs. HTTP(S) references require a caller-supplied `Config.ReadRemoteRef` resolver.
- Operation filtering by path, wildcard path pattern, operation ID, method, tag, `x-internal`, and non-JSON responses.
- Path, query, header and cookie parameters. Request bodies support JSON, URL-encoded forms, multipart forms, plain text and base64-encoded binary. Arguments the tool does not take are refused
  with an error that says where they belong, such as `{"query": {"search": ...}}` for a top-level `search`.
- Tool-name prefixing, response-derived output schemas, structured MCP results, and response field documentation for agents.
- Explicit forwarding of selected inbound MCP request headers to upstream API requests.
- OpenAPI security scheme metadata plus opt-in default credential application.
- Optional CORS middleware for embedded HTTP usage.
