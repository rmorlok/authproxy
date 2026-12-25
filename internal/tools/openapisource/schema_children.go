package openapisource

import (
	"strconv"
	"strings"
)

// schemaPointerTokenEscaper escapes property names for the JSON Pointer string form.
var schemaPointerTokenEscaper = strings.NewReplacer("~", "~0", "/", "~1")

// visitSchemaChildren visits the immediate child positions defined by the
// JSON Schema 2020-12 vocabularies, in unspecified order. Each suffix is a
// JSON Pointer relative to schema. Keyword containers and child values must
// have the expected shape. Examples, defaults, and extension values are opaque.
func visitSchemaChildren(
	schema map[string]any,
	visit func(pointerSuffix string, value any) error,
) error {
	visitChild := func(pointerSuffix string, value any) error {
		switch value.(type) {
		case map[string]any, bool:
			return visit(pointerSuffix, value)
		default:
			return ErrInvalidSchemaLocation
		}
	}

	// The standard metaschema retains definitions as a compatibility alias for $defs.
	for _, keyword := range []string{
		"$defs",
		"definitions",
		"dependentSchemas",
		"patternProperties",
		"properties",
	} {
		raw, present := schema[keyword]
		if !present {
			continue
		}
		children, ok := raw.(map[string]any)
		if !ok {
			return ErrInvalidSchemaLocation
		}
		for name, child := range children {
			if err := visitChild("/"+keyword+"/"+schemaPointerTokenEscaper.Replace(name), child); err != nil {
				return err
			}
		}
	}

	for _, keyword := range []string{"allOf", "anyOf", "oneOf", "prefixItems"} {
		raw, present := schema[keyword]
		if !present {
			continue
		}
		children, ok := raw.([]any)
		if !ok {
			return ErrInvalidSchemaLocation
		}
		for index, child := range children {
			if err := visitChild("/"+keyword+"/"+strconv.Itoa(index), child); err != nil {
				return err
			}
		}
	}

	// In 2020-12, items is a single schema and prefixItems describes tuple positions.
	for _, keyword := range []string{
		"additionalProperties",
		"contains",
		"contentSchema",
		"else",
		"if",
		"items",
		"not",
		"propertyNames",
		"then",
		"unevaluatedItems",
		"unevaluatedProperties",
	} {
		if child, present := schema[keyword]; present {
			if err := visitChild("/"+keyword, child); err != nil {
				return err
			}
		}
	}

	return nil
}
