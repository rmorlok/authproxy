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

// modernBundleIndex builds the bounded source and schema indexes from the
// same kind of capture used by the OpenAPI compiler.
func modernBundleIndex(t *testing.T, capture openapisource.Acquired, roots ...openapisource.SchemaLocation) *openapisource.SchemaReferenceResolver {
	t.Helper()
	documents := legacyBundleResolver(t, capture)
	index, err := documents.IndexSchemas(t.Context(), roots, openapisource.SchemaReferenceLimits{
		MaxSchemas:    128,
		MaxIndexBytes: 16 * 1024,
	})
	require.NoError(t, err)
	return index
}

// modernBundleLimitsForTest bounds schema and reference work for the fixtures.
func modernBundleLimitsForTest() SchemaBundleLimits {
	return SchemaBundleLimits{JSON: operationReferenceLimitsForTest().JSON, MaxReferences: 64}
}

// TestBundleModernSchemaScopedAnchors checks that identical anchor references
// keep the meaning assigned by their respective source resource scopes.
func TestBundleModernSchemaScopedAnchors(t *testing.T) {
	root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Value"}
	index := modernBundleIndex(t, openapisource.Acquired{Document: []byte(`{
		"openapi":"3.1.2",
		"components":{"schemas":{"Value":{
			"$id":"https://private.example/rules/root.json",
			"type":"object",
			"required":["word","count"],
			"properties":{
				"word":{"$ref":"words.json","minLength":3},
				"count":{"$ref":"numbers.json","minimum":5}
			},
			"$defs":{
				"Words":{"$id":"words.json","$schema":"` + openAPI31DialectForTest + `","$ref":"#same","$defs":{
					"Target":{"$dynamicAnchor":"same","type":"string"}
				}},
				"Numbers":{"$id":"numbers.json","$ref":"#same","$defs":{
					"Target":{"$anchor":"same","type":"integer"}
				}}
			},
			"x-data":{"$id":"keep.json","$anchor":"keep","$dynamicRef":"keep#dynamic","$ref":"keep#static"}
		}}}
	}`)}, root)

	// Resolve links in the original resources and reuse both existing subtrees.
	// The former resource's dialect and base declarations leave the native copy.
	bundle, err := BundleModernSchema(t.Context(), index, root, modernBundleLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{
		"type":"object",
		"required":["word","count"],
		"properties":{
			"word":{"$ref":"#/$defs/Words","minLength":3},
			"count":{"$ref":"#/$defs/Numbers","minimum":5}
		},
		"$defs":{
			"Words":{"$ref":"#/$defs/Words/$defs/Target","$defs":{"Target":{"type":"string"}}},
			"Numbers":{"$ref":"#/$defs/Numbers/$defs/Target","$defs":{"Target":{"type":"integer"}}}
		},
		"x-data":{"$id":"keep.json","$anchor":"keep","$dynamicRef":"keep#dynamic","$ref":"keep#static"}
	}`, string(bundle))

	// The original scope and the ref siblings both constrain validation.
	validator, err := tools.CompileOutputSchemaWithContext(t.Context(), bundle)
	require.NoError(t, err)
	require.NoError(t, validator.Validate(map[string]any{"word": "yes", "count": json.Number("5")}))
	require.Error(t, validator.Validate(map[string]any{"word": "no", "count": json.Number("5")}))
	require.Error(t, validator.Validate(map[string]any{"word": "yes", "count": json.Number("4")}))
	require.Error(t, validator.Validate(map[string]any{"word": json.Number("5"), "count": "yes"}))
}

// TestBundleModernSchemaRecursiveAliases checks recursion, deduplication,
// boolean targets, and safe naming alongside authored definitions.
func TestBundleModernSchemaRecursiveAliases(t *testing.T) {
	const flagURI = "https://provider.example/schema/flags.json"
	root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Node"}
	permit := openapisource.SchemaLocation{DocumentURI: flagURI, JSONPointer: "/components/schemas/Permit"}
	deny := openapisource.SchemaLocation{DocumentURI: flagURI, JSONPointer: "/components/schemas/Deny"}
	index := modernBundleIndex(t, openapisource.Acquired{
		DocumentURI: "https://provider.example/schema/root.json",
		Document: []byte(`{
			"openapi":"3.2.1",
			"components":{"schemas":{"Node":{
				"$id":"node.json",
				"type":"object",
				"required":["label"],
				"properties":{
					"label":{"$ref":"#/$defs/schema1"},
					"special":{"$ref":"#/$defs/kind%20~1~0%25"},
					"next":{"$ref":"#"},
					"permit":{"$ref":"flags.json#/components/schemas/Permit","type":"integer"},
					"alias":{"$ref":"./flags.json#/components/schemas/%50ermit"},
					"deny":{"$ref":"flags.json#/components/schemas/Deny"}
				},
				"$defs":{"schema1":{"type":"string"},"kind /~%":{"type":"boolean"}}
			}}}
		}`),
		References: map[string][]byte{
			flagURI: []byte(`{"openapi":"3.2.1","components":{"schemas":{"Permit":true,"Deny":false}}}`),
		},
	}, root, permit, deny)

	// The escape sequence addresses the authored definition, while the two
	// external links to Permit share one new definition.
	bundle, err := BundleModernSchema(t.Context(), index, root, modernBundleLimitsForTest())
	require.NoError(t, err)
	var result struct {
		Definitions map[string]common.RawJSON `json:"$defs"`
		Properties  map[string]struct {
			Ref string `json:"$ref"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(bundle, &result))
	require.Len(t, result.Definitions, 4)
	require.JSONEq(t, `{"type":"string"}`, string(result.Definitions["schema1"]))
	require.Equal(t, result.Properties["permit"].Ref, result.Properties["alias"].Ref)
	require.Equal(t, "#", result.Properties["next"].Ref)

	// The original definitions and recursive structure still drive validation.
	validator, err := tools.CompileOutputSchemaWithContext(t.Context(), bundle)
	require.NoError(t, err)
	require.NoError(t, validator.Validate(map[string]any{
		"label": "outer", "next": map[string]any{"label": "inner"},
		"permit": json.Number("2"), "alias": "any value", "special": true,
	}))
	require.Error(t, validator.Validate(map[string]any{"label": "outer", "deny": true}))
	require.Error(t, validator.Validate(map[string]any{"label": "outer", "next": map[string]any{}}))
	require.Error(t, validator.Validate(map[string]any{"label": "outer", "special": "not boolean"}))
	for range 4 {
		// The generated pointers and document bytes are deterministic.
		repeated, err := BundleModernSchema(t.Context(), index, root, modernBundleLimitsForTest())
		require.NoError(t, err)
		require.Equal(t, bundle, repeated)
	}

	// Selecting an external boolean directly still yields a literal schema.
	literal, err := BundleModernSchema(t.Context(), index, deny, modernBundleLimitsForTest())
	require.NoError(t, err)
	require.Equal(t, "false", string(literal))
}

// TestBundleModernSchemaRejectsUnusableReferences verifies safe failures for
// malformed, missing, and unsupported dynamic links in schema positions.
func TestBundleModernSchemaRejectsUnusableReferences(t *testing.T) {
	root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Root"}
	for _, tc := range []struct {
		name     string
		schema   string
		expected error
	}{
		{"missing document", `{"$ref":"https://provider.example/absent?private-token"}`, openapisource.ErrReferenceDocumentNotFound},
		{"missing schema", `{"$ref":"#/components/schemas/private-token"}`, openapisource.ErrReferenceTargetNotFound},
		{"invalid reference", `{"$ref":"https://provider.example/private-token invalid"}`, openapisource.ErrInvalidReferenceURI},
		{"dynamic reference", `{"properties":{"value":{"$dynamicRef":"#private-token","$dynamicAnchor":"private-token"}}}`, ErrUnsupportedModernSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := modernBundleIndex(t, openapisource.Acquired{Document: []byte(`{
				"openapi":"3.2.1","components":{"schemas":{"Root":` + tc.schema + `}}
			}`)}, root)

			// No partial JSON or private source data escapes on failure.
			bundle, err := BundleModernSchema(t.Context(), index, root, modernBundleLimitsForTest())
			require.ErrorIs(t, err, tc.expected)
			require.NotContains(t, err.Error(), "private-token")
			require.Nil(t, bundle)
		})
	}
}

// TestBundleModernSchemaLimits checks that edges and materialized bytes
// consume aggregate budgets even when each captured target fits individually.
func TestBundleModernSchemaLimits(t *testing.T) {
	root := openapisource.SchemaLocation{JSONPointer: "/components/schemas/Root"}
	a := openapisource.SchemaLocation{JSONPointer: "/components/schemas/A"}
	b := openapisource.SchemaLocation{JSONPointer: "/components/schemas/B"}
	target := `{"type":"string","description":"` + strings.Repeat("x", 600) + `"}`
	index := modernBundleIndex(t, openapisource.Acquired{Document: []byte(`{
		"openapi":"3.2.1","components":{"schemas":{
			"Root":{"properties":{
				"a":{"$ref":"#/components/schemas/A"},
				"alias":{"$ref":"#/components/schemas/A"},
				"b":{"$ref":"#/components/schemas/B"}
			}},
			"A":` + target + `,"B":` + target + `
		}}
	}`)}, root, a, b)

	// Both spellings and repeated references count as schema edges.
	limits := modernBundleLimitsForTest()
	limits.MaxReferences = 3
	_, err := BundleModernSchema(t.Context(), index, root, limits)
	require.NoError(t, err)
	limits.MaxReferences = 2
	bundle, err := BundleModernSchema(t.Context(), index, root, limits)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Nil(t, bundle)

	// A single target fits under this byte limit, but the full graph does not.
	limits = modernBundleLimitsForTest()
	limits.JSON.MaxBytes = 1024
	_, err = BundleModernSchema(t.Context(), index, a, limits)
	require.NoError(t, err)
	bundle, err = BundleModernSchema(t.Context(), index, root, limits)
	require.ErrorIs(t, err, openapisource.ErrReferenceResolutionLimit)
	require.Nil(t, bundle)

	// Cancellation takes precedence before opening the first schema.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	bundle, err = BundleModernSchema(ctx, index, root, modernBundleLimitsForTest())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, bundle)
}
