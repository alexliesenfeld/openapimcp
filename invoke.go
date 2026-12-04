package goapitomcp

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxResponseBytes = 10 << 20

type toolPayload struct {
	Status      int    `json:"status"`
	ContentType string `json:"contentType,omitempty"`
	Body        any    `json:"body"`
}

func (c *Catalog) callOperation(ctx context.Context, op *Operation, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, err := decodeArguments(req)
	if err != nil {
		return toolError(0, "text/plain", err.Error()), nil
	}

	if op.restRequest != nil {
		op = op.restRequest
	}
	if err := checkArgumentNames(op, args); err != nil {
		return toolError(0, "text/plain", err.Error()), nil
	}

	httpReq, err := c.buildHTTPRequest(ctx, op, args)
	if err != nil {
		return toolError(0, "text/plain", err.Error()), nil
	}

	if headers, _ := ctx.Value(forwardedHeadersContextKey{}).(http.Header); len(headers) > 0 {
		applyHeaders(httpReq, headers)
	}

	originalPath := httpReq.URL.EscapedPath()
	if c.cfg.BeforeRequest != nil {
		if err := c.cfg.BeforeRequest(ctx, OperationContext{
			ToolName:    op.ToolName,
			OperationID: op.OperationID,
			Method:      op.Method,
			Path:        op.Path,
		}, httpReq); err != nil {
			return toolError(0, "text/plain", err.Error()), nil
		}
	}

	response := newMCPResponse(op.responseLimit)
	if c.cfg.DisableToolEnforcement {
		c.dispatch(response, httpReq)
		return response.unvalidatedToolResult(), nil
	}
	call := &mcpInvocation{op: op, arguments: args, response: response}
	multipartEncoding := op.RequestBody != nil && op.RequestBody.MediaType == "multipart/form-data" && len(op.RequestBody.media.Encoding) > 0
	if multipartEncoding || c.hasRequestOverrides(op) {
		call.validateHTTP = true
		call.checkBody = multipartEncoding || c.cfg.BeforeRequest != nil || (op.RequestBody != nil && httpReq.Header.Get("Content-Type") != op.RequestBody.MediaType)
		if httpReq.URL.EscapedPath() != originalPath {
			call.changedPathTemplate = strings.TrimRight(c.baseURL(op).EscapedPath(), "/") + "/" + strings.TrimLeft(op.Path, "/")
		}
	}
	httpReq = httpReq.WithContext(context.WithValue(httpReq.Context(), mcpInvocationKey{}, call))
	c.dispatch(response, httpReq)
	return call.result, nil
}

func decodeArguments(req *mcp.CallToolRequest) (map[string]any, error) {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := decodeJSONValue(req.Params.Arguments, &args); err != nil {
		return nil, fmt.Errorf("decode arguments: %w", err)
	}
	if args == nil {
		args = map[string]any{}
	}
	return args, nil
}

func (c *Catalog) baseURL(op *Operation) *url.URL {
	if op.hasServerOverride {
		return op.serverOverride
	}
	return c.BaseURL
}

func (c *Catalog) hasRequestOverrides(op *Operation) bool {
	return c.cfg.BeforeRequest != nil || len(c.cfg.StaticHeaders) > 0 || len(c.cfg.ForwardHeaders) > 0 || c.cfg.UseSecurityDefaults || c.baseURL(op).RawQuery != ""
}

func (c *Catalog) buildHTTPRequest(ctx context.Context, op *Operation, args map[string]any) (*http.Request, error) {
	if c.baseURL(op) == nil {
		return nil, errorsNoBaseURL(c.specServers)
	}

	u := cloneURL(c.baseURL(op))
	rawPath, err := operationRawPath(op, args)
	if err != nil {
		return nil, err
	}
	setJoinedPath(u, rawPath)

	requireArguments := !c.cfg.DisableToolEnforcement && !c.hasRequestOverrides(op)
	query := make(url.Values)
	for name, values := range u.Query() {
		for _, value := range values {
			query.Add(name, url.QueryEscape(value))
		}
	}
	headers := make(http.Header)
	var cookies []*http.Cookie

	for _, param := range op.Parameters {
		group, err := argumentGroup(args, param.In)
		if err != nil {
			return nil, err
		}
		value, ok := group[param.Name]
		if !ok || (value == nil && !isJSONContentType(param.contentType)) {
			if param.Required && requireArguments {
				return nil, fmt.Errorf("missing required %s parameter %q", param.In, param.Name)
			}
			continue
		}

		if param.contentType != "" && !isJSONContentType(param.contentType) {
			if _, ok := value.(string); !ok {
				return nil, fmt.Errorf("parameter %q requires a codec for %s", param.Name, param.contentType)
			}
		}
		switch param.In {
		case openapi3.ParameterInQuery:
			addQueryParam(query, param, value)
		case openapi3.ParameterInHeader:
			headers.Set(param.Name, serializeParameterValue(param, value))
		case openapi3.ParameterInCookie:
			switch value.(type) {
			case []any, map[string]any:
				if param.contentType == "" && param.Explode {
					return nil, fmt.Errorf("exploded array or object cookie %q has no portable OpenAPI serialization", param.Name)
				}
			}
			cookie := &http.Cookie{Name: param.Name, Value: serializeParameterValue(param, value)}
			if err := cookie.Valid(); err != nil {
				return nil, fmt.Errorf("cannot serialize cookie %q: %w", param.Name, err)
			}
			cookies = append(cookies, cookie)
		}
	}
	u.RawQuery = encodedQuery(query)

	body, contentType, err := requestBody(op, args, !c.cfg.DisableToolEnforcement && c.cfg.BeforeRequest == nil)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, op.Method, u.String(), body)
	if err != nil {
		return nil, err
	}
	httpReq.Header = headers
	for _, cookie := range cookies {
		httpReq.AddCookie(cookie)
	}
	if contentType != "" {
		httpReq.Header.Set("Content-Type", contentType)
	}
	httpReq.Header.Set("Accept", "application/json, */*")
	applyHeaders(httpReq, c.cfg.StaticHeaders)
	c.applySecurityDefaults(httpReq, op)
	return httpReq, nil
}

func errorsNoBaseURL(specServers []string) error {
	if len(specServers) == 0 {
		return fmt.Errorf("no BaseURL configured and the OpenAPI spec has no absolute server URL")
	}
	return fmt.Errorf("no BaseURL configured and no absolute OpenAPI server URL is usable: %s", strings.Join(specServers, ", "))
}

// checkArgumentNames refuses arguments the tool does not take. Without it, a parameter passed outside its group, such
// as {"search": "x"} instead of {"query": {"search": "x"}}, would be dropped silently and the operation would run
// without it. The error says where the argument belongs, so a model calling the tool can correct itself.
func checkArgumentNames(op *Operation, args map[string]any) error {
	groups := make(map[string][]string)
	for _, param := range op.Parameters {
		groups[param.In] = append(groups[param.In], param.Name)
	}

	for _, name := range slices.Sorted(maps.Keys(args)) {
		if name == "body" && op.RequestBody != nil {
			continue
		}

		names, isGroup := groups[name]
		if !isGroup {
			for _, in := range slices.Sorted(maps.Keys(groups)) {
				if slices.Contains(groups[in], name) {
					return fmt.Errorf("%q is a %s parameter: pass it inside %q, as {%q: {%q: ...}}", name, in, in, in, name)
				}
			}

			return fmt.Errorf("unknown argument %q: this tool takes %s", name, describeArguments(op, groups))
		}

		// argumentGroup reports a group that is not an object.
		group, _ := args[name].(map[string]any)
		for _, param := range slices.Sorted(maps.Keys(group)) {
			if !slices.Contains(names, param) {
				return fmt.Errorf("unknown %s parameter %q: the %s parameters of this tool are %s", name, param, name, strings.Join(names, ", "))
			}
		}
	}

	return nil
}

func describeArguments(op *Operation, groups map[string][]string) string {
	names := slices.Sorted(maps.Keys(groups))
	if op.RequestBody != nil {
		names = append(names, "body")
	}
	if len(names) == 0 {
		return "no arguments"
	}
	return strings.Join(names, ", ")
}

func argumentGroup(args map[string]any, name string) (map[string]any, error) {
	raw, ok := args[name]
	if !ok || raw == nil {
		return nil, nil
	}
	group, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("argument group %q must be an object", name)
	}
	return group, nil
}

func applyHeaders(req *http.Request, headers http.Header) {
	for name, values := range headers {
		req.Header.Del(name)
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
}

func toolError(status int, contentType string, message string) *mcp.CallToolResult {
	return toolResult(toolPayload{Status: status, ContentType: contentType, Body: message}, true)
}

func toolResult(payload toolPayload, isError bool) *mcp.CallToolResult {
	data, err := json.Marshal(payload)
	text := string(data)
	if err != nil {
		text = fmt.Sprintf(`{"status":0,"contentType":"text/plain","body":%q}`, err.Error())
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: text},
		},
		StructuredContent: payload,
		IsError:           isError,
	}
}
