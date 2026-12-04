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
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
)

// Multipart fields use JSON values in the tool arguments. Binary parts use
// base64 there and raw bytes on the wire. Array items become repeated parts.
func multipartRequestBody(media *openapi3.MediaType, raw any) (io.Reader, string, error) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, "", fmt.Errorf("multipart body must be an object")
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(object)) {
		schema := multipartProperty(media.Schema, name)
		items, isArray := object[name].([]any)
		if !isArray {
			items = []any{object[name]}
		} else if schema != nil && schema.Items != nil {
			schema = schema.Items.Value
		}
		for _, value := range items {
			contentType := partContentType(schema, media.Encoding[name], value)
			var data []byte
			var err error
			switch {
			case isJSONContentType(contentType):
				data, err = json.Marshal(value)
			case contentType == "application/octet-stream":
				s, ok := value.(string)
				if !ok {
					return nil, "", fmt.Errorf("multipart field %q requires base64", name)
				}
				data, err = base64.StdEncoding.DecodeString(s)
			default:
				switch value.(type) {
				case map[string]any, []any:
					return nil, "", fmt.Errorf("unsupported multipart field %q media type %s", name, contentType)
				}
				data = []byte(scalarToString(value))
			}
			if err != nil {
				return nil, "", fmt.Errorf("encode multipart field %q: %w", name, err)
			}
			disposition := mime.FormatMediaType("form-data", map[string]string{"name": name})
			if disposition == "" || strings.ContainsAny(contentType, "\r\n") {
				return nil, "", fmt.Errorf("invalid multipart field %q", name)
			}
			headers := textproto.MIMEHeader{"Content-Disposition": {disposition}, "Content-Type": {contentType}}
			if enc := media.Encoding[name]; enc != nil {
				for key, h := range enc.Headers {
					if strings.EqualFold(key, "Content-Type") || h == nil || h.Value == nil {
						continue
					}
					if s := h.Value.Schema; s != nil && s.Value != nil && s.Value.Default != nil {
						v := scalarToString(s.Value.Default)
						if strings.ContainsAny(key+v, "\r\n") {
							return nil, "", fmt.Errorf("invalid multipart header %q", key)
						}
						headers.Set(key, v)
					} else if h.Value.Required {
						return nil, "", fmt.Errorf("multipart header %q requires a value", key)
					}
				}
			}
			part, err := writer.CreatePart(headers)
			if err != nil {
				return nil, "", err
			}
			if _, err = part.Write(data); err != nil {
				return nil, "", err
			}
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return &buf, writer.FormDataContentType(), nil
}

func multipartProperty(ref *openapi3.SchemaRef, name string) *openapi3.Schema {
	if ref == nil || ref.Value == nil {
		return nil
	}
	child := ref.Value.Properties[name]
	if child == nil {
		child = ref.Value.AdditionalProperties.Schema
	}
	if child == nil {
		return nil
	}
	return child.Value
}

func partContentType(schema *openapi3.Schema, encoding *openapi3.Encoding, value any) string {
	if encoding != nil && encoding.ContentType != "" {
		kind, _, _ := strings.Cut(encoding.ContentType, ",")
		return strings.TrimSpace(kind)
	}
	if schema != nil && schema.Format == "binary" {
		return "application/octet-stream"
	}
	if _, ok := value.(map[string]any); ok || (schema != nil && schema.Type.Is("object")) {
		return "application/json"
	}
	return "text/plain"
}

func decodeMultipartBody(ctx context.Context, data []byte, headers http.Header, media *openapi3.MediaType, removed removedProperties) (any, error) {
	_, params, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	reader := multipart.NewReader(bytes.NewReader(data), params["boundary"])
	object := make(map[string]any)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return object, nil
		}
		if err != nil {
			return nil, err
		}
		name := part.FormName()
		if name == "" {
			return nil, fmt.Errorf("multipart part missing name")
		}
		schema := multipartProperty(media.Schema, name)
		array := schema != nil && schema.Type.Is("array")
		if array && schema.Items != nil {
			schema = schema.Items.Value
		}
		kind, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if !isJSONContentType(kind) {
			if err := removed.checkOpaquePart(media.Schema, name, nil); err != nil {
				return nil, err
			}
		}
		if kind == "" {
			kind = "text/plain"
		}
		if encoding := media.Encoding[name]; encoding != nil {
			if encoding.ContentType != "" {
				allowed := openapi3.Content{encoding.ContentType: &openapi3.MediaType{}}
				if allowed.Get(kind) == nil {
					return nil, fmt.Errorf("unexpected media type for multipart field %q", name)
				}
			}
			input := &openapi3filter.RequestValidationInput{Request: &http.Request{Header: http.Header(part.Header)}, Options: &openapi3filter.Options{SkipSettingDefaults: true}}
			for key, header := range encoding.Headers {
				if strings.EqualFold(key, "Content-Type") || header == nil || header.Value == nil {
					continue
				}
				param := header.Value.Parameter
				param.Name, param.In = key, "header"
				if err := openapi3filter.ValidateParameter(ctx, input, &param); err != nil {
					return nil, fmt.Errorf("multipart field %q has invalid header %q", name, key)
				}
			}
		}
		raw, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			return nil, err
		}
		var value any
		switch {
		case isJSONContentType(kind):
			err = decodeJSONValue(raw, &value)
		case kind == "application/octet-stream":
			value = base64.StdEncoding.EncodeToString(raw)
		case schema != nil && (schema.Type.Is("integer") || schema.Type.Is("number") || schema.Type.Is("boolean")):
			err = decodeJSONValue(raw, &value)
		default:
			value = string(raw)
		}
		if err != nil {
			return nil, err
		}
		if array {
			items, _ := object[name].([]any)
			object[name] = append(items, value)
		} else if _, exists := object[name]; exists {
			return nil, fmt.Errorf("duplicate multipart field %q", name)
		} else {
			object[name] = value
		}
	}
}
