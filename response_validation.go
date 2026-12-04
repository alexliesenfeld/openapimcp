package goapitomcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (op *Operation) validateToolResponse(r *http.Request, response *mcpResponse) *mcp.CallToolResult {
	if response.err != nil {
		return toolError(response.status, "text/plain", response.err.Error())
	}
	status := response.statusCode()
	body, err := op.validatedResponseBody(r, response, status)
	if err != nil {
		return toolError(status, "text/plain", err.Error())
	}
	result := toolResult(toolPayload{Status: status, ContentType: response.header.Get("Content-Type"), Body: body}, status < 200 || status >= 300)
	serialized, err := json.Marshal(result)
	if err != nil || int64(len(serialized)) > op.responseLimit {
		return toolError(status, "text/plain", fmt.Sprintf("MCP result exceeds %d byte limit", op.responseLimit))
	}
	return result
}

func (op *Operation) validatedResponseBody(r *http.Request, response *mcpResponse, status int) (any, error) {
	contentType := response.header.Get("Content-Type")
	data := response.body.Bytes()
	body, err := parseResponseBody(contentType, data)
	if err != nil {
		return nil, errors.New("upstream response contains invalid JSON")
	}
	responses := op.route.Operation.Responses
	if responses == nil {
		return body, nil
	}
	ref := responses.Status(status)
	if ref == nil {
		ref = responses.Default()
	}
	if ref == nil || ref.Value == nil {
		return nil, errors.New("undocumented upstream response status")
	}
	if err := op.validateResponseHeaders(r, ref.Value.Headers, response.header); err != nil {
		return nil, errors.New("upstream response headers violate the tool schema")
	}
	bodyForbidden := op.Method == http.MethodHead || status == http.StatusNoContent || status == http.StatusResetContent || status == http.StatusNotModified
	if len(data) > 0 && (len(ref.Value.Content) == 0 || bodyForbidden) {
		return nil, errors.New("unexpected upstream response body")
	}
	if len(ref.Value.Content) == 0 || bodyForbidden {
		return body, nil
	}
	media := ref.Value.Content.Get(contentType)
	if media == nil {
		return nil, errors.New("unexpected upstream response Content-Type")
	}
	if media.Schema != nil && len(data) == 0 {
		return nil, errors.New("upstream response body is missing")
	}
	kind, _, _ := mime.ParseMediaType(contentType)
	if len(data) > 0 && (kind == "multipart/form-data" || kind == "application/x-www-form-urlencoded") {
		body, err = decodeHTTPBody(r.Context(), response.header, data, kind, media, op.removedProperties)
		if err != nil {
			return nil, errors.New("invalid upstream form body")
		}
	} else if len(data) > 0 && !isJSONContentType(contentType) {
		if err := op.removedProperties.checkOpaque(media.Schema); err != nil {
			return nil, err
		}
	}
	validate := op.validator(responseSchema)
	for _, field := range op.removedProperties.fieldsIn(media.Schema, body, validate) {
		delete(field.object, field.name)
	}
	if err := validate(media.Schema, body); err != nil {
		return nil, fmt.Errorf("upstream response body: %w", err)
	}
	return body, nil
}

// Validate each declared header on every status, including HEAD and redirects.
func (op *Operation) validateResponseHeaders(r *http.Request, definitions openapi3.Headers, headers http.Header) error {
	if len(definitions) == 0 {
		return nil
	}
	input := &openapi3filter.RequestValidationInput{
		Request: &http.Request{Header: headers}, Route: &op.route,
		Options:      &openapi3filter.Options{SkipSettingDefaults: true, SchemaValidationOptions: []openapi3.SchemaValidationOption{openapi3.VisitAsResponse()}},
		ParamDecoder: op.contentParameterDecoder(responseSchema),
	}
	for name, h := range definitions {
		if strings.EqualFold(name, "Content-Type") || h == nil || h.Value == nil {
			continue
		}
		param := h.Value.Parameter
		param.In, param.Name = "header", name
		if err := op.validateWireParameter(r, input, &param, responseSchema); err != nil {
			return err
		}
	}
	return nil
}

// Definition-only mode retains the transport read limit and the MCP HTTP result envelope.
func (response *mcpResponse) unvalidatedToolResult() *mcp.CallToolResult {
	if response.err != nil {
		return toolError(response.status, "text/plain", response.err.Error())
	}
	status := response.statusCode()
	contentType := response.header.Get("Content-Type")
	body, err := parseResponseBody(contentType, response.body.Bytes())
	if err != nil {
		body = response.body.String()
	}
	return toolResult(toolPayload{Status: status, ContentType: contentType, Body: body}, status < 200 || status >= 300)
}
