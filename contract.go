package goapitomcp

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// The OpenAPI 3.0 dialect is translated for MCP discovery. Compile the same
// constraints for invocation, once per direction and independently of the
// optional response documentation. All references are local to each resource.
type contractSchema struct {
	schema    *openapi3.Schema
	direction schemaDirection
}

type toolContracts map[contractSchema]*jsonschema.Schema

func (op *Operation) compileContracts(format toolSchemaFormat) error {
	op.contracts = make(toolContracts)
	compiler := newOpenAPI30Compiler()
	addRoot := func(ref *openapi3.SchemaRef, format toolSchemaFormat) error {
		if err := op.contracts.compile(compiler, ref, format); err != nil {
			return err
		}
		if len(op.removedProperties) == 0 || ref == nil {
			return nil
		}
		return ref.WalkSubtree(func(_ string, child *openapi3.SchemaRef) error {
			for _, choices := range []openapi3.SchemaRefs{child.Value.OneOf, child.Value.AnyOf} {
				for _, branch := range choices {
					if err := op.contracts.compile(compiler, branch, format); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	for _, p := range op.Parameters {
		if err := addRoot(p.validationSchema, format); err != nil {
			return err
		}
	}
	if op.RequestBody != nil {
		if err := addRoot(op.RequestBody.media.Schema, format); err != nil {
			return err
		}
	}
	format.direction = responseSchema
	addContent := func(content openapi3.Content) error {
		for _, media := range content {
			if media == nil {
				continue
			}
			if err := addRoot(media.Schema, format); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range op.route.Operation.Responses.Map() {
		if ref == nil || ref.Value == nil {
			continue
		}
		for _, header := range ref.Value.Headers {
			if header == nil || header.Value == nil {
				continue
			}
			if err := addRoot(header.Value.Schema, format); err != nil {
				return err
			}
			if err := addContent(header.Value.Content); err != nil {
				return err
			}
		}
		if err := addContent(ref.Value.Content); err != nil {
			return err
		}
	}
	return nil
}

func (contracts toolContracts) compile(compiler *jsonschema.Compiler, ref *openapi3.SchemaRef, format toolSchemaFormat) error {
	if ref == nil || ref.Value == nil {
		return nil
	}
	key := contractSchema{ref.Value, format.direction}
	if contracts[key] != nil {
		return nil
	}
	resource := fmt.Sprintf("urn:openapimcp:contract:%d", len(contracts))
	if err := compiler.AddResource(resource, format.render(ref, "")); err != nil {
		return err
	}
	compiled, err := compiler.Compile(resource)
	if err != nil {
		return err
	}
	contracts[key] = compiled
	return nil
}

// Use the OpenAPI 3.0 formats when validating the JSON Schema published to MCP.
func newOpenAPI30Compiler() *jsonschema.Compiler {
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()
	for name, validate := range openapi3.SchemaStringFormats {
		compiler.RegisterFormat(&jsonschema.Format{Name: name, Validate: func(v any) error {
			if text, ok := v.(string); ok {
				return validate.Validate(text)
			}
			return nil
		}})
	}
	for name, bits := range map[string]int{"float": 32, "double": 64} {
		compiler.RegisterFormat(&jsonschema.Format{Name: name, Validate: func(v any) error {
			if value, ok := contractNumber(v); ok {
				_, err := strconv.ParseFloat(value, bits)
				return err
			}
			return nil
		}})
	}
	for name, validate := range openapi3.SchemaNumberFormats {
		compiler.RegisterFormat(&jsonschema.Format{Name: name, Validate: func(v any) error {
			if number, ok := contractNumber(v); ok {
				value, err := strconv.ParseFloat(number, 64)
				if err != nil {
					return err
				}
				return validate.Validate(value)
			}
			return nil
		}})
	}
	compiler.RegisterFormat(&jsonschema.Format{Name: "byte", Validate: func(v any) error {
		if data, ok := v.(string); ok {
			_, err := base64.StdEncoding.DecodeString(data)
			return err
		}
		return nil
	}})
	for name, validate := range openapi3.SchemaIntegerFormats {
		compiler.RegisterFormat(&jsonschema.Format{Name: name, Validate: func(v any) error {
			number, ok := contractNumber(v)
			if !ok {
				return nil
			}
			n, ok := new(big.Rat).SetString(number)
			if !ok || !n.IsInt() || !n.Num().IsInt64() {
				return fmt.Errorf("outside integer format range")
			}
			return validate.Validate(n.Num().Int64())
		}})
	}
	return compiler
}

func contractNumber(value any) (string, bool) {
	switch value.(type) {
	case string, bool, nil, map[string]any, []any:
		return "", false
	default:
		return fmt.Sprint(value), true
	}
}

type schemaValidator func(*openapi3.SchemaRef, any) error

func (op *Operation) validator(direction schemaDirection) schemaValidator {
	options := []openapi3.SchemaValidationOption{openapi3.VisitAsRequest()}
	if direction == responseSchema {
		options[0] = openapi3.VisitAsResponse()
	}
	if op.route.Spec.IsOpenAPI31OrLater() {
		options = append(options, openapi3.EnableJSONSchema2020())
	}
	return func(ref *openapi3.SchemaRef, value any) error {
		if ref == nil || ref.Value == nil {
			return nil
		}
		schema := op.contracts[contractSchema{ref.Value, direction}]
		if schema == nil {
			return validateSchema(ref, value, options)
		}
		err := schema.Validate(value)
		if invalid, ok := err.(*jsonschema.ValidationError); ok {
			for len(invalid.Causes) > 0 && (len(invalid.ErrorKind.KeywordPath()) == 0 || invalid.ErrorKind.KeywordPath()[0] == "$ref") {
				invalid = invalid.Causes[0]
			}
			return fmt.Errorf("value at %q violates %s", "/"+strings.Join(invalid.InstanceLocation, "/"), strings.Join(invalid.ErrorKind.KeywordPath(), "/"))
		}
		return err
	}
}

func validateSchema(ref *openapi3.SchemaRef, value any, options []openapi3.SchemaValidationOption) error {
	if ref == nil || ref.Value == nil {
		return nil
	}
	err := ref.Value.VisitJSON(value, options...)
	var invalid *openapi3.SchemaError
	if errors.As(err, &invalid) {
		return fmt.Errorf("value at %q violates %s", "/"+strings.Join(invalid.JSONPointer(), "/"), invalid.SchemaField)
	}
	return err
}
