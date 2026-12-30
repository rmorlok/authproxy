package openapicompiler

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/stretchr/testify/require"
)

// legacySchemaLimitsForTest leaves room for the fixtures and their converted
// schema while using the same bounded JSON decoder as the importer.
func legacySchemaLimitsForTest() common.JSONDecodeLimits {
	return common.JSONDecodeLimits{MaxBytes: 8192, MaxDepth: 32, MaxValues: 512}
}

// TestNormalizeLegacySchemaSwaggerBounds verifies that Swagger's exclusive
// flags become native bounds without rounding large numbers.
func TestNormalizeLegacySchemaSwaggerBounds(t *testing.T) {
	const original = `{"type":"number","minimum":9007199254740993.25,"exclusiveMinimum":true,"maximum":9007199254740994.25,"exclusiveMaximum":false,"x-nullable":true}`
	raw := common.RawJSON(original)

	// Move the lower bound and retain the inclusive upper bound. Vendor
	// extensions stay annotations and the caller retains the original bytes.
	normalized, err := NormalizeLegacySchema(t.Context(), raw, "2.0", legacySchemaLimitsForTest())
	require.NoError(t, err)
	require.Equal(t, original, string(raw))
	require.Contains(t, string(normalized), `"exclusiveMinimum":9007199254740993.25`)
	require.Contains(t, string(normalized), `"maximum":9007199254740994.25`)
	require.Contains(t, string(normalized), `"x-nullable":true`)

	// Validate exact decimal boundaries using the Tool validator that will
	// consume generated schemas after reference bundling.
	schema, err := tools.CompileOutputSchemaWithContext(t.Context(), normalized)
	require.NoError(t, err)
	require.Error(t, schema.Validate(json.Number("9007199254740993.25")))
	require.NoError(t, schema.Validate(json.Number("9007199254740993.26")))
	require.NoError(t, schema.Validate(json.Number("9007199254740994.25")))
	require.Error(t, schema.Validate(json.Number("9007199254740994.26")))
	require.Error(t, schema.Validate(nil))
}

// TestNormalizeLegacySchemaOpenAPIBoundsWithoutLimits verifies that OpenAPI
// 3.0 flags without a corresponding numeric bound leave the range open.
func TestNormalizeLegacySchemaOpenAPIBoundsWithoutLimits(t *testing.T) {
	raw := common.RawJSON(`{"type":"number","exclusiveMinimum":true,"exclusiveMaximum":false}`)

	// A flag only changes how an existing bound is interpreted.
	normalized, err := NormalizeLegacySchema(t.Context(), raw, "3.0.4", legacySchemaLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"number"}`, string(normalized))
}

// TestNormalizeLegacySchemaSwaggerTuple verifies that Swagger tuple items
// constrain positions while leaving later items unrestricted.
func TestNormalizeLegacySchemaSwaggerTuple(t *testing.T) {
	raw := common.RawJSON(`{"type":"array","items":[{"type":"string"},{"type":"number","minimum":5,"exclusiveMinimum":true}]}`)

	// Move the tuple to prefixItems and convert the nested numeric bound.
	normalized, err := NormalizeLegacySchema(t.Context(), raw, "2.0", legacySchemaLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"array","prefixItems":[{"type":"string"},{"type":"number","exclusiveMinimum":5}]}`, string(normalized))

	// Only present positions covered by the tuple have item constraints.
	schema, err := tools.CompileOutputSchemaWithContext(t.Context(), normalized)
	require.NoError(t, err)
	require.NoError(t, schema.Validate([]any{"name"}))
	require.NoError(t, schema.Validate([]any{"name", json.Number("6"), false}))
	require.Error(t, schema.Validate([]any{"name", json.Number("5")}))
	require.Error(t, schema.Validate([]any{true, json.Number("6")}))
}

// TestNormalizeLegacySchemaOpenAPINullable verifies that nullable changes its
// local type while enum, composition, and nested constraints retain effect.
func TestNormalizeLegacySchemaOpenAPINullable(t *testing.T) {
	raw := common.RawJSON(`{
		"type":"object",
		"properties":{
			"nullableText":{"type":"string","nullable":true,"minLength":2},
			"enumText":{"type":"string","nullable":true,"enum":["yes","no"]},
			"inheritedText":{"nullable":true,"allOf":[{"type":"string"}]},
			"ordinaryText":{"type":"string","nullable":false},
			"scores":{"type":"array","items":{"type":"number","nullable":true,"maximum":2,"exclusiveMaximum":true}}
		}
	}`)
	// Compile the converted schema to verify the behavior of real Tool input
	// values, including a nullable array item and an exclusive upper bound.
	normalized, err := NormalizeLegacySchema(t.Context(), raw, "3.0.4", legacySchemaLimitsForTest())
	require.NoError(t, err)
	schema, err := tools.CompileOutputSchemaWithContext(t.Context(), normalized)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		property string
		value    any
		valid    bool
	}{
		{"explicit type admits null", "nullableText", nil, true},
		{"string length still applies", "nullableText", "x", false},
		{"explicit type still rejects numbers", "nullableText", json.Number("12"), false},
		{"enum still accepts a declared value", "enumText", "yes", true},
		{"enum can exclude null", "enumText", nil, false},
		{"nullable without local type", "inheritedText", nil, false},
		{"nullable false", "ordinaryText", nil, false},
		{"nullable nested items", "scores", []any{nil, json.Number("1.99")}, true},
		{"nested upper bound excludes equality", "scores", []any{json.Number("2")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Supply one property so the result isolates its schema constraints.
			err := schema.Validate(map[string]any{tc.property: tc.value})
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// TestNormalizeLegacySchemaSchemaPositions checks the conversion of child
// Schema Objects and the preservation of data in annotation fields.
func TestNormalizeLegacySchemaSchemaPositions(t *testing.T) {
	raw := common.RawJSON(`{
		"properties":{
			"a":{"readOnly":true,"additionalProperties":{"type":"string","nullable":true}},
			"b":{"writeOnly":true,"additionalProperties":false},
			"c":{
				"allOf":[{"type":"string","nullable":true}],
				"anyOf":[{"type":"string","nullable":true}],
				"oneOf":[{"type":"string","nullable":true}],
				"not":{"type":"string","nullable":true}
			}
		},
		"default":{"type":"string","nullable":true},
		"example":{"$ref":"data.json","exclusiveMinimum":true},
		"x-data":{"if":{"nullable":null}}
	}`)

	// Conversion visits only applicators. The property direction flags and
	// literal data remain available for later compilation stages.
	normalized, err := NormalizeLegacySchema(t.Context(), raw, "3.0.0", legacySchemaLimitsForTest())
	require.NoError(t, err)
	require.JSONEq(t, `{
		"properties":{
			"a":{"readOnly":true,"additionalProperties":{"type":["string","null"]}},
			"b":{"writeOnly":true,"additionalProperties":false},
			"c":{
				"allOf":[{"type":["string","null"]}],
				"anyOf":[{"type":["string","null"]}],
				"oneOf":[{"type":["string","null"]}],
				"not":{"type":["string","null"]}
			}
		},
		"default":{"type":"string","nullable":true},
		"example":{"$ref":"data.json","exclusiveMinimum":true},
		"x-data":{"if":{"nullable":null}}
	}`, string(normalized))
}

// TestNormalizeLegacySchemaReferences verifies that legacy references retain
// their original spelling and their sibling fields never become constraints.
func TestNormalizeLegacySchemaReferences(t *testing.T) {
	const raw = `{"properties":{"record":{"$ref":"../models.json?v=1%20x#/Record","nullable":true,"type":"object","properties":false,"description":"Ignored"}}}`
	for _, version := range []string{"2.0", "3.0.4"} {
		t.Run(version, func(t *testing.T) {
			// Preserve the unresolved relative address even when a sibling
			// would be malformed on a standalone Schema Object.
			normalized, err := NormalizeLegacySchema(t.Context(), common.RawJSON(raw), version, legacySchemaLimitsForTest())
			require.NoError(t, err)
			require.JSONEq(t, `{"properties":{"record":{"$ref":"../models.json?v=1%20x#/Record"}}}`, string(normalized))
		})
	}
}

// TestNormalizeLegacySchemaRejectsInvalid checks redaction and the boundary
// between supported legacy constructs and schemas requiring another compiler.
func TestNormalizeLegacySchemaRejectsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		raw         string
		unsupported bool
	}{
		{"malformed JSON", "3.0.4", `{"type":private-data}`, false},
		{"duplicate field", "3.0.4", `{"private-data":1,"private-data":2}`, false},
		{"non-object schema", "2.0", `true`, false},
		{"wrong properties shape", "3.0.4", `{"properties":[]}`, false},
		{"wrong child shape", "3.0.4", `{"properties":{"private-data":false}}`, false},
		{"wrong nullable shape", "3.0.4", `{"type":"string","nullable":"private-data"}`, false},
		{"type array in OpenAPI 3.0", "3.0.4", `{"type":["string","null"]}`, false},
		{"numeric exclusive flag", "3.0.4", `{"minimum":0,"exclusiveMinimum":1}`, false},
		{"missing exclusive bound", "2.0", `{"exclusiveMinimum":true}`, false},
		{"missing inclusive bound", "2.0", `{"exclusiveMaximum":false}`, false},
		{"non-numeric boundary", "3.0.4", `{"maximum":"private-data","exclusiveMaximum":true}`, false},
		{"malformed reference", "3.0.4", `{"$ref":{"private-data":1}}`, false},
		{"unknown keyword", "3.0.4", `{"private-data":true}`, true},
		{"new validator keyword", "3.0.4", `{"if":{},"then":{"const":"private-data"}}`, true},
		{"OpenAPI nullable in Swagger", "2.0", `{"nullable":true}`, true},
		{"Swagger file encoding", "2.0", `{"type":"file"}`, true},
		{"empty Swagger tuple items", "2.0", `{"items":[]}`, false},
		{"OpenAPI 3.0 tuple items", "3.0.4", `{"items":[{}]}`, false},
		{"OpenAPI 3.1 belongs to a different dialect stage", "3.1.2", `{"type":"string"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fail without a partial schema or private source details in the error.
			normalized, err := NormalizeLegacySchema(t.Context(), common.RawJSON(tc.raw), tc.version, legacySchemaLimitsForTest())
			require.Error(t, err)
			require.Nil(t, normalized)
			require.NotContains(t, err.Error(), "private-data")
			if tc.unsupported {
				require.ErrorIs(t, err, ErrUnsupportedLegacySchema)
			} else {
				require.NotErrorIs(t, err, ErrUnsupportedLegacySchema)
			}
		})
	}
}

// TestNormalizeLegacySchemaLimits verifies that budget limits cover all
// source JSON, including annotations the compiler does not interpret.
func TestNormalizeLegacySchemaLimits(t *testing.T) {
	raw := common.RawJSON(`{"example":{"rows":[{"value":1},{"value":2}]}}`)
	for _, tc := range []struct {
		name   string
		limits common.JSONDecodeLimits
	}{
		{"input bytes", common.JSONDecodeLimits{MaxBytes: len(raw) - 1, MaxDepth: 32, MaxValues: 64}},
		{"annotation nesting", common.JSONDecodeLimits{MaxBytes: 512, MaxDepth: 3, MaxValues: 64}},
		{"annotation values", common.JSONDecodeLimits{MaxBytes: 512, MaxDepth: 32, MaxValues: 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Propagate the shared limit error and discard any intermediate data.
			normalized, err := NormalizeLegacySchema(t.Context(), raw, "3.0.4", tc.limits)
			require.ErrorIs(t, err, common.ErrJSONDecodeLimit)
			require.Nil(t, normalized)
		})
	}

	// Escaping a description can make the encoded result larger than the input.
	expands := common.RawJSON(`{"description":"<value>"}`)
	limits := legacySchemaLimitsForTest()
	limits.MaxBytes = len(expands)
	normalized, err := NormalizeLegacySchema(t.Context(), expands, "3.0.4", limits)
	require.ErrorIs(t, err, common.ErrJSONDecodeLimit)
	require.Nil(t, normalized)

	// A caller can cancel before decoding begins.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	normalized, err = NormalizeLegacySchema(ctx, raw, "3.0.4", legacySchemaLimitsForTest())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, normalized)
}
