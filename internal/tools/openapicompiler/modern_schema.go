package openapicompiler

import (
	"context"
	"errors"
	"fmt"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

// ErrUnsupportedModernSchema identifies a keyword that the native validation
// path cannot compile with its source semantics.
var ErrUnsupportedModernSchema = errors.New("unsupported modern OpenAPI schema keyword")

// NormalizeModernSchema prepares a selected OpenAPI 3.1 or 3.2 schema for
// native JSON Schema 2020-12 validation. The indexed source retains the
// original dialect and source location. Conversion replaces dialect URI
// declarations, preserves OpenAPI annotations and reference keywords, and
// performs no I/O. Limits bound decoding and MaxBytes also bounds the output.
// Resolve and bundle references before compiling the result as a validator.
func NormalizeModernSchema(
	ctx context.Context,
	source *openapisource.SchemaTarget,
	limits common.JSONDecodeLimits,
) (common.RawJSON, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if source == nil {
		return nil, openapisource.ErrInvalidSchemaLocation
	}

	if _, err := openapisource.ParseSchemaDialect(source.Dialect); err != nil {
		return nil, err
	}

	value, err := decodeSchemaJSON(ctx, source.Value, limits)
	if err != nil {
		return nil, err
	}

	if err := convertModernSchemaNode(ctx, value, true); err != nil {
		return nil, err
	}

	return encodeSchemaJSON(ctx, value, limits.MaxBytes)
}

// convertModernSchemaNode rewrites recognized dialect markers in the private
// tree. The supported OpenAPI dialects add optional annotation keywords to
// 2020-12 and share its validation rules and subschema positions.
func convertModernSchemaNode(ctx context.Context, value any, root bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch schema := value.(type) {
	case bool:
		return nil
	case map[string]any:
		if err := normalizeModernSchemaObject(schema, root); err != nil {
			return err
		}

		return openapisource.VisitSchemaChildren(schema, func(_ string, child any) error {
			return convertModernSchemaNode(ctx, child, false)
		})
	default:
		return openapisource.ErrInvalidSchemaLocation
	}
}

// normalizeModernSchemaObject applies the native dialect rules at one schema
// object. The caller walks child schema positions and handles resource links.
func normalizeModernSchemaObject(schema map[string]any, root bool) error {
	if declaration, explicit := schema["$schema"]; explicit {
		if _, resource := schema["$id"].(string); !root && !resource {
			return openapisource.ErrInvalidSchemaDialectLocation
		}
		if _, err := openapisource.ParseSchemaDialect(declaration); err != nil {
			return err
		}
		schema["$schema"] = openapisource.JSONSchema202012Dialect
	}

	// $vocabulary only declares requirements for metaschemas. These copies
	// validate instances, so keep the fixed dialect's vocabularies.
	delete(schema, "$vocabulary")

	// The native validator recognizes extensions and keywords from older
	// drafts. Doing so could add assertions or schema locations absent from
	// the source dialect, so require their modern equivalents.
	for _, keyword := range [...]string{
		"dependencies",
		"additionalItems",
		"$recursiveRef",
		"$recursiveAnchor",
		"regexProperties",
	} {
		if _, present := schema[keyword]; present {
			return fmt.Errorf("%s: %w", keyword, ErrUnsupportedModernSchema)
		}
	}
	return nil
}
