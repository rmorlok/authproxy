package openapicompiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rmorlok/authproxy/internal/schema/common"
)

// ErrUnsupportedLegacySchema identifies dialects or features outside the
// legacy Schema Object conversion. Media-specific schemas need codec context.
var ErrUnsupportedLegacySchema = errors.New("unsupported legacy OpenAPI schema")

// NormalizeLegacySchema translates one Swagger 2.0 or OpenAPI 3.0 Schema
// Object from a normalized capture into JSON Schema 2020-12 keyword forms.
// version is the source version of the document containing the schema. The
// depth and value limits bound decoding and MaxBytes bounds both input and
// output. The result retains unresolved reference text and directional
// annotations for later compilation. Conversion performs no I/O and returns
// no partial schema on failure.
func NormalizeLegacySchema(
	ctx context.Context,
	raw common.RawJSON,
	version string,
	limits common.JSONDecodeLimits,
) (common.RawJSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	family, err := legacySchemaVersion(version)
	if err != nil {
		return nil, err
	}

	value, err := decodeSchemaJSON(ctx, raw, limits)
	if err != nil {
		return nil, err
	}

	if err := convertLegacySchemaNode(ctx, value, family, nil); err != nil {
		return nil, err
	}

	return encodeSchemaJSON(ctx, value, limits.MaxBytes)
}

// legacySchemaVersion groups source versions with the same legacy dialect
// rules. Modern versions use a separate converter and reference resolver.
func legacySchemaVersion(version string) (documentVersion, error) {
	family, err := sourceDocumentVersion(version)
	if err != nil || (family != swagger2 && family != openAPI30) {
		return 0, fmt.Errorf("legacy conversion requires Swagger 2.0 or OpenAPI 3.0: %w", ErrUnsupportedLegacySchema)
	}
	return family, nil
}

// convertLegacySchemaNode rewrites one privately decoded Schema Object and
// its subschemas. A supplied rewriteRef receives only validated reference
// strings at actual schema positions. Errors omit authored field names.
func convertLegacySchemaNode(
	ctx context.Context,
	value any,
	family documentVersion,
	rewriteRef func(string) (string, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	schema, ok := value.(map[string]any)
	if !ok {
		return errors.New("legacy OpenAPI schema must be an object")
	}

	if rawRef, present := schema["$ref"]; present {
		ref, ok := rawRef.(string)
		if !ok {
			return errors.New("legacy OpenAPI schema $ref must be a string")
		}
		if rewriteRef != nil {
			var err error
			ref, err = rewriteRef(ref)
			if err != nil {
				return err
			}
		}

		// Legacy Reference Objects ignore siblings. Keeping them could add
		// assertions next to $ref under the 2020-12 evaluation rules.
		clear(schema)
		schema["$ref"] = ref
		return nil
	}

	// Visit only actual subschemas. Instance values in annotations and
	// extensions can use any field name, including a schema keyword.
	for _, keyword := range slices.Sorted(maps.Keys(schema)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		value := schema[keyword]

		switch keyword {
		case "properties":
			properties, ok := value.(map[string]any)
			if !ok {
				return errors.New("legacy OpenAPI schema properties must be an object")
			}
			for _, name := range slices.Sorted(maps.Keys(properties)) {
				if err := convertLegacySchemaNode(ctx, properties[name], family, rewriteRef); err != nil {
					return err
				}
			}
		case "allOf", "anyOf", "oneOf":
			if family == swagger2 && keyword != "allOf" {
				return fmt.Errorf("%s requires an OpenAPI 3.0 Schema Object: %w", keyword, ErrUnsupportedLegacySchema)
			}
			if err := convertLegacySchemaList(ctx, value, family, keyword, rewriteRef); err != nil {
				return err
			}
		case "items", "additionalProperties", "not":
			if _, ok := value.(bool); keyword == "additionalProperties" && ok {
				continue
			}
			if _, tuple := value.([]any); keyword == "items" && family == swagger2 && tuple {
				if err := convertLegacySchemaList(ctx, value, family, keyword, rewriteRef); err != nil {
					return err
				}
				// Swagger uses array-valued items for the tuple prefix. Both
				// dialects allow additional positions when left unspecified.
				schema["prefixItems"] = value
				delete(schema, "items")
				continue
			}
			if keyword == "not" && family == swagger2 {
				return fmt.Errorf("not requires an OpenAPI 3.0 Schema Object: %w", ErrUnsupportedLegacySchema)
			}
			if err := convertLegacySchemaNode(ctx, value, family, rewriteRef); err != nil {
				return err
			}
		case "exclusiveMinimum":
			if err := convertLegacyExclusiveBound(schema, family, "minimum", keyword); err != nil {
				return err
			}
		case "exclusiveMaximum":
			if err := convertLegacyExclusiveBound(schema, family, "maximum", keyword); err != nil {
				return err
			}
		case "nullable", "writeOnly", "deprecated":
			if family == swagger2 {
				return fmt.Errorf("%s requires an OpenAPI 3.0 Schema Object: %w", keyword, ErrUnsupportedLegacySchema)
			}
		case "type", "format", "title", "description", "default", "required", "enum",
			"minimum", "maximum", "multipleOf", "minLength", "maxLength", "pattern",
			"minItems", "maxItems", "uniqueItems", "minProperties", "maxProperties",
			"discriminator", "readOnly", "xml", "externalDocs", "example":
			// These fields have no dialect rewrite. Keep the annotations for
			// later compilation and leave metaschema validation to the validator.
		default:
			// An unknown legacy keyword could become an assertion in 2020-12.
			if !strings.HasPrefix(keyword, "x-") {
				return fmt.Errorf("schema contains a keyword outside its source dialect: %w", ErrUnsupportedLegacySchema)
			}
		}
	}
	if family == openAPI30 {
		return convertOpenAPI30Type(schema)
	}
	if schema["type"] == "file" {
		return fmt.Errorf("Swagger file schemas require media type handling: %w", ErrUnsupportedLegacySchema)
	}
	return nil
}

// convertLegacySchemaList rewrites the children of a legacy composition or
// Swagger tuple keyword, preserving their authored order.
func convertLegacySchemaList(
	ctx context.Context,
	value any,
	family documentVersion,
	keyword string,
	rewriteRef func(string) (string, error),
) error {
	children, ok := value.([]any)
	if !ok || len(children) == 0 {
		return fmt.Errorf("legacy OpenAPI schema %s must be a nonempty array", keyword)
	}

	for _, child := range children {
		if err := convertLegacySchemaNode(ctx, child, family, rewriteRef); err != nil {
			return err
		}
	}

	return nil
}

// convertLegacyExclusiveBound replaces a boolean exclusive flag and its
// bound with the equivalent 2020-12 numeric keyword without rounding it.
func convertLegacyExclusiveBound(
	schema map[string]any,
	family documentVersion,
	inclusive, exclusive string,
) error {
	flag, ok := schema[exclusive].(bool)
	if !ok {
		return fmt.Errorf("legacy OpenAPI schema %s must be a boolean", exclusive)
	}

	value, present := schema[inclusive]
	if !present && family == openAPI30 {
		// Draft Wright-00 gives an exclusive flag meaning only as part of its
		// corresponding bound. Swagger's Draft 4 requires the bound explicitly.
		delete(schema, exclusive)
		return nil
	}

	bound, ok := value.(json.Number)
	if !ok {
		return fmt.Errorf("legacy OpenAPI schema %s requires a numeric %s", exclusive, inclusive)
	}

	if flag {
		schema[exclusive] = bound
		delete(schema, inclusive)
	} else {
		delete(schema, exclusive)
	}

	return nil
}

// convertOpenAPI30Type applies nullable to the type at this schema node.
// Other constraints, such as enum or allOf, still apply to null.
func convertOpenAPI30Type(schema map[string]any) error {
	var nullable bool
	if flag, present := schema["nullable"]; present {
		var ok bool
		nullable, ok = flag.(bool)
		if !ok {
			return errors.New("OpenAPI 3.0 schema nullable must be a boolean")
		}
		delete(schema, "nullable")
	}

	rawType, present := schema["type"]
	if !present {
		return nil
	}

	name, _ := rawType.(string)
	switch name {
	case "array":
		if _, ok := schema["items"]; !ok {
			return errors.New("OpenAPI 3.0 array schema requires items")
		}
	case "boolean",
		"integer",
		"number",
		"object",
		"string":
	default:
		return errors.New("OpenAPI 3.0 schema type must name one of the supported primitive types")
	}
	if nullable {
		schema["type"] = []string{name, "null"}
	}

	return nil
}
