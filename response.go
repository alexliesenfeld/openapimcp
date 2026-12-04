package goapitomcp

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

func buildOutputSchema(operation *openapi3.Operation, method string, format toolSchemaFormat) map[string]any {
	format.direction = responseSchema
	responseInfo := selectSuccessResponse(operation)
	description := ""
	if responseInfo.response != nil && responseInfo.response.Description != nil {
		description = *responseInfo.response.Description
	}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"status": map[string]any{
				"type":        "integer",
				"description": "HTTP response status code.",
			},
			"contentType": map[string]any{
				"type":        "string",
				"description": "HTTP response Content-Type header.",
			},
			"body": successfulBodySchema(operation.Responses, method, format),
		},
		"required": []string{"status", "body"},
	}
	if description != "" {
		schema["description"] = description
	}
	return schema
}

// A single tool can return different bodies for different successful statuses
// or media types. Its advertised result must accept each validated response.
func successfulBodySchema(responses *openapi3.Responses, method string, format toolSchemaFormat) map[string]any {
	if method == "HEAD" {
		return map[string]any{"type": "null"}
	}
	var refs []*openapi3.SchemaRef
	var alternatives []map[string]any
	add := func(ref *openapi3.SchemaRef) {
		schema := format.render(ref, "/properties/body")
		for _, existing := range alternatives {
			if reflect.DeepEqual(existing, schema) {
				return
			}
		}
		refs = append(refs, ref)
		alternatives = append(alternatives, schema)
	}
	for _, status := range responses.Keys() {
		if !strings.HasPrefix(status, "2") && !(status == "default" && responses.Value("2XX") == nil) {
			continue
		}
		ref := responses.Value(status)
		if ref == nil || ref.Value == nil {
			continue
		}
		bodyless := len(ref.Value.Content) == 0 || status == "204" || status == "205"
		rangeIncludesBodyless := (status == "2XX" || status == "default") && (responses.Value("204") == nil || responses.Value("205") == nil)
		if bodyless || rangeIncludesBodyless {
			add(&openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{"null"}}})
		}
		if bodyless {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(ref.Value.Content)) {
			media := ref.Value.Content[name]
			if media == nil || media.Schema == nil {
				return map[string]any{}
			}
			add(media.Schema)
		}
	}
	switch len(alternatives) {
	case 0:
		return map[string]any{}
	case 1:
		return alternatives[0]
	default:
		for i, ref := range refs {
			alternatives[i] = format.render(ref, fmt.Sprintf("/properties/body/anyOf/%d", i))
		}
		return map[string]any{"anyOf": alternatives}
	}
}

func buildResponseDocumentation(operation *openapi3.Operation) string {
	responseInfo := selectSuccessResponse(operation)
	if responseInfo.media == nil || responseInfo.media.Schema == nil || responseInfo.media.Schema.Value == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("Successful response structure")
	if responseInfo.status != "" {
		b.WriteString(" (")
		b.WriteString(responseInfo.status)
		b.WriteString(")")
	}
	if responseInfo.mediaType != "" {
		b.WriteString("\nContent-Type: ")
		b.WriteString(responseInfo.mediaType)
	}
	b.WriteString("\n")
	writeSchemaDocumentation(&b, responseInfo.media.Schema.Value, "body", 0, 8)
	return strings.TrimSpace(b.String())
}

// hasNonJSONSuccessResponse reports whether a successful response of the
// operation has content but no JSON media type, such as a file download.
func hasNonJSONSuccessResponse(operation *openapi3.Operation) bool {
	if operation == nil || operation.Responses == nil {
		return false
	}
	for status, ref := range operation.Responses.Map() {
		if !strings.HasPrefix(status, "2") || ref == nil || ref.Value == nil || len(ref.Value.Content) == 0 {
			continue
		}
		if _, media := selectJSONMediaType(ref.Value.Content); media == nil {
			return true
		}
	}
	return false
}

type successResponseInfo struct {
	status    string
	mediaType string
	response  *openapi3.Response
	media     *openapi3.MediaType
}

func selectSuccessResponse(operation *openapi3.Operation) successResponseInfo {
	if operation == nil || operation.Responses == nil {
		return successResponseInfo{}
	}
	keys := operation.Responses.Keys()
	var emptySuccess successResponseInfo
	for _, key := range keys {
		if !strings.HasPrefix(key, "2") {
			continue
		}
		ref := operation.Responses.Value(key)
		if ref == nil || ref.Value == nil {
			continue
		}
		mediaType, media := selectJSONMediaType(ref.Value.Content)
		if media != nil {
			return successResponseInfo{status: key, mediaType: mediaType, response: ref.Value, media: media}
		}
		if len(ref.Value.Content) == 0 && emptySuccess.response == nil {
			emptySuccess = successResponseInfo{status: key, response: ref.Value}
		}
	}
	if emptySuccess.response != nil {
		return emptySuccess
	}
	if ref := operation.Responses.Default(); ref != nil && ref.Value != nil {
		mediaType, media := selectJSONMediaType(ref.Value.Content)
		return successResponseInfo{status: "default", mediaType: mediaType, response: ref.Value, media: media}
	}
	return successResponseInfo{}
}

func writeSchemaDocumentation(b *strings.Builder, schema *openapi3.Schema, path string, depth int, maxDepth int) {
	if schema == nil || depth > maxDepth {
		return
	}
	indent := strings.Repeat("  ", depth)
	schemaType := schemaTypeName(schema)
	description := strings.TrimSpace(schema.Description)
	if description != "" || schemaType != "" {
		fmt.Fprintf(b, "%s- %s", indent, path)
		if description != "" {
			fmt.Fprintf(b, ": %s", description)
		}
		if schemaType != "" {
			fmt.Fprintf(b, " (Type: %s)", schemaType)
		}
		b.WriteString("\n")
	}

	if schema.Items != nil && schema.Items.Value != nil {
		writeSchemaDocumentation(b, schema.Items.Value, path+"[]", depth+1, maxDepth)
	}

	if len(schema.Properties) == 0 {
		return
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		ref := schema.Properties[name]
		if ref == nil || ref.Value == nil {
			continue
		}
		writeSchemaDocumentation(b, ref.Value, path+"."+name, depth+1, maxDepth)
	}
}

func schemaTypeName(schema *openapi3.Schema) string {
	if schema == nil || schema.Type == nil || len(schema.Type.Slice()) == 0 {
		if len(schema.Properties) > 0 {
			return "object"
		}
		if schema.Items != nil {
			return "array"
		}
		return ""
	}
	return strings.Join(schema.Type.Slice(), "|")
}
