package goapitomcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const scopedToolSpec = `
openapi: 3.0.3
info: {title: Heating, version: "1"}
components:
  parameters:
    system:
      name: heatingSystemId
      in: query
      schema: {type: string}
  schemas:
    Slug: {type: string, enum: [temperature, some-slug]}
    Result: {type: array, items: {type: string}}
paths:
  /points/{dataPointSlug}:
    parameters:
      - {$ref: '#/components/parameters/system'}
      - in: path
        required: true
        name: dataPointSlug
        schema: {$ref: '#/components/schemas/Slug'}
    post:
      operationId: edit
      responses:
        '202': {description: accepted}
        '200':
          description: results
          content:
            application/json:
              schema: {$ref: '#/components/schemas/Result'}
      x-mcp:
        tool: true
        maxResponseBytes: 4096
        overlay:
          actions:
            - target: "$.parameters[?@.name == 'heatingSystemId']"
              update: {required: true}
            - target: "$.parameters[?@.name == 'dataPointSlug'].schema.enum[?@ == 'some-slug']"
              remove: true
            - target: "$.responses['200'].content['application/json'].schema"
              update: {maxItems: 1}
    get:
      operationId: read
      x-mcp: {tool: true}
      responses:
        '200': {description: ok}
  /private:
    get:
      operationId: private
      responses:
        '200': {description: ok}
    post:
      operationId: disabled
      x-mcp: {tool: false}
      responses:
        '200': {description: ok}
`

func TestOperationScopedMCPValidation(t *testing.T) {
	ctx := context.Background()
	calls := 0
	status := http.StatusOK
	body := `["ok"]`
	api := MCPValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	handler, err := NewHandler(ctx, Config{Spec: strings.NewReader(scopedToolSpec), APIHandler: api})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client := connectMCP(t, ctx, server.URL)
	defer client.Close()
	list, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != 2 {
		t.Fatalf("tools = %v", list.Tools)
	}
	for _, tool := range list.Tools {
		input, _ := json.Marshal(tool.InputSchema)
		output, _ := json.Marshal(tool.OutputSchema)
		switch tool.Name {
		case "edit":
			if strings.Contains(string(input), "some-slug") || !strings.Contains(string(input), `"required":["heatingSystemId"]`) || !strings.Contains(string(output), `"maxItems":1`) {
				t.Fatalf("edit schemas = %s, %s", input, output)
			}
		case "read":
			if !strings.Contains(string(input), "some-slug") || strings.Contains(string(input), `"required":["heatingSystemId"]`) {
				t.Fatalf("read schema = %s", input)
			}
		default:
			t.Fatalf("unexpected tool %q", tool.Name)
		}
	}
	call := func(slug string, query map[string]any) *mcp.CallToolResult {
		t.Helper()
		args := map[string]any{"path": map[string]any{"dataPointSlug": slug}}
		if query != nil {
			args["query"] = query
		}
		result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "edit", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	query := map[string]any{"heatingSystemId": "system"}
	assertToolErrorContains(t, call("temperature", nil), "required")
	assertToolErrorContains(t, call("some-slug", query), "enum")
	if calls != 0 {
		t.Fatalf("invalid requests reached API %d times", calls)
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest("POST", "/points/some-slug", nil))
	if calls != 1 || rec.Body.String() != body {
		t.Fatal("ordinary REST request was intercepted")
	}
	if got := call("temperature", query); got.IsError {
		t.Fatalf("valid tool call = %v", got.Content)
	}
	body = `["ok","private excess item"]`
	got := call("temperature", query)
	assertToolErrorContains(t, got, "maxItems")
	if strings.Contains(fmt.Sprint(decodePayload(t, got).Body), "private excess item") {
		t.Fatal("invalid data returned to caller")
	}
	body = strings.Repeat("x", 4097)
	assertToolErrorContains(t, call("temperature", query), "4096 byte limit")
	body = `["` + strings.Repeat("a", 3000) + `"]`
	assertToolErrorContains(t, call("temperature", query), "MCP result exceeds")
	status = http.StatusAccepted
	body = ""
	if got := call("temperature", query); got.IsError || decodePayload(t, got).Status != 202 {
		t.Fatalf("empty 202 = %v", got)
	}
}

func TestMCPValidationMiddlewareOrdinaryRequest(t *testing.T) {
	req := httptest.NewRequest("GET", "/rest", nil)
	req.Header.Set("X-MCP", "true")
	rec := httptest.NewRecorder()
	handler := MCPValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r != req || w != rec {
			t.Fatal("ordinary request or writer was wrapped")
		}
	}))
	if allocs := testing.AllocsPerRun(1000, func() { handler.ServeHTTP(rec, req) }); allocs != 0 {
		t.Fatalf("ordinary REST middleware allocations = %g", allocs)
	}
}

func TestInvalidToolConfiguration(t *testing.T) {
	for _, test := range []struct{ name, from, to string }{
		{"invalid JSONPath", "$.parameters[?@.name", "$.[invalid[?@.name"},
		{"empty enum", "enum: [temperature, some-slug]", "enum: [some-slug]"},
		{"negative limit", "maxResponseBytes: 4096", "maxResponseBytes: -1"},
		{"unsupported Overlay version", "overlay:\n          actions:", "overlay:\n          overlay: 1.2.0\n          actions:"},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := strings.ReplaceAll(scopedToolSpec, test.from, test.to)
			_, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(spec)})
			if err == nil || !strings.Contains(err.Error(), "POST /points/{dataPointSlug}") {
				t.Fatalf("load error = %v", err)
			}
		})
	}
}

func TestOverlayValidatesRecursiveRequest(t *testing.T) {
	const spec = `
openapi: 3.0.3
info: {title: tree, version: "1"}
components:
  schemas:
    Node:
      type: object
      properties:
        value: {type: string}
        child: {$ref: '#/components/schemas/Node'}
paths:
  /tree:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json'].schema"
              update: {required: [value]}
      requestBody:
        content:
          application/json:
            schema: {$ref: '#/components/schemas/Node'}
      responses:
        '202': {description: accepted}
`
	for _, version := range []string{"3.0.3", "3.1.0"} {
		t.Run(version, func(t *testing.T) {
			document := strings.Replace(spec, "3.0.3", version, 1)
			if version == "3.1.0" {
				document = strings.Replace(document, "value: {type: string}", "value: {const: root}", 1)
			}
			cfg := Config{Spec: strings.NewReader(document), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })}
			ctx := context.Background()
			catalog, err := LoadCatalog(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			call := func(data string) *mcp.CallToolResult {
				t.Helper()
				result, err := catalog.callOperation(ctx, catalog.Operations[0], rawCallRequest(data))
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			assertToolErrorContains(t, call(`{"body":{"value":"root","child":{}}}`), "required")
			if result := call(`{"body":{"value":"root","child":{"value":"root"}}}`); result.IsError {
				t.Fatal(decodePayload(t, result))
			}
		})
	}
}

func TestToolDiscoveryRequiresExplicitBoolean(t *testing.T) {
	for _, extension := range []string{"", "x-mcp: {}", "x-mcp: {tool: false}", "x-mcp: {Tool: true}", "x-mcp-tool: true"} {
		t.Run(extension, func(t *testing.T) {
			spec := strings.Replace(simpleGetSpec(), "x-mcp: {tool: true}", extension, 1)
			catalog, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(spec), Filter: &OperationFilter{IncludeOnlyOperationIDs: []string{"getStatus"}}})
			if err != nil || len(catalog.Operations) != 0 {
				t.Fatalf("catalog = %v, error = %v", catalog, err)
			}
		})
	}
}

func TestUnannotatedServerListsNoTools(t *testing.T) {
	ctx := context.Background()
	handler, err := NewHandler(ctx, Config{Spec: strings.NewReader(strings.Replace(simpleGetSpec(), "x-mcp: {tool: true}", "", 1))})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client := connectMCP(t, ctx, server.URL)
	defer client.Close()
	list, err := client.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 0 {
		t.Fatalf("ListTools() = %v, %v", list, err)
	}
}

func TestOutgoingOverridesUseTheToolContract(t *testing.T) {
	const spec = `openapi: 3.0.3
info: {title: overrides, version: "1"}
paths:
  /points/{slug}:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$..enum[?@ == 'blocked']"
              remove: true
            - target: "$.parameters[?@.name == 'filter'].content['application/json'].schema.properties.internal"
              remove: true
      parameters:
        - {name: slug, in: path, required: true, schema: {type: string, enum: [ok, blocked]}}
        - {name: X-Mode, in: header, schema: {type: string, enum: [ok, blocked]}}
        - name: filter
          in: query
          content:
            application/json:
              schema: {type: object, properties: {internal: {type: string}, mode: {type: string, enum: [ok, blocked]}}}
      requestBody:
        content:
          application/json: {schema: {type: string, enum: [ok, blocked]}}
      responses:
        '200':
          description: done
          headers:
            X-Mode: {required: true, schema: {type: string, enum: [ok, blocked]}}
`
	for _, test := range []struct {
		name           string
		change         func(*http.Request)
		responseHeader string
		wantCall       bool
		wantError      string
	}{
		{"allowed", nil, "ok", true, ""},
		{"header", func(r *http.Request) { r.Header.Set("X-Mode", "blocked") }, "ok", false, "header"},
		{"path", func(r *http.Request) { r.URL.Path = "/points/blocked" }, "ok", false, "path"},
		{"body", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`"blocked"`)) }, "ok", false, "enum"},
		{"content parameter", func(r *http.Request) {
			q := r.URL.Query()
			q.Set("filter", `{"mode":"blocked"}`)
			r.URL.RawQuery = q.Encode()
		}, "ok", false, "query"},
		{"removed content parameter field", func(r *http.Request) {
			q := r.URL.Query()
			q.Set("filter", `{"internal":"private"}`)
			r.URL.RawQuery = q.Encode()
		}, "ok", false, "query"},
		{"response header", nil, "blocked", true, "headers"},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			cfg := Config{Spec: strings.NewReader(spec), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				if got := r.URL.Query().Get("filter"); got != `{"mode":"ok"}` {
					t.Errorf("filter = %s", got)
				}
				w.Header().Set("X-Mode", test.responseHeader)
			})}
			if test.change != nil {
				cfg.BeforeRequest = func(_ context.Context, _ OperationContext, r *http.Request) error { test.change(r); return nil }
			}
			ctx := context.Background()
			catalog, err := LoadCatalog(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			result, err := catalog.callOperation(ctx, catalog.Operations[0], rawCallRequest(`{"path":{"slug":"ok"},"query":{"filter":{"mode":"ok"}},"body":"ok"}`))
			if err != nil {
				t.Fatal(err)
			}
			if test.wantError != "" {
				assertToolErrorContains(t, result, test.wantError)
			} else if result.IsError {
				t.Fatal(decodePayload(t, result))
			}
			if called != test.wantCall {
				t.Fatalf("API called = %v", called)
			}
		})
	}
}
