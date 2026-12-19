package tools

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// CompactSchema removes description and examples from known native JSON Schema
// locations, retaining validation constraints and ordinary data. A reference
// that might target an annotation, or whose target cannot be identified as an
// ordinary local pointer, leaves the source intact. The result always owns its
// bytes and fits the original document's size budget. Publication validates
// schema semantics separately; this projection does not compile the schema.
func CompactSchema(raw common.RawJSON) (common.RawJSON, error) {
	document, err := parseSchemaDocument(raw)
	if err != nil {
		return nil, err
	}

	if hasAmbiguousCompactReference(document) || !stripSchemaAnnotations(document) {
		return bytes.Clone(raw), nil
	}

	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(document); err != nil {
		return nil, err
	}

	compact := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))

	// Re-encoding some string spellings can expand the JSON. Preserve the
	// validated source if the projection would no longer be smaller.
	if len(compact) >= len(raw) {
		return bytes.Clone(raw), nil
	}

	return compact, nil
}

// hasAmbiguousCompactReference scans the entire document before stripping.
// References can reach nonstandard locations, including data under examples,
// so restricting this scan to recognized schema positions could miss a target.
func hasAmbiguousCompactReference(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			if key == "$ref" || key == "$dynamicRef" || key == "$recursiveRef" {
				ref, ok := child.(string)
				if !ok || !safeCompactReference(ref) {
					return true
				}
			}
			if hasAmbiguousCompactReference(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if hasAmbiguousCompactReference(child) {
				return true
			}
		}
	}
	return false
}

// safeCompactReference accepts a local pointer that cannot name an annotation
// being removed. URI fragments may escape pointer tokens with percent encoding
// in addition to JSON Pointer's ~1 and ~0 escaping. Named anchors and references
// to other bundled resources remain unmodified by compact projection.
func safeCompactReference(ref string) bool {
	if ref == "" || ref == "#" || ref == "#/" {
		return true
	}
	if !strings.HasPrefix(ref, "#") {
		return false
	}

	uri, err := url.Parse(ref)
	if err != nil || !strings.HasPrefix(uri.EscapedFragment(), "/") {
		return false
	}

	// Decode each fragment token without conflating a percent-escaped slash
	// in a property name with a pointer separator.
	tokens := strings.Split(uri.EscapedFragment()[1:], "/")
	for i, token := range tokens {
		token, err = url.PathUnescape(token)
		if err != nil {
			return false
		}

		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		tokens[i] = token
	}

	// A non-schema position can be a valid reference target too. For example,
	// #/properties could expose a property named const as a literal assertion.
	// Only ordinary pointers to known schema positions are safe to project.
	for len(tokens) > 0 {
		location := compactSchemaChildLocation(tokens[0])
		tokens = tokens[1:]
		switch location {
		case compactSchemaSingle, compactSchemaItems:
		case compactSchemaMap:
			if len(tokens) == 0 {
				return false
			}
			tokens = tokens[1:]
		case compactSchemaArray:
			if len(tokens) == 0 || !compactSchemaIndex(tokens[0]) {
				return false
			}
			tokens = tokens[1:]
		default:
			return false
		}
	}
	return true
}

// compactSchemaIndex recognizes an array offset in a schema pointer.
func compactSchemaIndex(token string) bool {
	index, err := strconv.Atoi(token)
	return err == nil && index >= 0 && strconv.Itoa(index) == token
}

// compactSchemaLocation describes the shape of child schemas at a recognized
// keyword. The same classification governs traversal and ordinary pointers.
type compactSchemaLocation uint8

const (
	compactSchemaUnknown compactSchemaLocation = iota
	compactSchemaSingle
	compactSchemaMap
	compactSchemaArray
	compactSchemaItems
)

// compactSchemaChildLocation classifies the schema-bearing keywords of the
// native compiler, including the legacy positions it continues to index.
func compactSchemaChildLocation(keyword string) compactSchemaLocation {
	switch keyword {
	case "properties",
		"patternProperties",
		"$defs",
		"definitions",
		"dependentSchemas",
		"dependencies":
		return compactSchemaMap
	case "allOf",
		"anyOf",
		"oneOf",
		"prefixItems":
		return compactSchemaArray
	case "items":
		// items is a single schema in 2020-12. The compiler also indexes
		// legacy tuple-form items; preserve the same schema positions.
		return compactSchemaItems
	case "additionalProperties",
		"additionalItems",
		"unevaluatedProperties",
		"unevaluatedItems",
		"propertyNames",
		"contains",
		"not",
		"if",
		"then",
		"else",
		"contentSchema":
		return compactSchemaSingle
	default:
		return compactSchemaUnknown
	}
}

// stripSchemaAnnotations walks the schema-bearing keywords recognized by the
// native compiler. It deletes annotations only from schema objects. Map keys
// naming properties and definitions, and values of const, default, enum, and
// extension keywords are ordinary data and remain intact. An unused bundled
// schema may declare another dialect, for which this traversal is undefined.
func stripSchemaAnnotations(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok || validateNativeSchemaDialect(schema) != nil {
		return false
	}

	_, hadDescription := schema["description"]
	_, hadExamples := schema["examples"]
	delete(schema, "description")
	delete(schema, "examples")

	changed := hadDescription || hadExamples

	for keyword, child := range schema {
		switch compactSchemaChildLocation(keyword) {
		case compactSchemaMap:
			if children, ok := child.(map[string]any); ok {
				for _, childSchema := range children {
					if stripSchemaAnnotations(childSchema) {
						changed = true
					}
				}
			}
		case compactSchemaArray, compactSchemaItems:
			if children, ok := child.([]any); ok {
				for _, childSchema := range children {
					if stripSchemaAnnotations(childSchema) {
						changed = true
					}
				}
			} else if keyword == "items" && stripSchemaAnnotations(child) {
				changed = true
			}
		case compactSchemaSingle:
			if stripSchemaAnnotations(child) {
				changed = true
			}
		}
	}
	
	return changed
}
