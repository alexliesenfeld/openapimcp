package goapitomcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const toolSchemaSpec = `
openapi: 3.0.3
info:
  title: Schema API
  version: 1.0.0
components:
  schemas:
    Status:
      type: string
      enum: [open, closed]
    Node:
      type: object
      properties:
        name:
          type: string
        children:
          type: array
          items:
            $ref: '#/components/schemas/Node'
paths:
  /tickets:
    get:
      x-mcp: {tool: true}
      operationId: listTickets
      parameters:
        - name: status
          in: query
          schema:
            type: array
            items:
              $ref: '#/components/schemas/Status'
      responses:
        '200':
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  root:
                    $ref: '#/components/schemas/Node'
  /files/{id}:
    get:
      x-mcp: {tool: true}
      operationId: downloadFile
      parameters:
        - name: id
          in: path
          required: true
          schema:
            type: string
      responses:
        '200':
          description: the file
          content:
            application/octet-stream:
              schema:
                type: string
                format: binary
        default:
          description: error
          content:
            application/json:
              schema:
                type: object
`

// A tool's schema stands on its own: no reference into the OpenAPI document,
// no null required list, and a schema that contains itself ends.
func TestLoadCatalogBuildsSelfContainedToolSchemas(t *testing.T) {
	catalog, err := LoadCatalog(context.Background(), Config{Spec: strings.NewReader(toolSchemaSpec)})
	if err != nil {
		t.Fatalf("LoadCatalog() error = %v", err)
	}

	op := findOperation(t, catalog, "GET", "/tickets")
	for name, schema := range map[string]map[string]any{"input": op.InputSchema, "output": op.OutputSchema} {
		data, err := json.Marshal(schema)
		if err != nil {
			t.Fatalf("marshal %s schema: %v", name, err)
		}
		if strings.Contains(string(data), "#/components/") {
			t.Fatalf("%s schema keeps a reference into the document: %s", name, data)
		}
		if strings.Contains(string(data), `"required":null`) {
			t.Fatalf("%s schema has a null required list: %s", name, data)
		}
	}

	query := op.InputSchema["properties"].(map[string]any)["query"].(map[string]any)
	status := query["properties"].(map[string]any)["status"].(map[string]any)
	items := status["items"].(map[string]any)
	if items["type"] != "string" || len(items["enum"].([]any)) != 2 {
		t.Fatalf("status items = %#v, want the inlined Status enum", items)
	}
}

func TestLoadCatalogSkipsResponseDocumentation(t *testing.T) {
	catalog, err := LoadCatalog(context.Background(), Config{
		Spec:                      strings.NewReader(toolSchemaSpec),
		SkipResponseDocumentation: true,
	})
	if err != nil {
		t.Fatalf("LoadCatalog() error = %v", err)
	}

	op := findOperation(t, catalog, "GET", "/tickets")
	if strings.Contains(op.Description, "Response schema") {
		t.Fatalf("description keeps the response documentation: %q", op.Description)
	}
	if op.ResponseDocumentation == "" {
		t.Fatalf("ResponseDocumentation is empty, want it kept on the operation")
	}
}

const schemaExtensionSpec = `
openapi: 3.0.3
info:
  title: Extension API
  version: 1.0.0
components:
  schemas:
    Status:
      type: string
      enum: [open, closed]
      x-enumDescriptions:
        open: The ticket waits for work.
        closed: The ticket is done.
paths:
  /tickets:
    post:
      x-mcp: {tool: true}
      operationId: createTicket
      parameters:
        - name: status
          in: query
          schema:
            $ref: '#/components/schemas/Status'
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                x-label:
                  type: string
                status:
                  $ref: '#/components/schemas/Status'
      responses:
        '200':
          description: ok
          content:
            application/json:
              schema:
                type: object
                properties:
                  status:
                    $ref: '#/components/schemas/Status'
`

// Without the option, a schema's extensions reach the tool. With it, they are
// left out of the input and output schemas at any depth, while the enum and a
// property whose name starts with "x-" stay.
func TestLoadCatalogSkipsSchemaExtensions(t *testing.T) {
	for _, skip := range []bool{false, true} {
		catalog, err := LoadCatalog(context.Background(), Config{
			Spec:                 strings.NewReader(schemaExtensionSpec),
			SkipSchemaExtensions: skip,
		})
		if err != nil {
			t.Fatalf("LoadCatalog() error = %v", err)
		}

		op := findOperation(t, catalog, "POST", "/tickets")
		for name, schema := range map[string]map[string]any{"input": op.InputSchema, "output": op.OutputSchema} {
			data, err := json.Marshal(schema)
			if err != nil {
				t.Fatalf("marshal %s schema: %v", name, err)
			}
			if got := strings.Contains(string(data), `"x-enumDescriptions"`); got == skip {
				t.Fatalf("SkipSchemaExtensions=%v: %s schema has x-enumDescriptions = %v: %s", skip, name, got, data)
			}
			if !strings.Contains(string(data), `"enum":["open","closed"]`) {
				t.Fatalf("SkipSchemaExtensions=%v: %s schema lost the enum: %s", skip, name, data)
			}
		}

		body := op.InputSchema["properties"].(map[string]any)["body"].(map[string]any)
		if _, ok := body["properties"].(map[string]any)["x-label"]; !ok {
			t.Fatalf("SkipSchemaExtensions=%v: body properties = %#v, want x-label kept", skip, body["properties"])
		}
	}
}

func TestLoadCatalogExcludesNonJSONResponses(t *testing.T) {
	catalog, err := LoadCatalog(context.Background(), Config{
		Spec:   strings.NewReader(toolSchemaSpec),
		Filter: &OperationFilter{ExcludeNonJSONResponses: true},
	})
	if err != nil {
		t.Fatalf("LoadCatalog() error = %v", err)
	}

	if len(catalog.Operations) != 1 || catalog.Operations[0].OperationID != "listTickets" {
		t.Fatalf("operations = %#v, want only listTickets", catalog.Operations)
	}
}
