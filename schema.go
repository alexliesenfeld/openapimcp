package goapitomcp

import (
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

func buildInputSchema(params []Parameter, body *RequestBody, format toolSchemaFormat) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
	}

	properties := make(map[string]any)
	var required []string

	for _, group := range []string{
		openapi3.ParameterInPath,
		openapi3.ParameterInQuery,
		openapi3.ParameterInHeader,
		openapi3.ParameterInCookie,
	} {
		groupSchema, groupRequired, ok := buildParameterGroupSchema(params, group, format)
		if !ok {
			continue
		}
		properties[group] = groupSchema
		if len(groupRequired) > 0 {
			required = append(required, group)
		}
	}

	if body != nil {
		bodySchema := format.render(body.media.Schema, "/properties/body")
		if len(bodySchema) == 0 {
			bodySchema = map[string]any{}
		}
		if body.Description != "" {
			if _, ok := bodySchema["description"]; !ok {
				bodySchema["description"] = body.Description
			}
		}
		properties["body"] = bodySchema
		if body.Required {
			required = append(required, "body")
		}
	}

	if len(properties) > 0 {
		schema["properties"] = properties
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func buildParameterGroupSchema(params []Parameter, group string, format toolSchemaFormat) (map[string]any, []string, bool) {
	properties := make(map[string]any)
	var required []string

	for _, param := range params {
		if param.In != group {
			continue
		}
		paramSchema := format.render(param.validationSchema, "/properties/"+group+"/properties/"+pointerToken(param.Name))
		if len(paramSchema) == 0 {
			paramSchema = map[string]any{}
		}
		if param.Description != "" {
			if _, ok := paramSchema["description"]; !ok {
				paramSchema["description"] = param.Description
			}
		}
		properties[param.Name] = paramSchema
		if param.Required {
			required = append(required, param.Name)
		}
	}
	if len(properties) == 0 {
		return nil, nil, false
	}
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
	}
	// An empty list would encode as null, which is not valid JSON Schema.
	if len(required) > 0 {
		slices.Sort(required)
		schema["required"] = required
	}
	return schema, required, true
}

// A published schema lives inside an MCP envelope. Recursive references point
// to their actual location in that envelope. Only typed schema children are
// expanded, so examples, defaults and extension payloads retain literal keys.
type toolSchemaFormat struct {
	openapi30, skipExtensions bool
	direction                 schemaDirection
}

type schemaDirection uint8

const (
	requestSchema schemaDirection = iota
	responseSchema
)

func (f toolSchemaFormat) render(ref *openapi3.SchemaRef, root string) map[string]any {
	value := f.expand(ref, root, make(map[*openapi3.Schema]string))
	if boolean, ok := value.(bool); ok {
		if !boolean {
			return map[string]any{"not": map[string]any{}}
		}
		return map[string]any{}
	}
	// Convert the OpenAPI marshaler's scalar types to JSON values for callers.
	data, _ := json.Marshal(value)
	var result map[string]any
	_ = decodeJSONValue(data, &result)
	return result
}

func (f toolSchemaFormat) expand(ref *openapi3.SchemaRef, path string, ancestors map[*openapi3.Schema]string) any {
	if ref == nil || ref.Value == nil {
		return map[string]any{}
	}
	s := ref.Value
	if target, seen := ancestors[s]; seen {
		return map[string]any{"$ref": "#" + (&url.URL{Fragment: target}).EscapedFragment()}
	}
	ancestors[s] = path
	defer delete(ancestors, s)
	raw, _ := s.MarshalYAML()
	object, ok := raw.(map[string]any)
	if !ok {
		return raw
	}
	delete(object, "discriminator")
	for key, child := range object {
		if f.skipExtensions && strings.HasPrefix(key, "x-") {
			delete(object, key)
			continue
		}
		at := path + "/" + pointerToken(key)
		switch v := child.(type) {
		case *openapi3.SchemaRef:
			object[key] = f.expand(v, at, ancestors)
		case *openapi3.BoolSchema:
			if v.Schema != nil {
				object[key] = f.expand(v.Schema, at, ancestors)
			}
		case openapi3.SchemaRefs:
			items := make([]any, len(v))
			for i, sub := range v {
				items[i] = f.expand(sub, at+"/"+strconv.Itoa(i), ancestors)
			}
			object[key] = items
		case openapi3.Schemas:
			children := make(map[string]any, len(v))
			for name, sub := range v {
				children[name] = f.expand(sub, at+"/"+pointerToken(name), ancestors)
			}
			object[key] = children
		}
	}
	if f.openapi30 {
		f.applyOpenAPI30Keywords(object, s)
	}
	return object
}

func (f toolSchemaFormat) applyOpenAPI30Keywords(object map[string]any, s *openapi3.Schema) {
	delete(object, "nullable")
	if s.Nullable && s.Type != nil {
		object["type"] = append(slices.Clone(s.Type.Slice()), "null")
	}
	for _, bounds := range [][2]string{{"minimum", "exclusiveMinimum"}, {"maximum", "exclusiveMaximum"}} {
		if exclusive, ok := object[bounds[1]].(openapi3.ExclusiveBound); ok && exclusive.Bool != nil {
			delete(object, bounds[1])
			if exclusive.IsTrue() && object[bounds[0]] != nil {
				object[bounds[1]] = object[bounds[0]]
				delete(object, bounds[0])
			}
		}
	}
	required := slices.Clone(s.Required)
	for name, sub := range s.Properties {
		if sub != nil && sub.Value != nil && ((f.direction == requestSchema && sub.Value.ReadOnly) || (f.direction == responseSchema && sub.Value.WriteOnly)) {
			object["properties"].(map[string]any)[name] = false
			required = slices.DeleteFunc(required, func(n string) bool { return n == name })
		}
	}
	if len(required) > 0 {
		object["required"] = required
	} else {
		delete(object, "required")
	}
}
