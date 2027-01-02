package openapicompiler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/stretchr/testify/require"
)

// legacyBundleResolver captures the supplied documents through the same
// normalization and resolver setup used by the compiler.
func legacyBundleResolver(t *testing.T, acquired openapisource.Acquired) *openapisource.ReferenceResolver {
	t.Helper()
	source := normalizeOperationsForTest(t, acquired)
	resolver, err := openapisource.NewReferenceResolver(t.Context(), source, operationReferenceLimitsForTest())
	require.NoError(t, err)
	return resolver
}

// legacyBundleLimitsForTest leaves room to materialize the fixture schemas
// and serialize their rewritten definitions.
func legacyBundleLimitsForTest() LegacySchemaBundleLimits {
	return LegacySchemaBundleLimits{JSON: legacySchemaLimitsForTest(), MaxReferences: 16}
}

// TestBundleLegacySchemaRecursiveAliases verifies that shared and mutually
// recursive schemas become a finite graph of local references.
func TestBundleLegacySchemaRecursiveAliases(t *testing.T) {
	resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
		"openapi":"3.0.4",
		"components":{"schemas":{
			"Node":{
				"type":"object",
				"required":["name"],
				"properties":{
					"zLast":{"$ref":"#/components/schemas/Flag"},
					"name":{"type":"string"},
					"next":{"$ref":"#/components/schemas/Node"},
					"leaf":{"$ref":"#/components/schemas/Leaf"},
					"aAlias":{"$ref":"#/components/schemas/%4Ceaf","type":"number"}
				},
				"example":{"$ref":"unused-example.json"},
				"x-metadata":{"$ref":"unused-extension.json"}
			},
			"Leaf":{
				"type":"object",
				"properties":{"owner":{"$ref":"#/components/schemas/Node"}}
			},
			"Flag":{"type":"boolean"}
		}}
	}`)})
	root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Node"}

	// Both spellings refer to the same captured leaf. Legacy ref siblings
	// drop out, while the references in annotation data stay literal.
	bundled, err := BundleLegacySchema(t.Context(), resolver, root, legacyBundleLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{
		"type":"object",
		"required":["name"],
		"properties":{
			"aAlias":{"$ref":"#/$defs/schema1"},
			"leaf":{"$ref":"#/$defs/schema1"},
			"name":{"type":"string"},
			"next":{"$ref":"#"},
			"zLast":{"$ref":"#/$defs/schema2"}
		},
		"example":{"$ref":"unused-example.json"},
		"x-metadata":{"$ref":"unused-extension.json"},
		"$defs":{
			"schema1":{"type":"object","properties":{"owner":{"$ref":"#"}}},
			"schema2":{"type":"boolean"}
		}
	}`, string(bundled))
	for range 8 {
		// Definition names stay stable across repeated traversals.
		repeated, err := BundleLegacySchema(t.Context(), resolver, root, legacyBundleLimitsForTest())
		require.NoError(t, err)
		require.Equal(t, bundled, repeated)
	}

	// The Tool validator resolves the cycle locally and applies the root
	// constraints again to each finite descendant instance.
	schema, err := tools.CompileOutputSchemaWithContext(t.Context(), bundled)
	require.NoError(t, err)
	require.NoError(t, schema.Validate(map[string]any{
		"name": "outer",
		"next": map[string]any{"name": "next"},
		"aAlias": map[string]any{
			"owner": map[string]any{"name": "owner"},
		},
		"zLast": true,
	}))
	require.Error(t, schema.Validate(map[string]any{
		"name": "outer",
		"leaf": map[string]any{"owner": map[string]any{}},
	}))
}

// TestBundleLegacySchemaSwaggerTuplePointer verifies that references select
// physical positions in the capture, even when conversion renames a keyword.
func TestBundleLegacySchemaSwaggerTuplePointer(t *testing.T) {
	resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
		"swagger":"2.0",
		"definitions":{"Tuple%":{
			"type":"array",
			"items":[
				{"type":"string","minLength":2},
				{"$ref":"#/definitions/Tuple%25/items/0"}
			]
		}}
	}`)})

	// The link targets items/0 in the capture, where the source still uses
	// Swagger's tuple syntax, even though the bundled schema uses prefixItems.
	// The caller passes a decoded pointer, including the literal percent sign.
	root := openapisource.SchemaLocation{JSONPointer: "/definitions/Tuple%"}
	bundled, err := BundleLegacySchema(t.Context(), resolver, root, legacyBundleLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{
		"type":"array",
		"prefixItems":[
			{"type":"string","minLength":2},
			{"$ref":"#/$defs/schema1"}
		],
		"$defs":{"schema1":{"type":"string","minLength":2}}
	}`, string(bundled))

	// Only the first two positions carry the string constraint.
	schema, err := tools.CompileOutputSchemaWithContext(t.Context(), bundled)
	require.NoError(t, err)
	require.NoError(t, schema.Validate([]any{"first", "second", true}))
	require.Error(t, schema.Validate([]any{"first", "x"}))
}

// TestBundleLegacySchemaCapturedVersions checks that a complete document
// supplies its own version, while a bare fragment inherits it.
func TestBundleLegacySchemaCapturedVersions(t *testing.T) {
	const recordURI = "https://provider.example/models/specs/external.json"
	const recordPointer = "/components/schemas/Record"
	const swaggerEntry = `{"swagger":"2.0","definitions":{"Root":{
		"$ref":"specs/external.json#` + recordPointer + `"
	}}}`
	references := map[string][]byte{
		recordURI: []byte(`{
			"openapi":"3.0.4",
			"components":{"schemas":{"Record":{
				"type":"object","nullable":true,
				"properties":{"label":{"$ref":"../label.json"}}
			}}}
		}`),
		"https://provider.example/models/label.json": []byte(`{
			"$ref":"types/label.json#/Label","openapi":"3.2.1"
		}`),
		"https://provider.example/models/types/label.json": []byte(`{
			"Label":{"type":"string","nullable":true}
		}`),
	}
	for _, tc := range []struct {
		name, entry string
		root        openapisource.SchemaLocation
	}{
		{"reference from Swagger", swaggerEntry, openapisource.SchemaLocation{JSONPointer: "/definitions/Root"}},
		{"direct selection from a modern capture", `{"openapi":"3.2.1"}`, openapisource.SchemaLocation{DocumentURI: recordURI, JSONPointer: recordPointer}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Select the legacy schema either through an entry reference or
			// by its physical location in a capture with a modern entry.
			resolver := legacyBundleResolver(t, openapisource.Acquired{
				DocumentURI: "https://provider.example/download/openapi.json",
				BaseURI:     "https://provider.example/models/index.json",
				Document:    []byte(tc.entry),
				References:  references,
			})
			bundled, err := BundleLegacySchema(t.Context(), resolver, tc.root, legacyBundleLimitsForTest())
			require.NoError(t, err)
			require.NotContains(t, string(bundled), "provider.example")

			// The relative links follow their captured bases and inherit the
			// record's nullable rules. The alias's openapi sibling is ignored.
			schema, err := tools.CompileOutputSchemaWithContext(t.Context(), bundled)
			require.NoError(t, err)
			require.NoError(t, schema.Validate(nil))
			require.NoError(t, schema.Validate(map[string]any{"label": nil}))
			require.Error(t, schema.Validate(map[string]any{"label": json.Number("1")}))
		})
	}
}

// TestBundleLegacySchemaRejectsUnusableReferences checks that unavailable,
// malformed, and unsupported captured references fail without a partial bundle.
func TestBundleLegacySchemaRejectsUnusableReferences(t *testing.T) {
	const capturedURI = "https://provider.example/captured.json"
	for _, tc := range []struct {
		name      string
		reference string
		want      error
	}{
		{"missing document", "https://provider.example/missing.json?token=private", openapisource.ErrReferenceDocumentNotFound},
		{"missing target", capturedURI + "#/private", openapisource.ErrReferenceTargetNotFound},
		{"malformed reference", "https://provider.example/bad uri?token=private", openapisource.ErrInvalidReferenceURI},
		{"unsupported modern target", capturedURI + "#/components/schemas/Value", ErrUnsupportedLegacySchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := legacyBundleResolver(t, openapisource.Acquired{
				Document: []byte(`{"openapi":"3.0.4","components":{"schemas":{"Root":{
					"$ref":"` + tc.reference + `"
				}}}}`),
				References: map[string][]byte{
					capturedURI: []byte(`{"openapi":"3.1.2","components":{"schemas":{"Value":{"type":"string"}}}}`),
				},
			})

			// Preserve the error category without revealing private source data.
			root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Root"}
			bundled, err := BundleLegacySchema(t.Context(), resolver, root, legacyBundleLimitsForTest())
			require.ErrorIs(t, err, tc.want)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, bundled)
		})
	}
}

// TestBundleLegacySchemaLimits exercises the count and aggregate byte budgets
// independently of the size of the final converted schema.
func TestBundleLegacySchemaLimits(t *testing.T) {
	t.Run("repeated references count as separate edges", func(t *testing.T) {
		resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
			"swagger":"2.0",
			"definitions":{
				"Root":{"properties":{
					"a":{"$ref":"#/definitions/Value"},
					"b":{"$ref":"#/definitions/Value"},
					"c":{"$ref":"#/definitions/Value"}
				}},
				"Value":{"type":"string"}
			}
		}`)})
		root := openapisource.SchemaLocation{JSONPointer: "/definitions/Root"}
		limits := legacyBundleLimitsForTest()

		// Three links fit exactly, although they share a target.
		limits.MaxReferences = 3
		_, err := BundleLegacySchema(t.Context(), resolver, root, limits)
		require.NoError(t, err)
		limits.MaxReferences = 2
		bundled, err := BundleLegacySchema(t.Context(), resolver, root, limits)
		require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
		require.Nil(t, bundled)
	})

	t.Run("aggregate source bytes", func(t *testing.T) {
		// Two spellings materialize the same captured reference object. Its
		// sibling is discarded, so the aggregate source can exceed the bundle.
		alias := `{"$ref":"#/definitions/Value","description":"` + strings.Repeat("x", 280) + `"}`
		resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
			"swagger":"2.0",
			"definitions":{
				"Root":{"allOf":[{"$ref":"#/definitions/A"},{"$ref":"#/definitions/%41"}]},
				"A":` + alias + `,
				"Value":{"type":"string"}
			}
		}`)})
		root := openapisource.SchemaLocation{JSONPointer: "/definitions/Root"}
		limits := legacyBundleLimitsForTest()
		bundled, err := BundleLegacySchema(t.Context(), resolver, root, limits)
		require.NoError(t, err)
		limits.JSON.MaxBytes = 500
		require.Less(t, len(alias), limits.JSON.MaxBytes)
		require.Less(t, len(bundled), limits.JSON.MaxBytes)

		// Both copies must be counted, even though they lead to one schema.
		bundled, err = BundleLegacySchema(t.Context(), resolver, root, limits)
		require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
		require.Nil(t, bundled)
	})

	t.Run("output bytes", func(t *testing.T) {
		resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
			"swagger":"2.0","S":{"$ref":"#/A"},"A":{"type":"string"}
		}`)})
		root := openapisource.SchemaLocation{JSONPointer: "/S"}
		limits := legacyBundleLimitsForTest()
		bundled, err := BundleLegacySchema(t.Context(), resolver, root, limits)
		require.NoError(t, err)

		// Rewriting the reference and adding a definition grow the schema
		// beyond the compact source even when all targets fit the budget.
		limits.JSON.MaxBytes = len(bundled) - 1
		bundled, err = BundleLegacySchema(t.Context(), resolver, root, limits)
		require.ErrorIs(t, err, common.ErrJSONDecodeLimit)
		require.Nil(t, bundled)
	})
}

// TestBundleLegacySchemaCancellation checks that canceled work returns no
// schema even when only the entry point needs to be processed.
func TestBundleLegacySchemaCancellation(t *testing.T) {
	resolver := legacyBundleResolver(t, openapisource.Acquired{Document: []byte(`{
		"swagger":"2.0","definitions":{"Root":{"type":"string"}}
	}`)})
	root := openapisource.SchemaLocation{JSONPointer: "/definitions/Root"}

	// Cancel before resolving the first schema.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	bundled, err := BundleLegacySchema(ctx, resolver, root, legacyBundleLimitsForTest())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, bundled)
}
