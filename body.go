package goapitomcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
)

func requestBody(op *Operation, args map[string]any, enforceRequired bool) (io.Reader, string, error) {
	if op.RequestBody == nil {
		return nil, "", nil
	}
	raw, hasBody := args["body"]
	if !hasBody {
		if op.RequestBody.Required && enforceRequired {
			return nil, "", fmt.Errorf("missing required request body")
		}
		return nil, "", nil
	}
	switch op.RequestBody.MediaType {
	case "":
		return nil, "", fmt.Errorf("operation %s %s does not have a supported request body media type", op.Method, op.Path)
	case "application/x-www-form-urlencoded":
		data, err := encodeFormBody(raw, op.RequestBody.media.Encoding)
		if err != nil {
			return nil, "", err
		}
		return strings.NewReader(encodedQuery(data)), op.RequestBody.MediaType, nil
	case "text/plain":
		value, ok := raw.(string)
		if !ok {
			return nil, "", fmt.Errorf("text/plain body must be a string")
		}
		return strings.NewReader(value), "text/plain", nil
	case "application/octet-stream":
		value, ok := raw.(string)
		if !ok {
			return nil, "", fmt.Errorf("binary body must be a base64 string")
		}
		data, err := base64.StdEncoding.DecodeString(value)
		return bytes.NewReader(data), "application/octet-stream", err
	case "multipart/form-data":
		return multipartRequestBody(&op.RequestBody.media, raw)
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, "", fmt.Errorf("encode JSON request body: %w", err)
	}
	return bytes.NewReader(data), op.RequestBody.MediaType, nil
}

func encodeFormBody(raw any, encoding openapi3.Encodings) (url.Values, error) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("form request body must be an object")
	}
	values := make(url.Values)
	for _, key := range slices.Sorted(maps.Keys(object)) {
		method := encoding[key].SerializationMethod()
		param := Parameter{Name: key, Style: method.Style, Explode: method.Explode}
		if enc := encoding[key]; enc != nil {
			param.allowReserved = enc.AllowReserved
			if enc.Style == "" && enc.Explode == nil && !enc.AllowReserved {
				param.contentType = enc.ContentType
			}
		}
		addQueryParam(values, param, object[key])
	}
	return values, nil
}

func decodeHTTPBody(ctx context.Context, headers http.Header, data []byte, kind string, definition *openapi3.MediaType, removed removedProperties) (any, error) {
	switch kind {
	case "multipart/form-data":
		return decodeMultipartBody(ctx, data, headers, definition, removed)
	case "application/x-www-form-urlencoded":
		return decodeFormBody(headers, data, definition, removed)
	default:
		if !isJSONContentType(kind) {
			if err := removed.checkOpaque(definition.Schema); err != nil {
				return nil, err
			}
		}
		return parseResponseBody(kind, data)
	}
}

func decodeFormBody(headers http.Header, data []byte, definition *openapi3.MediaType, removed removedProperties) (any, error) {
	form, err := url.ParseQuery(string(data))
	if err != nil {
		return nil, err
	}
	object := make(map[string]any)
	if definition.Schema != nil {
		decoder := openapi3filter.RegisteredBodyDecoder("application/x-www-form-urlencoded")
		if decoder == nil {
			return nil, fmt.Errorf("no decoder for form body")
		}
		decoded, err := decoder(bytes.NewReader(data), headers, definition.Schema, func(name string) *openapi3.Encoding { return definition.Encoding[name] })
		if err != nil {
			return nil, err
		}
		var ok bool
		if object, ok = decoded.(map[string]any); !ok {
			return nil, fmt.Errorf("form decoder did not return an object")
		}
	}
	// The decoder may omit undeclared fields. Restore their wire values
	// at the correct object depth before applying exclusions.
	for key, values := range form {
		destination, name := object, key
		parent, member, bracket := strings.Cut(key, "[")
		if encoding := definition.Encoding[parent]; bracket && encoding != nil && encoding.Style == "deepObject" {
			if !strings.HasSuffix(member, "]") || strings.ContainsAny(member[:len(member)-1], "[]") {
				return nil, fmt.Errorf("ambiguous nested form field")
			}
			nested, ok := object[parent].(map[string]any)
			if !ok {
				if object[parent] != nil {
					return nil, fmt.Errorf("conflicting form field %q", parent)
				}
				nested = make(map[string]any)
				object[parent] = nested
			}
			destination, name = nested, member[:len(member)-1]
		}
		if _, structured := destination[name].(map[string]any); !structured && name == key {
			if err := removed.checkOpaquePart(definition.Schema, key, nil); err != nil {
				return nil, err
			}
		}
		if _, exists := destination[name]; exists {
			continue
		}
		if len(values) == 1 {
			destination[name] = values[0]
			continue
		}
		items := make([]any, len(values))
		for i, v := range values {
			items[i] = v
		}
		destination[name] = items
	}
	return object, nil
}

// Keep integer IDs intact when forwarding or filtering JSON.
func decodeJSONValue(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		return fmt.Errorf("unexpected trailing JSON data")
	}
	return nil
}

func parseResponseBody(contentType string, data []byte) (any, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if media, _, _ := mime.ParseMediaType(contentType); media == "application/octet-stream" {
		return base64.StdEncoding.EncodeToString(data), nil
	}
	if !isJSONContentType(contentType) {
		return string(data), nil
	}
	var body any
	err := decodeJSONValue(data, &body)
	return body, err
}

func isJSONContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = contentType
	}
	return mediaType == "application/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}
