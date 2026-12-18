package goapitomcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/speakeasy-api/openapi/overlay"
	"go.yaml.in/yaml/v3"
)

type mcpSettings struct {
	Tool             bool
	MaxResponseBytes int64
	Overlay          json.RawMessage
	Labels           toolLabels
}

// toolLabels are the tool annotations an operation sets in x-mcp. A nil field
// keeps the default that toolAnnotations derives from the HTTP method.
type toolLabels struct {
	ReadOnly    *bool
	Destructive *bool
	Idempotent  *bool
	OpenWorld   *bool
}

func operationSettings(raw any) (mcpSettings, error) {
	settings := mcpSettings{MaxResponseBytes: maxResponseBytes}
	if raw == nil {
		return settings, nil
	}
	fields, ok := raw.(map[string]any)
	if !ok {
		return settings, fmt.Errorf("expected an object")
	}
	enabled, present := fields["tool"]
	if !present {
		return settings, nil
	}
	settings.Tool, ok = enabled.(bool)
	if !ok {
		return settings, fmt.Errorf("tool must be a boolean")
	}
	if !settings.Tool {
		return settings, nil
	}
	if value, present := fields["maxResponseBytes"]; present {
		data, err := json.Marshal(value)
		if err != nil {
			return settings, err
		}
		if value == nil || json.Unmarshal(data, &settings.MaxResponseBytes) != nil {
			return settings, fmt.Errorf("maxResponseBytes must be a positive integer")
		}
	}
	for _, label := range []struct {
		name   string
		target **bool
	}{
		{"readOnly", &settings.Labels.ReadOnly},
		{"destructive", &settings.Labels.Destructive},
		{"idempotent", &settings.Labels.Idempotent},
		{"openWorld", &settings.Labels.OpenWorld},
	} {
		value, present := fields[label.name]
		if !present {
			continue
		}
		enabled, ok := value.(bool)
		if !ok {
			return settings, fmt.Errorf("%s must be a boolean", label.name)
		}
		*label.target = &enabled
	}
	if value, present := fields["overlay"]; present {
		data, err := json.Marshal(value)
		if err != nil {
			return settings, err
		}
		settings.Overlay = data
	}
	if settings.MaxResponseBytes <= 0 {
		return settings, fmt.Errorf("maxResponseBytes must be a positive integer")
	}
	return settings, nil
}

func (source *openAPIDocument) applyOperationOverlay(path, method string, operation *openapi3.Operation, actions json.RawMessage) (*openapi3.Operation, removedProperties, error) {
	patch, err := parseOperationOverlay(actions)
	if err != nil {
		return nil, nil, err
	}

	// The overlay sees the resolved operation. Keep literal $ref keys in examples
	// and extension data intact by expanding only typed OpenAPI references.
	local := *operation
	local.Extensions = maps.Clone(operation.Extensions)
	delete(local.Extensions, "x-mcp")
	rootPath := "#/paths/" + pointerToken(path) + "/" + strings.ToLower(method)
	if !slices.Contains(openapi3.PathItemMethods(), method) {
		rootPath = "#/paths/" + pointerToken(path) + "/additionalOperations/" + pointerToken(method)
	}
	resolver := overlayResolver{ancestors: make(map[any]string), recursive: make(map[string]string), originalRefs: make(map[string]string)}
	if source.spec.Components != nil {
		resolver.components = source.spec.Components.Schemas
	}
	value, err := resolver.expand(&local, rootPath)
	if err != nil {
		return nil, nil, err
	}
	var root yaml.Node
	if err := root.Encode(value); err != nil {
		return nil, nil, err
	}
	// Array edits can move a referenced schema. Track it by YAML node until the edits finish.
	nodes := resolver.referenceNodes(&root, rootPath)
	properties, err := applyOverlayActions(patch, &root)
	if err != nil {
		return nil, nil, err
	}
	var updated map[string]any
	if err := root.Decode(&updated); err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(updated)
	if err != nil {
		return nil, nil, err
	}
	prefix := strings.TrimPrefix(rootPath, "#")
	edit := editedOperation{
		references:   mappingValuesByPath(&root, prefix, nodes),
		removedNames: mappingValuesByPath(&root, prefix, properties),
		usesPathRefs: bytes.Contains(data, []byte(`"$ref":"#/paths/`)),
	}
	if err := json.Unmarshal(data, &edit.operation); err != nil {
		return nil, nil, err
	}
	exclusions, err := edit.resolve(source, path, method, source.operationLocation(operation))
	if err != nil {
		return nil, nil, err
	}
	return &edit.operation, exclusions, nil
}

func parseOperationOverlay(actions json.RawMessage) (*overlay.Overlay, error) {
	patch, err := overlay.ParseReader(bytes.NewReader(actions))
	if err != nil {
		return nil, err
	}
	if patch.Version == "" {
		patch.Version = overlay.Version110
	}
	patch.JSONPathVersion = overlay.JSONPathRFC9535
	if patch.Info.Title == "" && patch.Info.Version == "" {
		patch.Info = overlay.Info{Title: "MCP operation", Version: "1"}
	}
	// Normalize the precedence specified by Overlay before the library validates
	// the action. Remove takes precedence, and simultaneous update/copy are inert.
	for i := range patch.Actions {
		action := &patch.Actions[i]
		if action.Remove || (!action.Update.IsZero() && action.Copy != "") {
			action.Update, action.Copy = yaml.Node{}, ""
		}
	}
	if err := patch.Validate(); err != nil {
		return nil, err
	}
	return patch, nil
}

func applyOverlayActions(patch *overlay.Overlay, root *yaml.Node) (schemaProperties, error) {
	document := yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	properties := make(schemaProperties)
	for i, action := range patch.Actions {
		target, err := patch.NewPath(action.Target, nil)
		if err != nil {
			return nil, fmt.Errorf("action %d (%s): %w", i+1, action.Target, err)
		}
		matches := target.Query(&document)
		if len(matches) == 0 || (!action.Remove && action.Update.IsZero() && action.Copy == "") {
			continue // No applicable change.
		}
		var effects []mergeEffect
		if action.Remove {
			properties.remember(root, matches)
		} else if action.Copy != "" && len(properties) > 0 {
			path, err := patch.NewPath(action.Copy, nil)
			if err != nil {
				return nil, err
			}
			if nodes := path.Query(&document); len(nodes) == 1 {
				for _, target := range matches {
					effects = append(effects, planMergeEffects(target, nodes[0], properties)...)
				}
			}
		}
		step := *patch
		step.Actions = patch.Actions[i : i+1]
		if _, err := step.ApplyToStrict(&document); err != nil {
			return nil, fmt.Errorf("action %d (%s): %w", i+1, action.Target, err)
		}
		for _, effect := range effects {
			node := effect.target
			for _, i := range effect.indices {
				node = node.Content[i]
			}
			properties[node] = append(properties[node], effect.removed...)
		}
	}
	return properties, nil
}

// Preserve the source URI used by discriminator mappings and the synthetic
// component name used to close a recursive schema.
type overlayReference struct{ original, recursive string }

func (r *overlayResolver) referenceNodes(root *yaml.Node, prefix string) map[*yaml.Node]overlayReference {
	if len(r.originalRefs) == 0 && len(r.recursive) == 0 {
		return nil
	}
	nodes := make(map[*yaml.Node]overlayReference)
	walkMappings(root, prefix, func(node *yaml.Node, path string) {
		ref := overlayReference{original: r.originalRefs[path], recursive: r.recursive[path]}
		if ref.original != "" || ref.recursive != "" {
			nodes[node] = ref
		}
	})
	return nodes
}

// The edited operation and the schema metadata needed to rebind its references
// and enforce explicit property removals in the runtime contract.
type editedOperation struct {
	operation    openapi3.Operation
	references   map[string]overlayReference
	removedNames map[string][]string
	usesPathRefs bool
}

func (edit *editedOperation) resolve(source *openAPIDocument, path, method string, location *url.URL) (removedProperties, error) {
	item := &openapi3.PathItem{}
	item.SetOperation(method, &edit.operation)
	effective := *source.spec
	effective.Paths = openapi3.NewPaths(openapi3.WithPath(path, item))
	// Walk only schemas in this copy, before resolving any references back
	// into the enclosing document. Examples and arbitrary extensions are data.
	localSchemas := openapi3.T{Paths: effective.Paths}
	removed, recursive, err := edit.bindSchemas(&localSchemas)
	if err != nil {
		return nil, err
	}
	if len(recursive) > 0 {
		var components openapi3.Components
		if effective.Components != nil {
			components = *effective.Components
			// The resolver reserves synthetic names against the original components.
			maps.Copy(recursive, components.Schemas)
		}
		components.Schemas = recursive
		effective.Components = &components
	}
	// A newly introduced JSON Pointer can name a different operation. Supply
	// the original paths for those lookups while keeping edits in this copy.
	if edit.usesPathRefs {
		paths := openapi3.NewPaths()
		for name, original := range source.spec.Paths.Map() {
			paths.Set(name, original)
		}
		localItem := *source.spec.Paths.Value(path)
		localItem.AdditionalOperations = maps.Clone(localItem.AdditionalOperations)
		localItem.Ref = ""
		localItem.SetOperation(method, &edit.operation)
		paths.Set(path, &localItem)
		effective.Paths = paths
	}
	if err := source.loader.ResolveRefsIn(&effective, location); err != nil {
		return nil, err
	}
	if err := source.validateOverlayPaths(localSchemas.Paths); err != nil {
		return nil, err
	}
	if source.spec.IsOpenAPI30() && len(edit.references) > 0 {
		if err := localSchemas.WalkSchemas(edit.restoreDiscriminatorReferences); err != nil {
			return nil, err
		}
	}
	return removed, nil
}

func (edit *editedOperation) bindSchemas(local *openapi3.T) (removedProperties, openapi3.Schemas, error) {
	removed := make(removedProperties)
	var recursive openapi3.Schemas
	err := local.WalkSchemas(func(path string, ref *openapi3.SchemaRef) error {
		if name := edit.references[path].recursive; name != "" {
			if recursive == nil {
				recursive = make(openapi3.Schemas)
			}
			recursive[name] = ref
		}
		schema := ref.Value
		if schema.Enum != nil && len(schema.Enum) == 0 {
			return fmt.Errorf("%s: overlay leaves a schema with an empty enum", path)
		}
		for _, name := range edit.removedNames[path] {
			if _, restored := schema.Properties[name]; !restored {
				removed[schema] = append(removed[schema], name)
			}
		}
		if excluded := removed[schema]; len(excluded) != 0 {
			schema.Required = slices.DeleteFunc(schema.Required, func(name string) bool { return slices.Contains(excluded, name) })
		}
		return nil
	})
	return removed, recursive, err
}

func (edit *editedOperation) restoreDiscriminatorReferences(path string, ref *openapi3.SchemaRef) error {
	if ref.Value.Discriminator == nil {
		return nil
	}
	for keyword, choices := range map[string]openapi3.SchemaRefs{"oneOf": ref.Value.OneOf, "anyOf": ref.Value.AnyOf} {
		for i, branch := range choices {
			if original := edit.references[fmt.Sprintf("%s/%s/%d", path, keyword, i)].original; original != "" && branch.Ref == "" {
				branch.Ref = original
			}
		}
	}
	return nil
}

// Carry removed-property rules into copies, including appended array items.
// Record destination positions before applying the action so overlapping copies
// observe the same source and array offsets as the document edit.
type mergeEffect struct {
	target  *yaml.Node
	indices []int
	removed []string
}

func planMergeEffects(target, source *yaml.Node, properties schemaProperties) []mergeEffect {
	var effects []mergeEffect
	var visit func(*yaml.Node, *yaml.Node, []int)
	visit = func(dst, src *yaml.Node, indices []int) {
		if dst != nil && dst.Kind != src.Kind {
			dst = nil
		}
		if removed := properties[src]; len(removed) != 0 {
			effects = append(effects, mergeEffect{target: target, indices: slices.Clone(indices), removed: removed})
		}
		offset := 0
		if dst != nil {
			offset = len(dst.Content)
		}
		switch src.Kind {
		case yaml.MappingNode:
			for i := 0; i < len(src.Content); i += 2 {
				var child *yaml.Node
				pos := offset + 1
				if dst != nil {
					for j := 0; j < len(dst.Content); j += 2 {
						if dst.Content[j].Value == src.Content[i].Value {
							pos, child = j+1, dst.Content[j+1]
							break
						}
					}
				}
				if child == nil {
					offset += 2
				}
				visit(child, src.Content[i+1], append(indices, pos))
			}
		case yaml.SequenceNode:
			for i, child := range src.Content {
				visit(nil, child, append(indices, offset+i))
			}
		}
	}
	if target.Kind == yaml.SequenceNode && source.Kind != yaml.SequenceNode {
		visit(nil, source, []int{len(target.Content)})
	} else {
		visit(target, source, nil)
	}
	return effects
}

func pointerToken(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

type overlayResolver struct {
	ancestors    map[any]string
	components   openapi3.Schemas
	recursive    map[string]string
	nextID       int
	originalRefs map[string]string
}

// kin-openapi's YAML marshalers expose their typed children but normally emit
// $ref instead of its resolved Value. Expand those references on this branch;
// a back edge points to its enclosing schema in the effective document.
func (r *overlayResolver) expand(value any, path string) (any, error) {
	v := reflect.ValueOf(value)
	if !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return nil, nil
	}
	if ref, ok := value.(openapi3.ComponentRef); ok {
		resolved := v.Elem().FieldByName("Value").Interface()
		if _, schema := resolved.(*openapi3.Schema); schema && ref.RefString() != "" {
			r.originalRefs[path] = ref.RefString()
		}
		if reflect.ValueOf(resolved).IsNil() {
			return nil, fmt.Errorf("unresolved reference %q at %s", ref.RefString(), path)
		}
		if target, ok := r.ancestors[resolved]; ok {
			// A component reference is resolvable both in the OpenAPI document
			// and when kin-openapi compiles this schema on its own for 3.1.
			if _, schema := resolved.(*openapi3.Schema); schema {
				name := r.recursive[target]
				for name == "" || r.components[name] != nil {
					name = fmt.Sprintf("MCPRecursive%d", r.nextID)
					r.nextID++
				}
				r.recursive[target] = name
				target = "#/components/schemas/" + name
			}
			return map[string]any{"$ref": target}, nil
		}
		r.ancestors[resolved] = path
		defer delete(r.ancestors, resolved)
		return r.expand(resolved, path)
	}
	if props, ok := value.(*openapi3.AdditionalProperties); ok && props.Schema != nil {
		return r.expand(props.Schema, path)
	}
	if item, ok := value.(*openapi3.PathItem); ok && item.Ref != "" {
		local := *item
		local.Ref = ""
		return r.expand(&local, path)
	}
	if m, ok := value.(yaml.Marshaler); ok {
		raw, err := m.MarshalYAML()
		if err != nil {
			return nil, err
		}
		if object, ok := raw.(map[string]any); ok {
			restorePresentFields(v, object)
		}
		return r.expand(raw, path)
	}
	switch v.Kind() {
	case reflect.Map:
		out := make(map[string]any, v.Len())
		for it := v.MapRange(); it.Next(); {
			key := it.Key().String()
			child, err := r.expand(it.Value().Interface(), path+"/"+pointerToken(key))
			if err != nil {
				return nil, err
			}
			out[key] = child
		}
		return out, nil
	case reflect.Slice:
		out := make([]any, v.Len())
		for i := range out {
			child, err := r.expand(v.Index(i).Interface(), fmt.Sprintf("%s/%d", path, i))
			if err != nil {
				return nil, err
			}
			out[i] = child
		}
		return out, nil
	}
	return value, nil
}

// kin-openapi's marshaler elides zero values. Origins identify the keys the
// author actually wrote, including keys on externally referenced objects.
func restorePresentFields(value reflect.Value, object map[string]any) {
	value = reflect.Indirect(value)
	if value.Kind() != reflect.Struct {
		return
	}
	field := value.FieldByName("Origin")
	if !field.IsValid() || !field.CanInterface() {
		return
	}
	origin, _ := field.Interface().(*openapi3.Origin)
	if origin == nil {
		return
	}
	for _, field := range reflect.VisibleFields(value.Type()) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if _, exists := object[name]; exists || name == "" || name == "-" || !field.IsExported() {
			continue
		}
		if _, written := origin.Fields.Lookup(name); written {
			object[name] = value.FieldByIndex(field.Index).Interface()
		}
	}
}
