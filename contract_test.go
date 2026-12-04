package goapitomcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestExternalOperationOverlayAndPublishedRecursion(t *testing.T) {
	const document = `openapi: 3.0.4
info: {title: external, version: "1"}
paths:
  /tree: {$ref: 'routes/tree.yaml'}
`
	files := map[string]string{
		"/routes/tree.yaml": `
post:
  x-mcp:
    tool: true
    overlay:
      actions:
        - target: "$.parameters[?@.required == false].required"
          update: true
        - target: "$.requestBody.content['application/json'].schema.properties.mode.enum[?@ == 'hidden']"
          remove: true
        - target: "$.responses['200'].content['application/json'].schema.properties['a/b~c']"
          remove: true
        - target: "$.responses['201'].content['application/json']"
          update: {schema: {$ref: 'created.yaml'}}
  parameters: [{in: query, name: q, required: false, schema: {type: string}}]
  requestBody: {$ref: '../components/body.yaml'}
  responses:
    '200': {$ref: '../components/response.yaml'}
    '201': {description: string, content: {application/json: {}}}
`,
		"/components/body.yaml":     "required: true\ncontent: {application/json: {schema: {$ref: 'node.yaml'}}}",
		"/components/response.yaml": "description: tree\ncontent: {application/json: {schema: {$ref: 'node.yaml'}}}",
		"/components/node.yaml": `
type: object
required: [mode]
properties:
  mode: {type: string, enum: [ok, hidden]}
  a/b~c: {type: string}
  children: {type: object, additionalProperties: {$ref: 'node.yaml'}}
`,
		"/routes/created.yaml": "type: string\nenum: [created]",
	}
	ctx := context.Background()
	cfg := Config{Spec: strings.NewReader(document), SpecBaseURI: mustParseURL(t, "https://spec.example/api.yaml"),
		ReadRemoteRef: func(_ context.Context, uri *url.URL) ([]byte, error) {
			if data, ok := files[uri.Path]; ok && uri.Host == "spec.example" {
				return []byte(data), nil
			}
			return nil, fmt.Errorf("unknown reference %s", uri)
		},
		APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"mode":"ok","a/b~c":"private","children":{"one":{"mode":"ok","a/b~c":"private"}}}`)
		})}
	catalog, err := LoadCatalog(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	op := catalog.Operations[0]
	checkSchema := func(schema map[string]any, valid, invalid string) {
		t.Helper()
		c := jsonschema.NewCompiler()
		const uri = "urn:test:tool"
		wire, err := json.Marshal(schema)
		if err != nil {
			t.Fatal(err)
		}
		var document any
		if err := decodeJSONValue(wire, &document); err != nil {
			t.Fatal(err)
		}
		if err := c.AddResource(uri, document); err != nil {
			t.Fatal(err)
		}
		compiled, err := c.Compile(uri)
		if err != nil {
			t.Fatal(err)
		}
		for i, raw := range []string{valid, invalid} {
			var v any
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				t.Fatal(err)
			}
			if err := compiled.Validate(v); (err == nil) != (i == 0) {
				t.Fatalf("published schema for %s: %v", raw, err)
			}
		}
	}
	valid := `{"query":{"q":"q"},"body":{"mode":"ok","children":{"one":{"mode":"ok"}}}}`
	invalid := strings.Replace(valid, `"one":{"mode":"ok"}`, `"one":{"mode":"hidden"}`, 1)
	checkSchema(op.InputSchema, valid, invalid)
	checkSchema(op.OutputSchema, `{"status":201,"body":"created"}`, `{"status":200,"body":{"mode":"ok","children":{"one":{}}}}`)
	for _, data := range []string{invalid, `{"body":{"mode":"ok"}}`} {
		if got, _ := catalog.callOperation(ctx, op, rawCallRequest(data)); !got.IsError {
			t.Fatalf("accepted %s", data)
		}
	}
	got, err := catalog.callOperation(ctx, op, rawCallRequest(valid))
	body, _ := json.Marshal(got)
	if err != nil || got.IsError || strings.Contains(string(body), "private") || !strings.Contains(string(body), "children") {
		t.Fatalf("response %s, error %v", body, err)
	}
}

func TestOpenAPI30ValidationKeywords(t *testing.T) {
	for _, tt := range []struct{ name, schema, valid, invalid string }{
		{"exclusive bounds", "{type: number, minimum: 0, exclusiveMinimum: true, maximum: 3, exclusiveMaximum: true, multipleOf: 0.5}", "2.5", "3"},
		{"enum with nullable", "{type: string, nullable: true, enum: [ok]}", `"ok"`, "null"},
		{"nullable type", "{type: string, nullable: true}", "null", "7"},
		{"not empty schema", "{anyOf: [{type: string}, {not: {}}]}", `""`, "7"},
		{"composed sibling constraint", "{type: string, minLength: 2, pattern: '^a', anyOf: [{type: string}]}", `"ab"`, `"b"`},
		{"array", "{type: array, minItems: 1, maxItems: 2, uniqueItems: true, items: {type: integer}}", "[1,2]", "[1,1]"},
		{"map", "{type: object, minProperties: 1, maxProperties: 2, additionalProperties: {type: boolean}}", `{"a":true}`, `{"a":1}`},
		{"float32 range", "{type: number, format: float}", "3e38", "4e38"},
		{"date", "{type: string, format: date}", `"2024-02-29"`, `"2025-02-29"`},
		{"int64", "{type: integer, format: int64}", "9223372036854775807", "9223372036854775808"},
		{"readOnly request", "{type: object, required: [count], properties: {count: {type: integer, readOnly: true}}}", "{}", `{"count":1}`},
		{"oneOf with discriminator", "{type: object, required: [kind], properties: {kind: {type: string}}, discriminator: {propertyName: kind}, oneOf: [{required: [a]}, {required: [b]}]}", `{"kind":"a","a":true}`, `{"kind":"a","a":true,"b":true}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			document := `openapi: 3.0.4
info: {title: constraints, version: "1"}
paths:
  /check:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json'].schema"
              update: ` + tt.schema + `
      requestBody: {required: true, content: {application/json: {schema: {}}}}
      responses: {'204': {description: Done}}
`
			calls := 0
			cfg := Config{Spec: strings.NewReader(document), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				body, err := io.ReadAll(r.Body)
				if err != nil || (tt.name == "int64" && string(body) != tt.valid) {
					t.Fatalf("forwarded %s, error %v", body, err)
				}
				w.WriteHeader(204)
			})}
			catalog, err := LoadCatalog(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			for i, val := range []string{tt.valid, tt.invalid} {
				result, err := catalog.callOperation(context.Background(), catalog.Operations[0], rawCallRequest(`{"body":`+val+"}"))
				if err != nil || result.IsError != (i == 1) {
					t.Fatalf("body %s: %v %v", val, decodePayload(t, result), err)
				}
			}
			if calls != 1 {
				t.Fatalf("handler called %d times", calls)
			}
		})
	}
}

func TestOverlayCopyCarriesFieldFiltering(t *testing.T) {
	const spec = `openapi: 3.0.4
info: {title: copying, version: "1"}
paths:
  /copy:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json'].schema.properties.private"
              remove: true
            - target: "$.requestBody.content['application/json'].schema.properties.id.enum[0]"
              update: "1"
            - target: "$.responses['200'].content['application/json'].schema"
              copy: "$.requestBody.content['application/json'].schema"
      requestBody:
        content:
          application/json:
            schema: {type: object, properties: {id: {enum: [1]}, private: {type: string}}}
      responses:
        '200': {description: Result, content: {application/json: {schema: {}}}}
`
	c := Config{Spec: strings.NewReader(spec), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"1","private":"hidden","other":true}`)
	})}
	catalog, err := LoadCatalog(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	result, err := catalog.callOperation(context.Background(), catalog.Operations[0], rawCallRequest(`{"body":{"id":"1"}}`))
	data, _ := json.Marshal(result)
	if err != nil || result.IsError || strings.Contains(string(data), "hidden") || !strings.Contains(string(data), "other") {
		t.Fatalf("response %s, error %v", data, err)
	}
}

func TestOpaqueResponseCannotExposeRemovedProperties(t *testing.T) {
	spec := `openapi: 3.0.4
info: {title: XML, version: "1"}
paths:
  /data:
    get:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.responses['200'].content['application/xml'].schema.properties.private"
              remove: true
      responses:
        '200':
          description: data
          content:
            application/xml: {schema: {properties: {private: {type: string}}}}
`
	c, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(spec), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, "<private>secret</private>")
	})})
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest("{}"))
	raw, _ := json.Marshal(out)
	if err != nil || !out.IsError || strings.Contains(string(raw), "secret") {
		t.Fatalf("response %s, error %v", raw, err)
	}
}

func TestToolMediaAndServerOverrides(t *testing.T) {
	const document = `openapi: 3.0.4
info: {title: upload, version: "1"}
servers: [{url: /base}]
paths:
  /form/{coords}:
    servers: [{url: /path}]
    post:
      servers: [{url: '/{stage}', variables: {stage: {default: original}}}]
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.servers[0].variables.stage.default"
              update: effective
            - target: "$.requestBody.content['multipart/form-data'].schema.properties.mode.enum[?@ == 'hidden']"
              remove: true
      parameters:
        - {in: path, name: coords, required: true, style: matrix, explode: true, schema: {type: object, additionalProperties: {type: string}}}
        - {in: query, name: filter, style: deepObject, explode: true, allowReserved: true, schema: {type: object, properties: {key: {type: string}}}}
      requestBody:
        required: true
        content:
          multipart/form-data:
            schema:
              type: object
              properties:
                mode: {type: string, enum: [ok, hidden]}
                file: {type: string, format: binary}
                records: {type: array, items: {type: object, properties: {id: {type: integer}}}}
            encoding:
              file: {contentType: application/octet-stream, headers: {X-Token: {schema: {type: string, enum: [test], default: test}}}}
      responses: {'204': {description: OK}}
`
	for _, disabled := range []bool{false, true} {
		calls := 0
		cfg := Config{Spec: strings.NewReader(document), DisableToolEnforcement: disabled, APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			prefix := "/effective"
			if disabled {
				prefix = "/original"
			}
			if r.URL.EscapedPath() != prefix+"/form/;x=a%2Fb" || r.URL.RawQuery != "filter%5Bkey%5D=a/b" {
				t.Errorf("request target %s", r.URL)
			}
			reader, err := r.MultipartReader()
			if err != nil {
				t.Fatal(err)
			}
			parts := map[string][]string{}
			for {
				part, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(part)
				if err != nil {
					t.Fatal(err)
				}
				parts[part.FormName()] = append(parts[part.FormName()], string(data))
				if part.FormName() == "file" && part.Header.Get("X-Token") != "test" {
					t.Error("missing documented part header")
				}
			}
			if strings.Join(parts["records"], ",") != `{"id":1},{"id":2}` || strings.Join(parts["file"], "") != "\x00\xff" {
				t.Errorf("multipart fields %v", parts)
			}
			w.WriteHeader(204)
		})}
		c, err := LoadCatalog(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"ok", "hidden"} {
			raw := `{"path":{"coords":{"x":"a/b"}},"query":{"filter":{"key":"a/b"}},"body":{"mode":"` + mode + `","file":"AP8=","records":[{"id":1},{"id":2}]}}`
			res, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest(raw))
			if err != nil || res.IsError != (mode == "hidden" && !disabled) {
				t.Fatalf("mode %s, disabled %t: %v %v", mode, disabled, decodePayload(t, res), err)
			}
		}
		if calls != 1 && !disabled || calls != 2 && disabled {
			t.Fatalf("calls %d", calls)
		}
	}
}

func TestAdditionalOperationOverlay(t *testing.T) {
	const spec = `openapi: 3.2.0
info: {title: Custom methods, version: "1"}
paths:
  /item:
    additionalOperations:
      custom:
        x-mcp:
          tool: true
          overlay:
            actions:
              - target: "$.responses['200'].content['application/json'].schema.properties.secret"
                remove: true
        responses:
          '200': {description: ok, content: {application/json: {schema: {type: object, properties: {secret: {type: string}}}}}}
`
	c, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(spec), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "custom" {
			t.Errorf("method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"secret":"private","id":1}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Operations) != 1 {
		t.Fatalf("operations %d", len(c.Operations))
	}
	got, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest("{}"))
	data, _ := json.Marshal(got)
	if err != nil || got.IsError || strings.Contains(string(data), "private") || !strings.Contains(string(data), "id") {
		t.Fatalf("response %s, error %v", data, err)
	}
}

func TestOverlayReferenceToAnotherOperation(t *testing.T) {
	const document = `openapi: 3.0.4
info: {title: Paths, version: "1"}
paths:
  /one:
    post:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.requestBody.content['application/json']"
              update: {schema: {$ref: '#/paths/~1two/get/responses/200/content/application~1json/schema'}}
      requestBody: {content: {application/json: {}}}
      responses: {'204': {description: OK}}
  /two:
    get:
      responses: {'200': {description: OK, content: {application/json: {schema: {type: string, enum: [ok]}}}}}
`
	cfg := Config{Spec: strings.NewReader(document), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })}
	c, err := LoadCatalog(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Operations) != 1 {
		t.Fatalf("catalog has %d tools", len(c.Operations))
	}
	for _, value := range []string{"ok", "restricted"} {
		result, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest(`{"body":"`+value+`"}`))
		if err != nil || result.IsError != (value != "ok") {
			t.Fatalf("value %s, error %v, result %v", value, err, decodePayload(t, result))
		}
	}
}

func TestDeepObjectFormResponseFiltersNestedWireKeys(t *testing.T) {
	const document = `openapi: 3.0.4
info: {title: Forms, version: "1"}
paths:
  /form:
    get:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.responses['200'].content['application/x-www-form-urlencoded'].schema.properties.group.properties.secret"
              remove: true
      responses:
        '200':
          description: form
          content:
            application/x-www-form-urlencoded:
              schema:
                type: object
                properties:
                  group: {type: object, properties: {public: {type: string}, secret: {type: string}}}
              encoding: {group: {style: deepObject, explode: true}}
`
	cfg := Config{Spec: strings.NewReader(document), APIHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
		io.WriteString(w, "group%5Bpublic%5D=visible&group%5Bsecret%5D=private")
	})}
	c, err := LoadCatalog(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest("{}"))
	data, _ := json.Marshal(got)
	if err != nil || got.IsError || strings.Contains(string(data), "private") || !strings.Contains(string(data), "visible") {
		t.Fatalf("response %s, error %v", data, err)
	}
}

func TestForwardedIntegerUsesExactToolBounds(t *testing.T) {
	const document = `openapi: 3.0.4
info: {title: Limits, version: "1"}
paths:
  /check:
    get:
      x-mcp:
        tool: true
        overlay:
          actions:
            - target: "$.parameters[0].schema"
              update: {format: int64}
      parameters: [{in: header, name: X-Count, required: true, schema: {type: integer}}]
      responses: {'204': {description: OK}}
`
	for _, value := range []string{"9223372036854775807", "9223372036854775808"} {
		called := false
		c, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(document), StaticHeaders: http.Header{"X-Count": {value}}, APIHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(204) })})
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.callOperation(context.Background(), c.Operations[0], rawCallRequest("{}"))
		wantCall := value == "9223372036854775807"
		if err != nil || called != wantCall || res.IsError == wantCall {
			t.Fatalf("header %s, called %t, result %v, error %v", value, called, decodePayload(t, res), err)
		}
	}
}
