package goapitomcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/yosida95/uritemplate/v3"
)

func operationRawPath(op *Operation, args map[string]any) (string, error) {
	pathArgs, err := argumentGroup(args, openapi3.ParameterInPath)
	if err != nil {
		return "", err
	}
	rawPath := op.Path
	for _, param := range op.Parameters {
		if param.In != openapi3.ParameterInPath {
			continue
		}
		value, ok := pathArgs[param.Name]
		if !ok || (value == nil && !isJSONContentType(param.contentType)) {
			return "", fmt.Errorf("missing required path parameter %q", param.Name)
		}
		expanded, err := expandPathParameter(param, value)
		if err != nil {
			return "", fmt.Errorf("path parameter %q: %w", param.Name, err)
		}
		rawPath = strings.ReplaceAll(rawPath, "{"+param.Name+"}", expanded)
	}
	if strings.Contains(rawPath, "{") || strings.Contains(rawPath, "}") {
		return "", fmt.Errorf("path %q still contains unresolved template variables", op.Path)
	}
	return rawPath, nil
}

// OpenAPI path styles use RFC 6570. Escape values within the expression so
// structural separators stay distinguishable from punctuation inside a value.
func expandPathParameter(p Parameter, value any) (string, error) {
	if p.contentType != "" {
		return url.PathEscape(serializeParameterValue(p, value)), nil
	}
	var name strings.Builder
	for i := 0; i < len(p.Name); i++ {
		b := p.Name[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' {
			name.WriteByte(b)
		} else {
			fmt.Fprintf(&name, "%%%02X", b)
		}
	}
	operator := ""
	switch p.Style {
	case "label":
		operator = "."
	case "matrix":
		operator = ";"
	}
	modifier := ""
	if p.Explode {
		modifier = "*"
	}
	template, err := uritemplate.New("{" + operator + name.String() + modifier + "}")
	if err != nil {
		return "", err
	}
	var v uritemplate.Value
	switch raw := value.(type) {
	case []any:
		items := make([]string, len(raw))
		for i, item := range raw {
			items[i] = scalarToString(item)
		}
		v = uritemplate.List(items...)
	case map[string]any:
		var pairs []string
		for _, k := range slices.Sorted(maps.Keys(raw)) {
			pairs = append(pairs, k, scalarToString(raw[k]))
		}
		v = uritemplate.KV(pairs...)
	default:
		v = uritemplate.String(scalarToString(value))
	}
	return template.Expand(uritemplate.Values{name.String(): v})
}

func setJoinedPath(u *url.URL, operationRawPath string) {
	basePath := u.EscapedPath()
	if basePath == "/" {
		basePath = ""
	}
	rawPath := strings.TrimRight(basePath, "/") + "/" + strings.TrimLeft(operationRawPath, "/")
	if rawPath == "" {
		rawPath = "/"
	}
	if decoded, err := url.PathUnescape(rawPath); err == nil {
		u.Path = decoded
		u.RawPath = rawPath
		return
	}
	u.Path = rawPath
	u.RawPath = ""
}

// Values are escaped before joining so literal delimiters in an item are
// distinct from the delimiter between items.
func addQueryParam(values url.Values, param Parameter, value any) {
	escape := func(value string) string { return escapeQueryValue(value, param.allowReserved) }
	if isJSONContentType(param.contentType) {
		values.Set(param.Name, escape(serializeParameterValue(param, value)))
		return
	}
	var parts []string
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			encoded := escape(scalarToString(item))
			if param.Explode {
				values.Add(param.Name, encoded)
			} else {
				parts = append(parts, encoded)
			}
		}
		if param.Explode {
			return
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := escape(scalarToString(v[key]))
			switch {
			case param.Style == "deepObject":
				values.Set(param.Name+"["+key+"]", item)
			case param.Explode:
				values.Add(key, item)
			default:
				parts = append(parts, escape(key), item)
			}
		}
		if param.Style == "deepObject" || param.Explode {
			return
		}
	default:
		values.Set(param.Name, escape(scalarToString(value)))
		return
	}
	delimiter := ","
	switch param.Style {
	case "spaceDelimited":
		delimiter = "%20"
	case "pipeDelimited":
		delimiter = "%7C"
	}
	values.Set(param.Name, strings.Join(parts, delimiter))
}

func escapeQueryValue(value string, reserved bool) string {
	if !reserved {
		return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
	}
	// Keep query/form delimiters and characters disallowed by RFC 3986 escaped.
	const hex = "0123456789abcdefABCDEF"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		switch {
		case b == '%' && i+2 < len(value) && strings.IndexByte(hex, value[i+1]) >= 0 && strings.IndexByte(hex, value[i+2]) >= 0:
			out.WriteString(value[i : i+3])
			i += 2
		case strings.IndexByte(":/?@!$'()*,=", b) >= 0:
			out.WriteByte(b)
		default:
			out.WriteString(strings.ReplaceAll(url.QueryEscape(value[i:i+1]), "+", "%20"))
		}
	}
	return out.String()
}

func encodedQuery(values url.Values) string {
	var parts []string
	for _, name := range slices.Sorted(maps.Keys(values)) {
		for _, value := range values[name] {
			parts = append(parts, url.QueryEscape(name)+"="+value)
		}
	}
	return strings.Join(parts, "&")
}

func serializeParameterValue(param Parameter, value any) string {
	if isJSONContentType(param.contentType) {
		data, _ := json.Marshal(value) // Tool arguments are decoded JSON.
		return string(data)
	}
	switch v := value.(type) {
	case []any:
		return joinValues(v, ",")
	case map[string]any:
		keys := slices.Sorted(maps.Keys(v))
		parts := make([]any, 0, len(keys)*2)
		for _, key := range keys {
			if param.Explode {
				parts = append(parts, key+"="+scalarToString(v[key]))
			} else {
				parts = append(parts, key, v[key])
			}
		}
		return joinValues(parts, ",")
	default:
		return scalarToString(value)
	}
}

func joinValues(values []any, separator string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, scalarToString(value))
	}
	return strings.Join(parts, separator)
}

func scalarToString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	default:
		return fmt.Sprint(v)
	}
}
