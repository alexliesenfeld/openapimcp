package goapitomcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const projectedSpec = `
openapi: 3.0.3
info: {title: Projection, version: "1"}
components:
  schemas:
    Record:
      type: object
      required: [name, internal]
      properties:
        name: {type: string}
        internal: {type: string}
    Mode: {type: string, enum: [normal, restricted]}
paths:
  /records:
    post:
      operationId: records
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json'].schema.properties.mode.enum[?@ == 'restricted']"
              remove: true
            - target: "$.requestBody.content['application/json'].schema.properties.internal"
              remove: true
            - target: "$.responses['200'].content['application/json'].schema.properties.records.items.properties.internal"
              remove: true
            - target: "$.responses['200'].content['application/json'].schema.properties.mode.enum[?@ == 'restricted']"
              remove: true
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              properties:
                mode: {$ref: '#/components/schemas/Mode'}
                internal: {type: string}
      responses:
        '200':
          description: records
          content:
            application/json:
              schema:
                type: object
                properties:
                  records:
                    type: array
                    items: {$ref: '#/components/schemas/Record'}
                  mode: {$ref: '#/components/schemas/Mode'}
                  owner: {$ref: '#/components/schemas/Record'}
`

func TestToolProjectionAtMCPBoundary(t *testing.T) {
	ctx := context.Background()
	for _, remote := range []bool{false, true} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("remote=%t/disabled=%t", remote, disabled), func(t *testing.T) {
				calls := 0
				mode := "normal"
				api := MCPValidationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"mode":%q,"records":[{"name":"a","internal":"private-1","extra":3},{"name":"b","internal":"private-2"}],"owner":{"name":"owner","internal":"allowed"}}`, mode)
				}))
				cfg := Config{Spec: strings.NewReader(projectedSpec), DisableToolEnforcement: disabled}
				if remote {
					upstream := httptest.NewServer(api)
					defer upstream.Close()
					cfg.BaseURL = mustParseURL(t, upstream.URL)
				} else {
					cfg.APIHandler = api
				}
				handler, err := NewHandler(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewServer(handler)
				defer server.Close()
				client := connectMCP(t, ctx, server.URL)
				defer client.Close()
				list, err := client.ListTools(ctx, nil)
				if err != nil || len(list.Tools) != 1 {
					t.Fatalf("tools = %v, %v", list, err)
				}
				input, _ := json.Marshal(list.Tools[0].InputSchema)
				if strings.Contains(string(input), "restricted") || strings.Contains(string(input), "internal") {
					t.Fatalf("input = %s", input)
				}
				output := list.Tools[0].OutputSchema.(map[string]any)
				schema := output["properties"].(map[string]any)["body"].(map[string]any)["properties"].(map[string]any)["records"]
				schemaJSON, _ := json.Marshal(schema)
				if strings.Contains(string(schemaJSON), "internal") {
					t.Fatalf("records schema = %s", schemaJSON)
				}
				call := func(body map[string]any) *mcp.CallToolResult {
					t.Helper()
					result, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "records", Arguments: map[string]any{"body": body}})
					if err != nil {
						t.Fatal(err)
					}
					return result
				}
				for _, body := range []map[string]any{{"mode": "restricted"}, {"internal": "blocked"}} {
					got := call(body)
					if got.IsError == disabled {
						t.Fatalf("request %v, result %v", body, got.Content)
					}
				}
				if !disabled && calls != 0 || disabled && calls != 2 {
					t.Fatalf("API calls = %d", calls)
				}
				got := call(map[string]any{"mode": "normal"})
				if got.IsError {
					t.Fatalf("valid result = %v", got.Content)
				}
				wire, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(wire), "private-") != disabled {
					t.Fatalf("wire result = %s", wire)
				}
				var text toolPayload
				if err := json.Unmarshal([]byte(got.Content[0].(*mcp.TextContent).Text), &text); err != nil {
					t.Fatal(err)
				}
				structured := got.StructuredContent.(map[string]any)["body"]
				if !reflect.DeepEqual(text.Body, structured) {
					t.Fatalf("text %v differs from structured %v", text.Body, structured)
				}
				object := structured.(map[string]any)
				if object["owner"].(map[string]any)["internal"] != "allowed" || object["records"].([]any)[0].(map[string]any)["extra"] != float64(3) {
					t.Fatalf("unrelated field lost: %v", object)
				}
				mode = "restricted"
				got = call(map[string]any{"mode": "normal"})
				if disabled && got.IsError || !disabled && !got.IsError {
					t.Fatalf("response enum: %v", got)
				}
				if !disabled {
					assertToolErrorContains(t, got, "enum")
				}
				direct := httptest.NewRecorder()
				api.ServeHTTP(direct, httptest.NewRequest("POST", "/records", nil))
				if !strings.Contains(direct.Body.String(), "private-1") {
					t.Fatalf("REST body = %s", direct.Body.String())
				}
			})
		}
	}
}

func TestProjectionAcrossSchemaKeywords(t *testing.T) {
	const record = `{"type":"object","properties":{"secret":{"type":"string"},"title":{"type":"string"}}}`
	const variant = `{"type":"object","required":["kind"],"properties":{"kind":{"const":"private"},"secret":{"type":"string"}}}`
	for _, test := range []struct{ name, schema, target, upstream, want string }{
		{"tuple", `{"type":"array","prefixItems":[` + record + `],"items":` + record + `}`, ".prefixItems[*].properties.secret",
			`[{"secret":"first"},{"secret":"second"}]`, `[{},{"secret":"second"}]`},
		{"pattern dictionary", `{"patternProperties":{"^sensor":` + record + `}}`, ".patternProperties[*].properties.secret",
			`{"sensor1":{"secret":"a"},"sensor2":{"secret":"b"},"owner":{"secret":"c"}}`, `{"sensor1":{},"sensor2":{},"owner":{"secret":"c"}}`},
		{"additional properties", `{"properties":{"owner":{}},"additionalProperties":` + record + `}`, ".additionalProperties.properties.secret",
			`{"sensor1":{"secret":"a"},"owner":{"secret":"b"}}`, `{"sensor1":{},"owner":{"secret":"b"}}`},
		{"alternatives", `{"items":{"oneOf":[` + variant + `,{"required":["kind"],"properties":{"kind":{"const":"public"}}}]}}`, ".items.oneOf[0].properties.secret",
			`[{"kind":"private","secret":"a"},{"kind":"public","secret":"b"}]`, `[{"kind":"private"},{"kind":"public","secret":"b"}]`},
		{"conditional", `{"items":{"if":{"properties":{"kind":{"const":"private"}}},"then":` + record + `}}`, ".items.then.properties.secret",
			`[{"kind":"private","secret":"a"},{"kind":"public","secret":"b"}]`, `[{"kind":"private"},{"kind":"public","secret":"b"}]`},
		{"contains", `{"type":"array","contains":` + variant + `}`, ".contains.properties.secret",
			`[{"kind":"private","secret":"a"},{"kind":"public","secret":"b"}]`, `[{"kind":"private"},{"kind":"public","secret":"b"}]`},
		{"unevaluated", `{"allOf":[{"properties":{"owner":{}}}],"unevaluatedProperties":` + record + `}`, ".unevaluatedProperties.properties.secret",
			`{"sensor1":{"secret":"a"},"owner":{"secret":"b"}}`, `{"sensor1":{},"owner":{"secret":"b"}}`},
		{"dependent schema", `{"dependentSchemas":{"title":` + record + `}}`, ".dependentSchemas.title.properties.secret",
			`{"title":"t","secret":"a"}`, `{"title":"t"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := fmt.Sprintf(`openapi: 3.1.0
info: {title: Projection, version: "1"}
paths:
  /data:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json'].schema"
              update: {const: enabled}
            - target: "$.responses['200'].content['application/json'].schema%s"
              remove: true
            - target: "$..absent"
              remove: true
      requestBody:
        required: true
        content: {application/json: {schema: {type: string}}}
      responses:
        '200':
          description: records
          content:
            application/json:
              schema: %s
`, test.target, test.schema)
			calls := 0
			api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, test.upstream)
			})
			ctx := context.Background()
			catalog, err := LoadCatalog(ctx, Config{Spec: strings.NewReader(spec), APIHandler: api})
			if err != nil {
				t.Fatal(err)
			}
			call := func(args string) *mcp.CallToolResult {
				t.Helper()
				result, err := catalog.callOperation(ctx, catalog.Operations[0], rawCallRequest(args))
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			assertToolErrorContains(t, call(`{"body":"disabled"}`), "const")
			if calls != 0 {
				t.Fatal("invalid const reached API")
			}
			result := call(`{"body":"enabled"}`)
			payload := decodePayload(t, result)
			if result.IsError {
				t.Fatal(payload.Body)
			}
			var want any
			if err := json.Unmarshal([]byte(test.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(payload.Body, want) {
				t.Fatalf("got %#v, want %#v", payload.Body, want)
			}
		})
	}
}
