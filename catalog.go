package goapitomcp

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/routers"
)

const maxToolNameLength = 128

// Catalog is the parsed runtime representation used to build MCP tools.
type Catalog struct {
	Name            string
	Version         string
	BaseURL         *url.URL
	OpenAPI         string
	Operations      []*Operation
	SecuritySchemes []SecurityScheme
	dispatch        upstreamDispatch
	specServers     []string
	cfg             Config
}

// Operation is one OpenAPI operation exposed as one MCP tool.
type Operation struct {
	excludedParameters    openapi3.Parameters
	serverOverride        *url.URL
	hasServerOverride     bool
	contracts             toolContracts
	route                 routers.Route
	responseLimit         int64
	labels                toolLabels
	removedProperties     removedProperties
	restRequest           *Operation
	ToolName              string
	Title                 string
	Description           string
	Method                string
	Path                  string
	OperationID           string
	InputSchema           map[string]any
	OutputSchema          map[string]any
	ResponseDocumentation string
	Parameters            []Parameter
	RequestBody           *RequestBody
	Security              []SecurityRequirement
}

// Parameter describes one OpenAPI operation parameter after path-level and
// operation-level parameters have been merged.
type Parameter struct {
	Name             string
	In               string
	Description      string
	Required         bool
	Style            string
	Explode          bool
	Schema           map[string]any
	validationSchema *openapi3.SchemaRef
	contentType      string
	allowReserved    bool
}

// RequestBody describes the request media type and schema selected for a tool.
type RequestBody struct {
	Required    bool
	MediaType   string
	Description string
	Schema      map[string]any
	media       openapi3.MediaType
}

// LoadCatalog parses the configured OpenAPI document and builds the dynamic
// operation catalog used by the MCP server.
func LoadCatalog(ctx context.Context, cfg Config) (*Catalog, error) {
	source, err := loadOpenAPIDocument(ctx, cfg)
	if err != nil {
		return nil, err
	}
	catalog := newCatalog(cfg, source.spec)
	builder := operationBuilder{
		source:    source,
		cfg:       cfg,
		format:    toolSchemaFormat{openapi30: source.spec.IsOpenAPI30(), skipExtensions: cfg.SkipSchemaExtensions},
		usedNames: make(map[string]int),
	}
	for _, path := range source.spec.Paths.Keys() {
		item := source.spec.Paths.Value(path)
		if item == nil {
			continue
		}
		operations := item.Operations()
		for _, method := range slices.Sorted(maps.Keys(operations)) {
			op, err := builder.build(path, method, item, operations[method])
			if err != nil {
				return nil, err
			}
			if op != nil {
				catalog.Operations = append(catalog.Operations, op)
			}
		}
	}
	return catalog, nil
}

func newCatalog(cfg Config, doc *openapi3.T) *Catalog {
	name := cfg.Name
	if name == "" {
		name = "goapitomcp"
		if doc.Info != nil && doc.Info.Title != "" {
			name = sanitizeToolName(doc.Info.Title)
		}
	}
	version := cfg.Version
	if version == "" {
		version = "0.1.0"
		if doc.Info != nil && doc.Info.Version != "" {
			version = doc.Info.Version
		}
	}

	catalog := &Catalog{
		Name:            name,
		Version:         version,
		OpenAPI:         doc.OpenAPI,
		SecuritySchemes: collectSecuritySchemes(doc),
		cfg:             cfg,
	}
	for _, server := range doc.Servers {
		if server != nil {
			catalog.specServers = append(catalog.specServers, server.URL)
		}
	}
	if cfg.BaseURL != nil {
		catalog.BaseURL = cloneURL(cfg.BaseURL)
	} else {
		catalog.BaseURL = selectServerURL(doc.Servers, cfg.APIHandler != nil)
	}

	catalog.dispatch = newUpstreamDispatch(cfg)
	if cfg.APIHandler != nil && catalog.BaseURL == nil {
		catalog.BaseURL = &url.URL{Scheme: "http", Host: "localhost"}
	}

	return catalog
}

// Construction state shared by operations in one catalog, including the names
// already assigned in deterministic path and method order.
type operationBuilder struct {
	source    *openAPIDocument
	cfg       Config
	format    toolSchemaFormat
	usedNames map[string]int
}

func (b *operationBuilder) build(path, method string, item *openapi3.PathItem, original *openapi3.Operation) (*Operation, error) {
	if !b.cfg.Filter.allowsOperation(method, path, original) {
		return nil, nil
	}
	settings, err := operationSettings(original.Extensions["x-mcp"])
	if err != nil {
		return nil, fmt.Errorf("%s %s x-mcp: %w", method, path, err)
	}
	if !settings.Tool {
		return nil, nil
	}

	restParams := mergedParameterRefs(item.Parameters, original.Parameters)
	local := *original
	local.Parameters = restParams
	effective := &local
	var removed removedProperties
	if settings.Overlay != nil {
		inheritOverlayDefaults(effective, item, b.source.spec)
		effective, removed, err = b.source.applyOperationOverlay(path, method, effective, settings.Overlay)
		if err != nil {
			return nil, fmt.Errorf("%s %s x-mcp.overlay: %w", method, path, err)
		}
	}
	op := b.toolDefinition(path, method, effective)
	op.setServerOverride(b.cfg, item.Servers, effective.Servers)
	op.responseLimit = settings.MaxResponseBytes
	op.labels = settings.Labels
	op.removedProperties = removed

	if b.cfg.DisableToolEnforcement {
		op.responseLimit = maxResponseBytes
		if settings.Overlay != nil {
			op.restRequest = b.restOperation(op, item, original, restParams)
		}
		return op, nil
	}
	if settings.Overlay != nil {
		for _, ref := range restParams {
			p := ref.Value
			if effective.Parameters.GetByInAndName(p.In, p.Name) == nil {
				op.excludedParameters = append(op.excludedParameters, ref)
			}
		}
	}
	// Capture the public definition before adding explicit exclusions to the runtime schemas.
	removed.enforcePropertyExclusions()
	if b.format.openapi30 {
		if err := op.compileContracts(b.format); err != nil {
			return nil, fmt.Errorf("%s %s tool schema: %w", method, path, err)
		}
	}
	return op, nil
}

func inheritOverlayDefaults(op *openapi3.Operation, item *openapi3.PathItem, doc *openapi3.T) {
	if op.Servers == nil {
		servers := item.Servers
		if len(servers) == 0 {
			servers = doc.Servers
		}
		if len(servers) != 0 {
			op.Servers = &servers
		}
	}
	if op.Security == nil && len(doc.Security) != 0 {
		op.Security = &doc.Security
	}
}

func (b *operationBuilder) restOperation(tool *Operation, item *openapi3.PathItem, original *openapi3.Operation, restParams openapi3.Parameters) *Operation {
	rest := *tool
	rest.setServerOverride(b.cfg, item.Servers, original.Servers)
	rest.Parameters = toolParameters(mergedParameterRefs(tool.route.Operation.Parameters, restParams), b.format)
	if original.RequestBody != nil {
		rest.RequestBody = buildRequestBody(original.RequestBody, b.format)
	}
	rest.Security = effectiveSecurity(original, b.source.spec.Security)
	return &rest
}

func (b *operationBuilder) toolDefinition(pathName, method string, operation *openapi3.Operation) *Operation {
	params := toolParameters(operation.Parameters, b.format)
	requestBody := buildRequestBody(operation.RequestBody, b.format)
	security := effectiveSecurity(operation, b.source.spec.Security)
	responseDocumentation := buildResponseDocumentation(operation)
	toolName := uniqueToolName(operation.OperationID, method, pathName, b.cfg.ToolNamePrefix, b.usedNames)

	descriptionDocumentation := responseDocumentation
	if b.cfg.SkipResponseDocumentation {
		descriptionDocumentation = ""
	}

	op := &Operation{
		ToolName:              toolName,
		Title:                 operation.Summary,
		Description:           buildDescription(method, pathName, operation, security, requestBody, descriptionDocumentation),
		Method:                method,
		Path:                  pathName,
		OperationID:           operation.OperationID,
		Parameters:            params,
		RequestBody:           requestBody,
		route:                 routers.Route{Spec: b.source.spec, Operation: operation, Method: method, Path: pathName},
		OutputSchema:          buildOutputSchema(operation, method, b.format),
		ResponseDocumentation: responseDocumentation,
		Security:              security,
	}
	op.InputSchema = buildInputSchema(params, requestBody, b.format)
	return op
}

func mergedParameterRefs(pathParams, operationParams openapi3.Parameters) openapi3.Parameters {
	var merged openapi3.Parameters
	positions := make(map[[2]string]int)
	for _, refs := range []openapi3.Parameters{pathParams, operationParams} {
		for _, ref := range refs {
			if ref == nil || ref.Value == nil {
				continue
			}
			key := [2]string{ref.Value.In, ref.Value.Name}
			if i, ok := positions[key]; ok {
				merged[i] = ref
			} else {
				positions[key] = len(merged)
				merged = append(merged, ref)
			}
		}
	}
	return merged
}

func toolParameters(refs openapi3.Parameters, format toolSchemaFormat) []Parameter {
	params := make([]Parameter, 0, len(refs))
	for _, ref := range refs {
		p := ref.Value
		schema := p.Schema
		var contentType string
		for kind, media := range p.Content { // OpenAPI permits a single media type per parameter.
			contentType = kind
			if media != nil {
				schema = media.Schema
			}
		}
		params = append(params, Parameter{
			Name:             p.Name,
			In:               p.In,
			Description:      p.Description,
			Required:         p.Required || p.In == openapi3.ParameterInPath,
			Style:            defaultStyle(p),
			Explode:          defaultExplode(p),
			Schema:           format.render(schema, ""),
			validationSchema: schema,
			contentType:      contentType,
			allowReserved:    p.AllowReserved,
		})
	}
	return params
}

func defaultStyle(p *openapi3.Parameter) string {
	if p.Style != "" {
		return p.Style
	}
	switch p.In {
	case openapi3.ParameterInPath:
		return "simple"
	case openapi3.ParameterInQuery, openapi3.ParameterInCookie:
		return "form"
	case openapi3.ParameterInHeader:
		return "simple"
	default:
		return "form"
	}
}

func defaultExplode(p *openapi3.Parameter) bool {
	if p.Explode != nil {
		return *p.Explode
	}
	return defaultStyle(p) == "form"
}

func buildRequestBody(ref *openapi3.RequestBodyRef, format toolSchemaFormat) *RequestBody {
	if ref == nil || ref.Value == nil {
		return nil
	}
	body := ref.Value
	mediaType, media := selectRequestMediaType(body.Content)
	rb := &RequestBody{
		Required:    body.Required,
		MediaType:   mediaType,
		Description: body.Description,
	}
	if media != nil {
		rb.media = *media
		rb.Schema = format.render(media.Schema, "")
	}
	return rb
}

func selectJSONMediaType(content openapi3.Content) (string, *openapi3.MediaType) {
	if content == nil {
		return "", nil
	}
	if media := content.Get("application/json"); media != nil {
		return "application/json", media
	}
	for _, mediaType := range slices.Sorted(maps.Keys(content)) {
		if isJSONContentType(mediaType) {
			return mediaType, content[mediaType]
		}
	}
	return "", nil
}

func selectRequestMediaType(content openapi3.Content) (string, *openapi3.MediaType) {
	mediaType, media := selectJSONMediaType(content)
	if media != nil {
		return mediaType, media
	}
	if content == nil {
		return "", nil
	}
	for _, kind := range []string{"application/x-www-form-urlencoded", "multipart/form-data", "text/plain", "application/octet-stream"} {
		if media := content.Get(kind); media != nil {
			return kind, media
		}
	}
	return "", nil
}

func uniqueToolName(operationID string, method string, pathName string, prefix string, used map[string]int) string {
	base := operationID
	if base == "" {
		base = strings.ToLower(method) + "_" + pathName
	}
	if prefix != "" {
		base = prefix + base
	}
	name := sanitizeToolName(base)
	if name == "" {
		name = "operation"
	}
	name = trimToolName(name, "")

	used[name]++
	if used[name] == 1 {
		return name
	}
	hash := shortHash(strings.ToUpper(method) + " " + pathName)
	candidate := trimToolName(name, hash) + "_" + hash
	for used[candidate] > 0 {
		used[name]++
		hash = shortHash(fmt.Sprintf("%s %s %d", strings.ToUpper(method), pathName, used[name]))
		candidate = trimToolName(name, hash) + "_" + hash
	}
	used[candidate] = 1
	return candidate
}

func sanitizeToolName(name string) string {
	var b strings.Builder
	lastSep := false
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') ||
			(r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') ||
			r == '_' || r == '-' || r == '.'
		if valid {
			if (r == '_' || r == '-' || r == '.') && lastSep {
				continue
			}
			b.WriteRune(r)
			lastSep = r == '_' || r == '-' || r == '.'
			continue
		}
		if !lastSep {
			b.WriteByte('_')
			lastSep = true
		}
	}
	return strings.Trim(b.String(), "_.-")
}

func trimToolName(name string, hash string) string {
	limit := maxToolNameLength
	if hash != "" {
		limit -= len(hash) + 1
	}
	if len(name) <= limit {
		return name
	}
	return strings.TrimRight(name[:limit], "_.-")
}

func shortHash(value string) string {
	sum := sha1.Sum([]byte(value))
	return hex.EncodeToString(sum[:])[:8]
}

func buildDescription(method string, pathName string, operation *openapi3.Operation, security []SecurityRequirement, body *RequestBody, responseDocumentation string) string {
	var parts []string
	if operation.Summary != "" {
		parts = append(parts, operation.Summary)
	}
	if operation.Description != "" && operation.Description != operation.Summary {
		parts = append(parts, operation.Description)
	}
	parts = append(parts, fmt.Sprintf("%s %s", strings.ToUpper(method), pathName))
	if len(operation.Tags) > 0 {
		parts = append(parts, "Tags: "+strings.Join(operation.Tags, ", "))
	}
	if body != nil {
		if body.MediaType != "" {
			parts = append(parts, "Request body: "+body.MediaType)
		} else {
			parts = append(parts, "Request body: unsupported media type")
		}
	}
	if operation.Responses != nil {
		codes := operation.Responses.Keys()
		if len(codes) > 0 {
			parts = append(parts, "Responses: "+strings.Join(codes, ", "))
		}
	}
	if security := securityRequirementNames(security); len(security) > 0 {
		parts = append(parts, "Security: "+strings.Join(security, ", "))
	}
	if responseDocumentation != "" {
		parts = append(parts, "Response schema:\n"+responseDocumentation)
	}
	return strings.Join(parts, "\n\n")
}

func (op *Operation) setServerOverride(cfg Config, pathServers openapi3.Servers, operationServers *openapi3.Servers) {
	servers := pathServers
	if operationServers != nil {
		servers = *operationServers
	}
	op.hasServerOverride = cfg.BaseURL == nil && len(servers) > 0
	if op.hasServerOverride {
		op.serverOverride = selectServerURL(servers, cfg.APIHandler != nil)
	}
}

func selectServerURL(servers openapi3.Servers, inProcess bool) *url.URL {
	for _, server := range servers {
		if server == nil || server.URL == "" {
			continue
		}
		address := server.URL
		for name, variable := range server.Variables {
			if variable != nil {
				address = strings.ReplaceAll(address, "{"+name+"}", variable.Default)
			}
		}
		if strings.ContainsAny(address, "{}") {
			continue
		}
		u, err := url.Parse(address)
		if err == nil && inProcess && !u.IsAbs() {
			origin := url.URL{Scheme: "http", Host: "localhost"}
			return origin.ResolveReference(u)
		}
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			return u
		}
	}
	return nil
}

func cloneURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	c := *u
	return &c
}
