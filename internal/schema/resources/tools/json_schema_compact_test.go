package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestCompactSchemaLocations strips annotations at the supported schema
// locations, preserving schema-map keys and boolean schemas.
func TestCompactSchemaLocations(t *testing.T) {
	const annotated = `{"type":"string","description":"schema prose","examples":["example"]}`
	const stripped = `{"type":"string"}`
	for _, group := range []struct {
		keywords []string
		value    string
		want     string
	}{
		{[]string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies"}, `{"description":` + annotated + `,"examples":false}`, `{"description":` + stripped + `,"examples":false}`},
		{[]string{"allOf", "anyOf", "oneOf", "prefixItems"}, `[` + annotated + `,false]`, `[` + stripped + `,false]`},
		{[]string{"items", "contains", "additionalProperties", "additionalItems", "unevaluatedProperties", "unevaluatedItems", "propertyNames", "not", "if", "then", "else", "contentSchema"}, annotated, stripped},
	} {
		for _, keyword := range group.keywords {
			t.Run(keyword, func(t *testing.T) {
				raw := common.RawJSON(fmt.Sprintf(`{"%s":%s}`, keyword, group.value))
				compact, err := CompactSchema(raw)
				require.NoError(t, err)
				require.JSONEq(t, fmt.Sprintf(`{"%s":%s}`, keyword, group.want), string(compact))
			})
		}
	}
}

// TestCompactSchemaPreservesData keeps literal annotation-like keys, unknown
// extension contents, and unused non-native dialects intact.
func TestCompactSchemaPreservesData(t *testing.T) {
	const literal = `{"description":"literal","examples":[{"description":"also literal"}],"integer":9007199254740993}`
	raw := common.RawJSON(`{
		"type":"object","description":"remove schema description","examples":[{}],
		"title":"keep title","default":` + literal + `,"const":` + literal + `,"enum":[` + literal + `],
		"dependentRequired":{"description":["examples"]},
		"x-extension":{"properties":{"description":` + literal + `}},
		"$defs":{"unused":{"$schema":"http://json-schema.org/draft-07/schema#","description":"keep alternate dialect", "properties":{"name":{"description":"keep nested alternate dialect"}}}}
	}`)
	before := bytes.Clone(raw)
	compact, err := CompactSchema(raw)
	require.NoError(t, err)
	require.Equal(t, before, []byte(raw), "projection must leave the input buffer unchanged")
	require.Less(t, len(compact), len(raw))
	require.NotContains(t, string(compact), "remove schema description")
	// The number-preserving parser lets us compare arbitrary nested data exactly.
	original, err := parseSchemaDocument(raw)
	require.NoError(t, err)
	projected, err := parseSchemaDocument(compact)
	require.NoError(t, err)
	originalMap, projectedMap := original.(map[string]any), projected.(map[string]any)
	delete(originalMap, "description")
	delete(originalMap, "examples")
	require.Equal(t, originalMap, projectedMap)
	require.Contains(t, string(compact), "9007199254740993")
	compact[0] = 'x'
	require.Equal(t, before, []byte(raw), "compact bytes must be detached from the source")
}

// TestCompactSchemaEquivalentValidation compiles original and projected input
// contracts and exercises local references and representative constraints.
func TestCompactSchemaEquivalentValidation(t *testing.T) {
	raw := common.RawJSON(`{
		"type":"object","description":"root prose","required":["choice","items","description"],
		"properties":{
			"choice":{"$ref":"#/$defs/examples","description":"choice prose"},
			"items":{"type":"array","prefixItems":[{"type":"integer","minimum":9007199254740993,"description":"integer prose"}],"minItems":1,"items":false},
			"description":{"const":{"description":"literal","examples":[1]},"examples":[{}]}
		},"additionalProperties":false,
		"$defs":{"examples":{"type":"string","enum":["one","two"],"description":"definition prose"}}
	}`)
	compact, err := CompactSchema(raw)
	require.NoError(t, err)
	require.NotContains(t, string(compact), "prose")
	require.Contains(t, string(compact), "9007199254740993")
	// A definition named examples is still an ordinary schema reference.
	require.Less(t, len(compact), len(raw))
	original, err := CompileInputSchema(raw)
	require.NoError(t, err)
	projected, err := CompileInputSchema(compact)
	require.NoError(t, err)
	for _, test := range []struct {
		value string
		valid bool
	}{
		{`{"choice":"one","items":[9007199254740993],"description":{"description":"literal","examples":[1]}}`, true},
		{`{"choice":"one","items":[9007199254740992],"description":{"description":"literal","examples":[1]}}`, false},
		{`{"choice":"zero","items":[9007199254740993],"description":{"description":"literal","examples":[1]}}`, false},
		{`{"choice":"two","items":[9007199254740993,9007199254740994],"description":{"description":"literal","examples":[1]}}`, false},
		{`{"choice":"one","items":[9007199254740993],"description":{"description":"changed","examples":[1]}}`, false},
		{`{"choice":"one","items":[9007199254740993]}`, false},
	} {
		var value any
		decoder := json.NewDecoder(strings.NewReader(test.value))
		decoder.UseNumber()
		require.NoError(t, decoder.Decode(&value))
		require.Equal(t, test.valid, original.Validate(value) == nil, test.value)
		require.Equal(t, test.valid, projected.Validate(value) == nil, test.value)
	}
}

// TestCompactSchemaOrdinaryPointers keeps local recursive, escaped property,
// and array-position references while removing schema-location annotations.
func TestCompactSchemaOrdinaryPointers(t *testing.T) {
	for name, raw := range map[string]string{
		"root":            `{"type":"object","description":"remove","properties":{"child":{"$ref":"#"}}}`,
		"named property":  `{"type":"object","description":"remove","properties":{"description":{"description":"remove","type":"string"},"copy":{"$ref":"#/properties/description"}}}`,
		"escaped pointer": `{"type":"object","description":"remove","properties":{"copy":{"$ref":"#/$defs/a~1b~0c"}},"$defs":{"a/b~c":{"description":"remove","type":"string"}}}`,
		"encoded pointer": `{"type":"object","description":"remove","properties":{"copy":{"$ref":"#/%24defs/value"}},"$defs":{"value":{"description":"remove","type":"string"}}}`,
		"array position":  `{"type":"object","description":"remove","allOf":[{"description":"remove","type":"object"}],"properties":{"copy":{"$ref":"#/allOf/0"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			source := common.RawJSON(raw)
			_, err := CompileInputSchema(source)
			require.NoError(t, err)
			compact, err := CompactSchema(source)
			require.NoError(t, err)
			require.NotContains(t, string(compact), "remove")
			_, err = CompileInputSchema(compact)
			require.NoError(t, err)
		})
	}
}

// TestCompactSchemaPreservesAmbiguousReferences retains the authored document
// byte-for-byte when another location might consume annotation data.
func TestCompactSchemaPreservesAmbiguousReferences(t *testing.T) {
	for name, raw := range map[string]string{
		"examples":                 `{"type":"object","description":"keep","$ref":"#/examples/0","examples":[{"type":"object","required":["name"]}]}`,
		"encoded examples":         `{"type":"object","description":"keep","$ref":"#/%65xamples/0","examples":[{"type":"object","required":["name"]}]}`,
		"container target":         `{"type":"object","description":"keep","$ref":"#/properties","properties":{"const":{"type":"object","description":"literal constraint"}}}`,
		"nonstandard target":       `{"type":"object","description":"keep","$ref":"#/x-schema","x-schema":{"type":"object","required":["name"]}}`,
		"anchor":                   `{"type":"object","description":"keep","$ref":"#name","$defs":{"target":{"$anchor":"name","type":"object"}}}`,
		"bundled resource":         `{"$id":"https://example.test/tool","type":"object","description":"keep","$ref":"target","$defs":{"target":{"$id":"target","type":"object"}}}`,
		"dynamic anchor":           `{"type":"object","description":"keep","$dynamicRef":"#name","$defs":{"target":{"$dynamicAnchor":"name","type":"object"}}}`,
		"reference shaped literal": `{"type":"object","description":"keep","const":{"$recursiveRef":"#/examples/0"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			source := common.RawJSON(raw)
			_, err := CompileInputSchema(source)
			require.NoError(t, err)
			compact, err := CompactSchema(source)
			require.NoError(t, err)
			require.Equal(t, source, compact)
			compact[0] = 'x'
			require.Equal(t, raw, string(source), "fallback bytes must be detached from the source")
		})
	}
}

// TestCompactSchemaBounds checks boolean outputs, malformed or oversized
// source, and re-encoding that would expand a string's authored representation.
func TestCompactSchemaBounds(t *testing.T) {
	for _, raw := range []common.RawJSON{common.RawJSON(`false`), common.RawJSON(`true`), common.RawJSON(`{"description":"x","const":"` + strings.Repeat("\u2028", 64) + `"}`)} {
		compact, err := CompactSchema(raw)
		require.NoError(t, err)
		require.Equal(t, raw, compact)
		before := bytes.Clone(raw)
		compact[0] = 'x'
		require.Equal(t, before, []byte(raw))
	}
	for _, test := range []struct {
		raw  common.RawJSON
		want string
	}{
		{nil, "invalid JSON schema"},
		{common.RawJSON(`{"type":`), "invalid JSON schema"},
		{common.RawJSON(`true false`), "exactly one JSON value"},
		{common.RawJSON(`null`), "object or boolean"},
		{common.RawJSON(`[]`), "object or boolean"},
		{common.RawJSON(`{"description":"` + strings.Repeat("x", maxSchemaBytes) + `"}`), "exceeds"},
		{common.RawJSON(`{"default":` + strings.Repeat("[", maxSchemaDepth) + `0` + strings.Repeat("]", maxSchemaDepth) + `}`), "nesting exceeds"},
	} {
		compact, err := CompactSchema(test.raw)
		require.ErrorContains(t, err, test.want)
		require.Nil(t, compact)
	}
}
