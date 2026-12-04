package goapitomcp

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy/pathpattern"
)

func (call *mcpInvocation) validateArguments(r *http.Request) error {
	for _, p := range call.op.Parameters {
		group, _ := call.arguments[p.In].(map[string]any)
		if value, ok := group[p.Name]; ok {
			if p.contentType != "" && !isJSONContentType(p.contentType) {
				if err := call.op.removedProperties.checkOpaque(p.validationSchema); err != nil {
					return err
				}
			}
			if err := call.op.validateInputValue(p.validationSchema, value); err != nil {
				return fmt.Errorf("%s parameter %q: %w", p.In, p.Name, err)
			}
		}
	}
	if body, ok := call.arguments["body"]; ok && call.op.RequestBody != nil {
		kind := call.op.RequestBody.MediaType
		if kind != "multipart/form-data" && kind != "application/x-www-form-urlencoded" && !isJSONContentType(kind) {
			if err := call.op.removedProperties.checkOpaque(call.op.RequestBody.media.Schema); err != nil {
				return err
			}
		}
		if err := call.op.validateInputValue(call.op.RequestBody.media.Schema, body); err != nil {
			return fmt.Errorf("request body: %w", err)
		}
	}
	if call.validateHTTP {
		return call.validateHTTPOverrides(r)
	}
	return nil
}

func (op *Operation) validateInputValue(ref *openapi3.SchemaRef, value any) error {
	validate := op.validator(requestSchema)
	fields := op.removedProperties.fieldsIn(ref, value, validate)
	if len(fields) > 0 {
		return fmt.Errorf("property %q is excluded from this tool", fields[0].name)
	}
	return validate(ref, value)
}

// Forwarded headers, the base URL and BeforeRequest can supply different
// values from the decoded MCP arguments. Validate what the API will receive.
func (call *mcpInvocation) validateHTTPOverrides(r *http.Request) error {
	if r.Method != call.op.Method {
		return fmt.Errorf("request method differs from the selected MCP operation")
	}
	input := openapi3filter.RequestValidationInput{Request: r, Route: &call.op.route, Options: &openapi3filter.Options{SkipSettingDefaults: true}}
	if call.changedPathTemplate != "" {
		var matcher pathpattern.Node
		if err := matcher.Add(call.changedPathTemplate, true, &pathpattern.Options{}); err != nil {
			return err
		}
		node, values := matcher.Match(r.URL.EscapedPath())
		if node == nil {
			return fmt.Errorf("request path differs from the selected MCP operation")
		}
		input.PathParams = make(map[string]string, len(values))
		for i, name := range node.VariableNames {
			v, err := url.PathUnescape(values[i])
			if err != nil {
				return err
			}
			input.PathParams[name] = v
		}
	}
	input.ParamDecoder = call.op.contentParameterDecoder(requestSchema)
	for _, ref := range call.op.excludedParameters {
		p := ref.Value
		if excludedParameterPresent(r, p) {
			return fmt.Errorf("outgoing %s parameter %q is excluded from this tool", p.In, p.Name)
		}
	}
	for _, ref := range call.op.route.Operation.Parameters {
		p := ref.Value
		if p.In == openapi3.ParameterInPath && call.changedPathTemplate == "" {
			continue
		}
		if err := call.op.validateWireParameter(r, &input, p, requestSchema); err != nil {
			return fmt.Errorf("outgoing %s parameter %q violates the tool schema", p.In, p.Name)
		}
	}
	if !call.checkBody {
		return nil
	}
	return call.op.validateHTTPBody(r)
}

func excludedParameterPresent(r *http.Request, p *openapi3.Parameter) bool {
	switch p.In {
	case "header":
		return len(r.Header.Values(p.Name)) > 0
	case "cookie":
		_, err := r.Cookie(p.Name)
		return err == nil
	case "query":
		query := r.URL.Query()
		if query.Has(p.Name) {
			return true
		}
		for key := range query {
			if p.Style == "deepObject" && strings.HasPrefix(key, p.Name+"[") {
				return true
			}
			if defaultStyle(p) == "form" && defaultExplode(p) && p.Schema != nil && p.Schema.Value != nil && p.Schema.Value.Properties[key] != nil {
				return true
			}
		}
	}
	return false
}

func (op *Operation) validateHTTPBody(r *http.Request) error {
	if r.Body == nil || r.Body == http.NoBody {
		if op.RequestBody != nil && op.RequestBody.Required {
			return fmt.Errorf("missing required request body")
		}
		return nil
	}
	data, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		return fmt.Errorf("read outgoing request body: %w", err)
	}
	// A hook may have replaced Body while GetBody still replays the old data.
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	r.Body, _ = r.GetBody()
	r.ContentLength = int64(len(data))
	if len(data) == 0 {
		if op.RequestBody != nil && op.RequestBody.Required {
			return fmt.Errorf("missing required request body")
		}
		return nil
	}
	body := op.RequestBody
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if body == nil || err != nil || media != body.MediaType {
		return fmt.Errorf("unexpected outgoing request body media type")
	}
	value, err := decodeHTTPBody(r.Context(), r.Header, data, media, &body.media, op.removedProperties)
	if err != nil {
		return fmt.Errorf("invalid outgoing request body")
	}
	return op.validateInputValue(body.media.Schema, value)
}

func (op *Operation) contentParameterDecoder(direction schemaDirection) openapi3filter.ContentParameterDecoder {
	return func(p *openapi3.Parameter, values []string) (any, *openapi3.Schema, error) {
		if len(values) != 1 {
			return nil, nil, fmt.Errorf("expected a single serialized parameter")
		}
		for kind, media := range p.Content {
			var value any = values[0]
			if isJSONContentType(kind) {
				if err := decodeJSONValue([]byte(values[0]), &value); err != nil {
					return nil, nil, err
				}
			} else {
				if err := op.removedProperties.checkOpaque(media.Schema); err != nil {
					return nil, nil, err
				}
			}
			var err error
			if direction == responseSchema {
				validate := op.validator(responseSchema)
				err = validate(media.Schema, value)
			} else {
				err = op.validateInputValue(media.Schema, value)
			}
			// kin-openapi still checks wire presence after this decoder returns.
			// Return the serialized token so a JSON null is a present value.
			return values[0], nil, err
		}
		return nil, nil, fmt.Errorf("missing parameter media type")
	}
}

// Validate scalar wire overrides with the same compiled contract as tool
// arguments. The OpenAPI decoder handles serialization and required fields.
func (op *Operation) validateWireParameter(r *http.Request, input *openapi3filter.RequestValidationInput, p *openapi3.Parameter, direction schemaDirection) error {
	if err := openapi3filter.ValidateParameter(r.Context(), input, p); err != nil {
		return err
	}
	if p.Schema == nil || p.Schema.Value == nil || op.contracts[contractSchema{p.Schema.Value, direction}] == nil {
		return nil
	}
	typ := p.Schema.Value.Type
	if !typ.Is("string") && !typ.Is("number") && !typ.Is("integer") && !typ.Is("boolean") {
		return nil
	}
	var values []string
	switch p.In {
	case "header":
		values = input.Request.Header.Values(p.Name)
	case "cookie":
		if cookie, err := input.Request.Cookie(p.Name); err == nil {
			values = []string{cookie.Value}
		}
	case "query":
		values = input.GetQueryParams()[p.Name]
	case "path":
		if value, ok := input.PathParams[p.Name]; ok {
			switch p.Style {
			case "matrix":
				value = strings.TrimPrefix(value, ";"+p.Name+"=")
			case "label":
				value = strings.TrimPrefix(value, ".")
			}
			values = []string{value}
		}
	}
	validate := op.validator(direction)
	for _, raw := range values {
		if raw == "" && p.AllowEmptyValue {
			continue
		}
		var value any = raw
		if !typ.Is("string") {
			if err := decodeJSONValue([]byte(raw), &value); err != nil {
				return err
			}
		}
		if err := validate(p.Schema, value); err != nil {
			return err
		}
	}
	return nil
}
