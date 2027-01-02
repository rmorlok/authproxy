package openapicompiler

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/stretchr/testify/require"
)

const (
	openAPI31DialectForTest = "https://spec.openapis.org/oas/3.1/dialect/base"
	openAPI32DialectForTest = "https://spec.openapis.org/oas/3.2/dialect/2026-02-26"
)

// TestNormalizeModernSchemaAssertions checks that the Tool validator evaluates
// modern $ref siblings, type unions, and native numeric exclusive bounds.
func TestNormalizeModernSchemaAssertions(t *testing.T) {
	for _, fixture := range []struct{ version, dialect string }{
		{"3.1.2", openAPI31DialectForTest},
		{"3.2.1", openAPI32DialectForTest},
	} {
		t.Run(fixture.version, func(t *testing.T) {
			// Select a schema that takes its dialect from the captured OpenAPI document.
			const pointer = "/components/schemas/Value"
			capture := normalizeOperationsForTest(t, openapisource.Acquired{Document: []byte(`{
				"openapi":"` + fixture.version + `",
				"jsonSchemaDialect":"` + fixture.dialect + `",
				"components":{"schemas":{"Value":{
					"$id":"https://provider.example/schema/value.json",
					"$vocabulary":{"urn:provider:custom":true},
					"$ref":"#/$defs/AllowedTypes",
					"$defs":{"AllowedTypes":{"type":["integer","string"]}},
					"exclusiveMinimum":9007199254740993,
					"minLength":3
				}}}
			}`)})
			documents, err := openapisource.NewReferenceResolver(t.Context(), capture, operationReferenceLimitsForTest())
			require.NoError(t, err)
			location := openapisource.SchemaLocation{JSONPointer: pointer}
			index, err := documents.IndexSchemas(t.Context(), []openapisource.SchemaLocation{location}, openapisource.SchemaReferenceLimits{
				MaxSchemas:    16,
				MaxIndexBytes: 4096,
			})
			require.NoError(t, err)
			source, err := index.Lookup(t.Context(), location)
			require.NoError(t, err)
			require.Equal(t, fixture.dialect, source.Dialect)
			referenced, err := index.Resolve(t.Context(), location, "#/$defs/AllowedTypes")
			require.NoError(t, err)
			require.Equal(t, pointer+"/$defs/AllowedTypes", referenced.JSONPointer)

			// The instance validator uses the implicit native dialect and its
			// vocabularies. A source $vocabulary affects only metaschemas.
			normalized, err := NormalizeModernSchema(t.Context(), source, operationReferenceLimitsForTest().JSON)
			require.NoError(t, err)
			require.NotContains(t, string(normalized), `"$schema"`)
			require.NotContains(t, string(normalized), `"$vocabulary"`)
			require.Contains(t, string(source.Value), `"$vocabulary"`)
			require.Contains(t, string(normalized), `"exclusiveMinimum":9007199254740993`)

			// Siblings restrict the types admitted by $ref.
			validator, err := tools.CompileOutputSchemaWithContext(t.Context(), normalized)
			require.NoError(t, err)
			require.NoError(t, validator.Validate("abc"))
			require.Error(t, validator.Validate("ab"))
			require.NoError(t, validator.Validate(json.Number("9007199254740994")))
			require.Error(t, validator.Validate(json.Number("9007199254740993")))
			require.Error(t, validator.Validate(nil))
		})
	}
}

// TestNormalizeModernSchemaDeclarations checks that normalization rewrites
// resource declarations while leaving structural keywords and literal data intact.
func TestNormalizeModernSchemaDeclarations(t *testing.T) {
	const data = `{"$schema":"https://private.example/dialect","$id":"data","$vocabulary":true,"dependencies":true}`
	const sourceJSON = `{
		"$schema":"` + openAPI31DialectForTest + `#",
		"$id":"https://example.test/root.json",
		"$dynamicAnchor":"root",
		"$defs":{"Child":{
			"$id":"child.json",
			"$schema":"` + openAPI32DialectForTest + `",
			"$anchor":"child",
			"$dynamicRef":"root.json#root",
			"readOnly":true,
			"type":"string",
			"nullable":true
		}},
		"example":` + data + `,
		"examples":[` + data + `],
		"default":` + data + `,
		"x-provider-data":` + data + `
	}`
	source := &openapisource.SchemaTarget{
		ReferenceTarget: openapisource.ReferenceTarget{Value: common.RawJSON(sourceJSON)},
		Dialect:         openAPI31DialectForTest + "#",
	}

	// Convert both dialect declarations without changing the captured input.
	normalized, err := NormalizeModernSchema(t.Context(), source, operationReferenceLimitsForTest().JSON)
	require.NoError(t, err)
	require.Equal(t, sourceJSON, string(source.Value))
	require.Equal(t, openAPI31DialectForTest+"#", source.Dialect)

	// Keep references and annotations for later compilation. In a modern
	// schema, nullable leaves the type declaration as written.
	require.JSONEq(t, `{
		"$schema":"`+openapisource.JSONSchema202012Dialect+`",
		"$id":"https://example.test/root.json",
		"$dynamicAnchor":"root",
		"$defs":{"Child":{
			"$id":"child.json",
			"$schema":"`+openapisource.JSONSchema202012Dialect+`",
			"$anchor":"child",
			"$dynamicRef":"root.json#root",
			"readOnly":true,
			"type":"string",
			"nullable":true
		}},
		"example":`+data+`,
		"examples":[`+data+`],
		"default":`+data+`,
		"x-provider-data":`+data+`
	}`, string(normalized))
}

// TestNormalizeModernSchemaBooleans verifies that a boolean stays a schema
// literal with its original validation behavior.
func TestNormalizeModernSchemaBooleans(t *testing.T) {
	for _, literal := range []string{"true", "false"} {
		t.Run(literal, func(t *testing.T) {
			// A boolean schema can have an effective dialect without an explicit marker.
			source := &openapisource.SchemaTarget{
				ReferenceTarget: openapisource.ReferenceTarget{Value: common.RawJSON(literal)},
				Dialect:         openAPI32DialectForTest,
			}
			normalized, err := NormalizeModernSchema(t.Context(), source, operationReferenceLimitsForTest().JSON)
			require.NoError(t, err)
			require.Equal(t, literal, string(normalized))

			// The native Tool validator accepts every value for true and none for false.
			validator, err := tools.CompileOutputSchemaWithContext(t.Context(), normalized)
			require.NoError(t, err)
			err = validator.Validate("any value")
			if literal == "true" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// TestNormalizeModernSchemaRejectsInvalid checks unsupported dialects and
// keywords, invalid schema positions, and redaction of private input.
func TestNormalizeModernSchemaRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		dialect string
		wantErr error
	}{
		{"unsupported effective dialect", `{}`, "https://private.example/dialect?token=private", openapisource.ErrUnsupportedSchemaDialect},
		{"unsupported root declaration", `{"$schema":"https://private.example/dialect?token=private"}`, openAPI32DialectForTest, openapisource.ErrUnsupportedSchemaDialect},
		{"nonstring declaration", `{"$schema":null}`, openAPI32DialectForTest, openapisource.ErrUnsupportedSchemaDialect},
		{"unsupported nested resource declaration", `{"$defs":{"Child":{"$id":"child.json","$schema":"https://private.example/dialect"}}}`, openAPI32DialectForTest, openapisource.ErrUnsupportedSchemaDialect},
		{"nested declaration outside a resource", `{"properties":{"private":{"$schema":"` + openAPI31DialectForTest + `"}}}`, openAPI32DialectForTest, openapisource.ErrInvalidSchemaDialectLocation},
		{"invalid JSON", `{"$schema":private}`, openAPI32DialectForTest, nil},
		{"invalid root value", `"private"`, openAPI32DialectForTest, nil},
		{"invalid subschema value", `{"items":"private"}`, openAPI32DialectForTest, nil},
		{"legacy dependencies", `{"dependencies":{"private":{"type":"string"}}}`, openAPI32DialectForTest, ErrUnsupportedModernSchema},
		{"legacy additionalItems", `{"additionalItems":{"$id":"private"}}`, openAPI32DialectForTest, ErrUnsupportedModernSchema},
		{"legacy recursive reference", `{"$recursiveRef":"private"}`, openAPI32DialectForTest, ErrUnsupportedModernSchema},
		{"legacy recursive anchor", `{"$recursiveAnchor":true}`, openAPI32DialectForTest, ErrUnsupportedModernSchema},
		{"nonstandard regexProperties", `{"regexProperties":true}`, openAPI32DialectForTest, ErrUnsupportedModernSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail without a partial schema or any diagnostic from provider content.
			source := &openapisource.SchemaTarget{
				ReferenceTarget: openapisource.ReferenceTarget{Value: common.RawJSON(tc.raw)},
				Dialect:         tc.dialect,
			}
			normalized, err := NormalizeModernSchema(t.Context(), source, operationReferenceLimitsForTest().JSON)
			require.Error(t, err)
			require.Nil(t, normalized)
			require.NotContains(t, err.Error(), "private")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
		})
	}
}

// TestNormalizeModernSchemaLimits covers input decoding, output bytes, and
// cancellation even when all of the schema's contents are annotations.
func TestNormalizeModernSchemaLimits(t *testing.T) {
	source := &openapisource.SchemaTarget{
		ReferenceTarget: openapisource.ReferenceTarget{Value: common.RawJSON(`{"example":{"name":"<value>"}}`)},
		Dialect:         openAPI32DialectForTest,
	}
	for _, tc := range []struct {
		name   string
		limits common.JSONDecodeLimits
	}{
		{"input bytes", common.JSONDecodeLimits{MaxBytes: len(source.Value) - 1, MaxDepth: 16, MaxValues: 16}},
		{"annotation depth", common.JSONDecodeLimits{MaxBytes: 256, MaxDepth: 1, MaxValues: 16}},
		{"annotation values", common.JSONDecodeLimits{MaxBytes: 256, MaxDepth: 16, MaxValues: 2}},
		{"output bytes after escaping", common.JSONDecodeLimits{MaxBytes: len(source.Value), MaxDepth: 16, MaxValues: 16}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The limit error is shared by both decoding and conversion.
			normalized, err := NormalizeModernSchema(t.Context(), source, tc.limits)
			require.ErrorIs(t, err, common.ErrJSONDecodeLimit)
			require.Nil(t, normalized)
		})
	}

	// A canceled import discards the result even when there is little work to do.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	normalized, err := NormalizeModernSchema(ctx, source, operationReferenceLimitsForTest().JSON)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, normalized)
}
