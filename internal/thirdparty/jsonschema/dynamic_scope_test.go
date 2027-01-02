package jsonschema_test

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/thirdparty/jsonschema"
	"github.com/stretchr/testify/require"
)

const dynamicScopeURL = "https://example.test/bundle"

// compileDynamicScopeSchema compiles a document or one of its subschemas
// through the bounded compiler with external loading disabled.
func compileDynamicScopeSchema(t *testing.T, source, fragment string) *jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	compiler.LoadURL = func(string) (io.ReadCloser, error) {
		return nil, errors.New("unexpected external schema load")
	}
	require.NoError(t, compiler.AddResource(dynamicScopeURL, strings.NewReader(source)))
	schema, err := compiler.CompileWithLimits(t.Context(), dynamicScopeURL+fragment, ampleWork)
	require.NoError(t, err)
	return schema
}

// TestDynamicScopeExcludesUnrelatedResource verifies that an anchor in an
// unvisited embedded resource cannot change validation inside a recursive tree.
func TestDynamicScopeExcludesUnrelatedResource(t *testing.T) {
	const source = `{
		"$id":"https://example.test/bundle",
		"$ref":"tree",
		"$defs":{
			"Tree":{
				"$id":"tree",
				"$dynamicAnchor":"node",
				"type":"object",
				"properties":{"next":{"$dynamicRef":"#node"}}
			},
			"Unrelated":{
				"$id":"unrelated",
				"$dynamicAnchor":"node",
				"type":"integer"
			}
		}
	}`
	schema := compileDynamicScopeSchema(t, source, "")

	// The recursive link uses the tree's object type for each child.
	require.NoError(t, schema.ValidateWithLimits(t.Context(), map[string]any{"next": map[string]any{}}, ampleWork))
	require.IsType(t, &jsonschema.ValidationError{}, schema.ValidateWithLimits(t.Context(), map[string]any{"next": 1}, ampleWork))
}

// TestDynamicScopeIncludesSameResourceSibling checks that entering a
// subschema directly still makes the owning resource's anchors available.
func TestDynamicScopeIncludesSameResourceSibling(t *testing.T) {
	const source = `{
		"$id":"https://example.test/bundle",
		"$defs":{
			"Embedded":{
				"$id":"embedded",
				"$defs":{"Choice":{"$dynamicAnchor":"choice","type":"string"}},
				"properties":{"value":{"$dynamicRef":"fallback#choice"}}
			},
			"Fallback":{
				"$id":"fallback",
				"$dynamicAnchor":"choice",
				"type":"integer"
			}
		}
	}`
	schema := compileDynamicScopeSchema(t, source, "#/$defs/Embedded/properties/value")

	// The selected subschema evaluates a string through its sibling anchor.
	require.NoError(t, schema.ValidateWithLimits(t.Context(), "value", ampleWork))
	require.IsType(t, &jsonschema.ValidationError{}, schema.ValidateWithLimits(t.Context(), 1, ampleWork))
}

// TestDynamicScopeKeepsOutermostStaticTarget verifies that the outermost
// anchor wins even when it is also the reference's initial target.
func TestDynamicScopeKeepsOutermostStaticTarget(t *testing.T) {
	const source = `{
		"$id":"https://example.test/bundle",
		"$ref":"embedded#/properties/value",
		"$defs":{
			"Choice":{"$dynamicAnchor":"choice","type":"string"},
			"Embedded":{
				"$id":"embedded",
				"$defs":{"Choice":{"$dynamicAnchor":"choice","type":"integer"}},
				"properties":{"value":{"$dynamicRef":"https://example.test/bundle#choice"}}
			}
		}
	}`
	schema := compileDynamicScopeSchema(t, source, "")

	// The inner resource defines the same name but the outer string schema
	// takes precedence for this validation path.
	require.NoError(t, schema.ValidateWithLimits(t.Context(), "value", ampleWork))
	require.IsType(t, &jsonschema.ValidationError{}, schema.ValidateWithLimits(t.Context(), 1, ampleWork))
}

// TestDynamicScopeAcrossConditionalBranches checks that the containing
// resource stays in scope for either branch after the if resource finishes.
func TestDynamicScopeAcrossConditionalBranches(t *testing.T) {
	const source = `{
		"$id":"https://example.test/bundle",
		"type":"object",
		"if":{"$id":"condition","$dynamicAnchor":"conditionOnly","type":"object","required":["takeThen"]},
		"then":{"$ref":"branch"},
		"else":{"$ref":"branch"},
		"$defs":{
			"Choice":{"$dynamicAnchor":"choice","type":"string"},
			"Branch":{
				"$id":"branch",
				"properties":{
					"value":{"$dynamicRef":"fallback#choice"},
					"flag":{"$dynamicRef":"condition-fallback#conditionOnly"}
				}
			},
			"Fallback":{
				"$id":"fallback",
				"$dynamicAnchor":"choice",
				"type":"integer"
			},
			"ConditionFallback":{
				"$id":"condition-fallback",
				"$dynamicAnchor":"conditionOnly",
				"type":"boolean"
			}
		}
	}`
	schema := compileDynamicScopeSchema(t, source, "")

	for _, tc := range []struct {
		name     string
		takeThen bool
	}{
		{name: "then", takeThen: true},
		{name: "else"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := map[string]any{"value": "string", "flag": true}
			if tc.takeThen {
				value["takeThen"] = true
			}

			// The enclosing anchor supplies the string type. The condition
			// anchor has left the path, so flag uses the boolean fallback.
			require.NoError(t, schema.ValidateWithLimits(t.Context(), value, ampleWork))
			value["value"] = 1
			require.IsType(t, &jsonschema.ValidationError{}, schema.ValidateWithLimits(t.Context(), value, ampleWork))
		})
	}
}

// TestDynamicScopeLeavesPointerReferenceStatic checks that a JSON Pointer
// selects its target directly even when the target declares a dynamic anchor.
func TestDynamicScopeLeavesPointerReferenceStatic(t *testing.T) {
	const source = `{
		"$id":"https://example.test/bundle",
		"$dynamicRef":"embedded#/$defs/Choice",
		"$defs":{
			"Choice":{"$dynamicAnchor":"choice","type":"string"},
			"Embedded":{
				"$id":"embedded",
				"$defs":{"Choice":{"$dynamicAnchor":"choice","type":"integer"}}
			}
		}
	}`
	schema := compileDynamicScopeSchema(t, source, "")

	// The pointer retains the referenced integer constraint.
	require.NoError(t, schema.ValidateWithLimits(t.Context(), 1, ampleWork))
	require.IsType(t, &jsonschema.ValidationError{}, schema.ValidateWithLimits(t.Context(), "value", ampleWork))
}

// TestDynamicScopeRejectsDuplicateAnchors checks that ambiguous dynamic
// definitions in one resource fail at compile time.
func TestDynamicScopeRejectsDuplicateAnchors(t *testing.T) {
	compiler := jsonschema.NewCompiler()
	compiler.Draft = jsonschema.Draft2020
	require.NoError(t, compiler.AddResource(dynamicScopeURL, strings.NewReader(`{
		"$dynamicAnchor":"choice",
		"$defs":{"Choice":{"$dynamicAnchor":"choice"}}
	}`)))

	// Both anchors declare the same fragment of the same resource.
	schema, err := compiler.CompileWithLimits(t.Context(), dynamicScopeURL, ampleWork)
	require.ErrorContains(t, err, `duplicate dynamic anchor "choice"`)
	require.Nil(t, schema)
}
