package goapitomcp

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"

	"github.com/getkin/kin-openapi/openapi3"
	"go.yaml.in/yaml/v3"
)

// The Overlay engine edits YAML nodes in place. Remember the original property
// names by node identity so removing a parameter or a composition branch cannot
// shift another schema's removals onto a different array element.
type schemaProperties map[*yaml.Node][]string
type removedProperties map[*openapi3.Schema][]string

func walkMappings(node *yaml.Node, path string, visit func(*yaml.Node, string)) {
	switch node.Kind {
	case yaml.MappingNode:
		visit(node, path)
		for i := 0; i < len(node.Content); i += 2 {
			walkMappings(node.Content[i+1], path+"/"+pointerToken(node.Content[i].Value), visit)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			walkMappings(child, path+"/"+strconv.Itoa(i), visit)
		}
	}
}

func (before schemaProperties) remember(root *yaml.Node, matches []*yaml.Node) {
	selected := make(map[*yaml.Node]bool, len(matches))
	for _, n := range matches {
		selected[n] = true
	}
	walkMappings(root, "", func(node *yaml.Node, _ string) {
		for i := 0; i < len(node.Content); i += 2 {
			key, props := node.Content[i], node.Content[i+1]
			if key.Value != "properties" || props.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j < len(props.Content); j += 2 {
				name := props.Content[j]
				if selected[key] || selected[props] || selected[name] || selected[props.Content[j+1]] {
					before[node] = append(before[node], name.Value)
				}
			}
		}
	})
}

func mappingValuesByPath[T any](root *yaml.Node, prefix string, values map[*yaml.Node]T) map[string]T {
	if len(values) == 0 {
		return nil
	}
	paths := make(map[string]T, len(values))
	walkMappings(root, prefix, func(node *yaml.Node, path string) {
		if value, ok := values[node]; ok {
			paths[path] = value
		}
	})
	return paths
}

// Once discovery has been built, the private runtime schemas can express
// forbidden properties explicitly. HTTP parameter decoders then enforce the
// same exclusions for values supplied by headers or request hooks.
func (rules removedProperties) enforcePropertyExclusions() {
	deny := &openapi3.SchemaRef{Value: &openapi3.Schema{Always: openapi3.Ptr(false)}}
	for schema, names := range rules {
		if schema.Properties == nil {
			schema.Properties = make(openapi3.Schemas)
		}
		for _, name := range names {
			schema.Properties[name] = deny
		}
	}
}

// A byte string cannot be projected as an object without a media decoder.
func (rules removedProperties) checkOpaque(ref *openapi3.SchemaRef) error {
	if len(rules) == 0 || ref == nil {
		return nil
	}
	return ref.WalkSubtree(func(_ string, child *openapi3.SchemaRef) error {
		if len(rules[child.Value]) > 0 {
			return errors.New("cannot filter properties in an opaque body")
		}
		return nil
	})
}

// A multipart field can be described by a composition as well as a direct
// property. Check each applicable declaration before treating the part as text.
func (rules removedProperties) checkOpaquePart(ref *openapi3.SchemaRef, name string, seen []*openapi3.Schema) error {
	if len(rules) == 0 || ref == nil || ref.Value == nil || slices.Contains(seen, ref.Value) {
		return nil
	}
	s := ref.Value
	seen = append(seen, s)
	child := s.Properties[name]
	if child == nil {
		child = s.AdditionalProperties.Schema
	}
	if err := rules.checkOpaque(child); err != nil {
		return err
	}
	for pattern, child := range s.PatternProperties {
		if match, _ := regexp.MatchString(pattern, name); match {
			if err := rules.checkOpaque(child); err != nil {
				return err
			}
		}
	}
	for _, group := range []openapi3.SchemaRefs{s.AllOf, s.AnyOf, s.OneOf, {s.If, s.Then, s.Else}} {
		for _, branch := range group {
			if err := rules.checkOpaquePart(branch, name, seen); err != nil {
				return err
			}
		}
	}
	for _, branch := range s.DependentSchemas {
		if err := rules.checkOpaquePart(branch, name, seen); err != nil {
			return err
		}
	}
	return rules.checkOpaque(s.UnevaluatedProperties.Schema)
}

type removedField struct {
	object map[string]any
	name   string
	value  any
}

type projectionWalker struct {
	rules    removedProperties
	validate schemaValidator
}

func (rules removedProperties) fieldsIn(ref *openapi3.SchemaRef, value any, validate schemaValidator) []removedField {
	if len(rules) == 0 {
		return nil
	}
	walker := projectionWalker{rules: rules, validate: validate}
	return walker.walkValue(ref, value, nil, nil)
}

// Traverse the decoded JSON instance using the effective schema for this media
// type. Only explicitly removed fields are selected, including in dictionaries
// and arrays. Recursion into a child value starts a new composition chain.
func (w projectionWalker) walkValue(ref *openapi3.SchemaRef, value any, ancestors []*openapi3.Schema, evaluated map[any]bool) []removedField {
	if ref == nil || ref.Value == nil || slices.Contains(ancestors, ref.Value) {
		return nil
	}
	schema := ref.Value
	// unevaluatedProperties/Items depend on the keys or indices evaluated by
	// this schema and its successful branches at this particular instance.
	if schema.UnevaluatedProperties.Schema != nil || schema.UnevaluatedItems.Schema != nil || (evaluated != nil && (schema.UnevaluatedProperties.Has != nil || schema.UnevaluatedItems.Has != nil)) {
		parent := evaluated
		evaluated = make(map[any]bool)
		if parent != nil {
			defer maps.Copy(parent, evaluated)
		}
	}
	var fields []removedField
	ancestors = append(ancestors, schema)
	for _, branch := range schema.AllOf {
		fields = append(fields, w.walkValue(branch, value, ancestors, evaluated)...)
	}
	for _, choices := range []openapi3.SchemaRefs{schema.OneOf, schema.AnyOf} {
		for _, branch := range choices {
			candidate, _ := w.matchingBranch(branch, value, ancestors, evaluated, false)
			fields = append(fields, candidate...)
		}
	}
	if schema.If != nil {
		candidate, matched := w.matchingBranch(schema.If, value, ancestors, evaluated, true)
		fields = append(fields, candidate...)
		branch := schema.Else
		if matched {
			branch = schema.Then
		}
		fields = append(fields, w.walkValue(branch, value, ancestors, evaluated)...)
	}
	switch data := value.(type) {
	case map[string]any:
		fields = append(fields, w.objectFields(schema, data, ancestors, evaluated)...)
	case []any:
		fields = append(fields, w.arrayFields(schema, data, evaluated)...)
	}
	return fields
}

func (w projectionWalker) objectFields(schema *openapi3.Schema, data map[string]any, ancestors []*openapi3.Schema, evaluated map[any]bool) []removedField {
	var fields []removedField
	for name, branch := range schema.DependentSchemas {
		if _, present := data[name]; present {
			fields = append(fields, w.walkValue(branch, data, ancestors, evaluated)...)
		}
	}
	for name, item := range data {
		if slices.Contains(w.rules[schema], name) {
			fields = append(fields, removedField{data, name, item})
			continue
		}
		child := schema.Properties[name]
		applied := child != nil
		fields = append(fields, w.walkValue(child, item, nil, nil)...)
		for pattern, child := range schema.PatternProperties {
			if match, _ := regexp.MatchString(pattern, name); match {
				applied = true
				fields = append(fields, w.walkValue(child, item, nil, nil)...)
			}
		}
		if !applied && (schema.AdditionalProperties.Schema != nil || schema.AdditionalProperties.Has != nil) {
			applied = true
			fields = append(fields, w.walkValue(schema.AdditionalProperties.Schema, item, nil, nil)...)
		}
		if !applied && !evaluated[name] && (schema.UnevaluatedProperties.Schema != nil || schema.UnevaluatedProperties.Has != nil) {
			applied = true
			fields = append(fields, w.walkValue(schema.UnevaluatedProperties.Schema, item, nil, nil)...)
		}
		if applied && evaluated != nil {
			evaluated[name] = true
		}
	}
	return fields
}

func (w projectionWalker) arrayFields(schema *openapi3.Schema, data []any, evaluated map[any]bool) []removedField {
	var fields []removedField
	for i, item := range data {
		child := schema.Items
		if i < len(schema.PrefixItems) {
			child = schema.PrefixItems[i]
		}
		fields = append(fields, w.walkValue(child, item, nil, nil)...)
		candidate, contains := w.matchingBranch(schema.Contains, item, nil, nil, evaluated != nil)
		fields = append(fields, candidate...)
		applied := child != nil || contains
		if !applied && !evaluated[i] && (schema.UnevaluatedItems.Schema != nil || schema.UnevaluatedItems.Has != nil) {
			applied = true
			fields = append(fields, w.walkValue(schema.UnevaluatedItems.Schema, item, nil, nil)...)
		}
		if applied && evaluated != nil {
			evaluated[i] = true
		}
	}
	return fields
}

// A closed branch may match only after its removed fields are gone. Restore
// the original so every alternative is classified against the same instance.
func (w projectionWalker) matchingBranch(branch *openapi3.SchemaRef, value any, ancestors []*openapi3.Schema, evaluated map[any]bool, needMatch bool) ([]removedField, bool) {
	if branch == nil || branch.Value == nil || slices.Contains(ancestors, branch.Value) {
		return nil, false
	}
	var branchKeys map[any]bool
	if evaluated != nil {
		branchKeys = make(map[any]bool)
	}
	candidate := w.walkValue(branch, value, ancestors, branchKeys)
	if len(candidate) == 0 && evaluated == nil && !needMatch {
		return nil, false
	}
	for _, f := range candidate {
		delete(f.object, f.name)
	}
	matches := w.validate(branch, value) == nil
	for _, f := range candidate {
		f.object[f.name] = f.value
	}
	if !matches {
		return nil, false
	}
	if evaluated != nil {
		maps.Copy(evaluated, branchKeys)
	}
	return candidate, true
}
