package openapisource

import (
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestSchemaReferenceResolverCanonicalBasesAndAnchors resolves from the
// nearest schema resource and retains the target's location in the capture.
func TestSchemaReferenceResolverCanonicalBasesAndAnchors(t *testing.T) {
	const documentURI = "https://provider.example/api/openapi.json"
	const documentBase = "https://provider.example/api/spec/root.json"
	const nodeBase = "https://provider.example/api/spec/schema/node.json"
	const branchBase = "https://provider.example/api/spec/schema/branch.json"
	const rootPointer = "/components/schemas/Tree"
	const nodePointer = rootPointer + "/properties/node"
	const branchPointer = nodePointer + "/$defs/Branch"
	const branch = `{"$dynamicAnchor":"branch","$id":"branch.json#","properties":{"exact":{"const":9007199254740993},"next":{"$ref":"#branch"}}}`

	capture := &Normalized{
		Version:     "3.2.1",
		DocumentURI: documentURI,
		Document: common.RawJSON(`{
			"openapi":"3.2.1", "$self":"spec/root.json",
			"components":{"schemas":{"Tree":{
				"$defs":{"Plain":{"$anchor":"plain","type":"string"}},
				"properties":{"node":{"$id":"schema/node.json","$anchor":"node","$defs":{"Branch":` + branch + `}}}
			}}}
		}`),
	}
	documents, err := NewReferenceResolver(t.Context(), capture, testReferenceLimits())
	require.NoError(t, err)

	// List descendants first to verify overlapping roots inherit the actual
	// enclosing resource regardless of the order of selection.
	schemas, err := documents.IndexSchemas(t.Context(), []SchemaLocation{
		{DocumentURI: documentURI, JSONPointer: branchPointer},
		{DocumentURI: documentURI, JSONPointer: nodePointer},
		{JSONPointer: rootPointer},
	}, SchemaReferenceLimits{MaxSchemas: 16, MaxIndexBytes: 8192})
	require.NoError(t, err)

	for _, fixture := range []struct {
		name, from, reference, pointer, base, value string
	}{
		{"document pointer", rootPointer, "#" + rootPointer + "/$defs/Plain", rootPointer + "/$defs/Plain", documentBase, `{"$anchor":"plain","type":"string"}`},
		{"document anchor", rootPointer, "#plain", rootPointer + "/$defs/Plain", documentBase, `{"$anchor":"plain","type":"string"}`},
		{"relative embedded resource", nodePointer, "branch.json#branch", branchPointer, branchBase, branch},
		{"absolute embedded resource", rootPointer, branchBase + "#branch", branchPointer, branchBase, branch},
		{"pointer relative to resource", branchPointer + "/properties/next", "#/properties/exact", branchPointer + "/properties/exact", branchBase, `{"const":9007199254740993}`},
		{"recursive link", branchPointer + "/properties/next", "#branch", branchPointer, branchBase, branch},
		{"parent resource anchor", branchPointer, nodeBase + "#node", nodePointer, nodeBase, `{"$anchor":"node","$defs":{"Branch":` + branch + `},"$id":"schema/node.json"}`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			from := SchemaLocation{DocumentURI: documentURI, JSONPointer: fixture.from}
			// Resolve only one target so its exact numbers and recursive links survive.
			target, err := schemas.Resolve(t.Context(), from, fixture.reference)
			require.NoError(t, err)
			require.Equal(t, &ReferenceTarget{
				DocumentURI: documentURI,
				BaseURI:     fixture.base,
				JSONPointer: fixture.pointer,
				Value:       common.RawJSON(fixture.value),
			}, target)

			// Previous results can be modified without changing subsequent lookups.
			clear(target.Value)
			target, err = schemas.Resolve(t.Context(), from, fixture.reference)
			require.NoError(t, err)
			require.Equal(t, fixture.value, string(target.Value))
		})
	}
}

// TestSchemaReferenceResolverCapturedSchemaRoots exercises retrieval aliases,
// cross-document canonical IDs, and complete boolean schema documents.
func TestSchemaReferenceResolverCapturedSchemaRoots(t *testing.T) {
	const capturedURI = "https://provider.example/captured/schema.json"
	const canonicalURI = "https://schemas.example/common.json"
	const rangeURI = "https://schemas.example/types/range.json"
	const sameURI = "https://provider.example/captured/same.json"
	const externalFalse = "urn:example:deny"
	const rootPointer = "/components/schemas/Input"
	const rangeSchema = `{"$anchor":"interval","$id":"types/range.json","type":"number"}`
	const standalone = `{"$anchor":"complete","$defs":{"Exact":{"$anchor":"exact","const":1.2300e+02},"Never":false,"Range":` + rangeSchema + `},"$id":"` + canonicalURI + `"}`
	const same = `{"$id":"same.json","type":"string"}`
	documents, err := NewReferenceResolver(t.Context(), &Normalized{
		Version:  "3.1.0",
		Document: common.RawJSON(`{"openapi":"3.1.0","components":{"schemas":{"Input":{"type":"object"}}}}`),
		References: map[string]common.RawJSON{
			capturedURI:   common.RawJSON(standalone),
			sameURI:       common.RawJSON(same),
			externalFalse: common.RawJSON("false"),
		},
	}, testReferenceLimits())
	require.NoError(t, err)
	from := SchemaLocation{JSONPointer: rootPointer}
	schemas, err := documents.IndexSchemas(t.Context(), []SchemaLocation{
		from,
		{DocumentURI: capturedURI},
		{DocumentURI: sameURI},
		{DocumentURI: externalFalse},
	}, SchemaReferenceLimits{MaxSchemas: 16, MaxIndexBytes: 8192})
	require.NoError(t, err)

	for _, fixture := range []struct {
		reference, document, pointer, base, value string
	}{
		{capturedURI, capturedURI, "", canonicalURI, standalone},
		{canonicalURI + "#complete", capturedURI, "", canonicalURI, standalone},
		{canonicalURI + "#exact", capturedURI, "/$defs/Exact", canonicalURI, `{"$anchor":"exact","const":1.2300e+02}`},
		{canonicalURI + "#/$defs/Never", capturedURI, "/$defs/Never", canonicalURI, "false"},
		{rangeURI + "#interval", capturedURI, "/$defs/Range", rangeURI, rangeSchema},
		{sameURI, sameURI, "", sameURI, same},
		{externalFalse, externalFalse, "", externalFalse, "false"},
	} {
		t.Run(fixture.reference, func(t *testing.T) {
			// Aliases may change the lookup address but not the physical location.
			target, err := schemas.Resolve(t.Context(), from, fixture.reference)
			require.NoError(t, err)
			require.Equal(t, &ReferenceTarget{
				DocumentURI: fixture.document,
				BaseURI:     fixture.base,
				JSONPointer: fixture.pointer,
				Value:       common.RawJSON(fixture.value),
			}, target)
		})
	}
}

// TestSchemaReferenceResolverIgnoresInstanceData distinguishes schema
// keywords from objects merely stored in provider metadata and annotations.
func TestSchemaReferenceResolverIgnoresInstanceData(t *testing.T) {
	const pointer = "/components/schemas/Example"
	const data = `{"$id":"#invalid-as-schema-id","$anchor":"same","type":"string"}`
	documents, err := NewReferenceResolver(t.Context(), &Normalized{
		Version: "3.1.0",
		Document: common.RawJSON(`{"openapi":"3.1.0","components":{"schemas":{"Example":{
			"$anchor":"same","examples":[` + data + `],"enum":[` + data + `],"x-metadata":` + data + `
		}}}}`),
	}, testReferenceLimits())
	require.NoError(t, err)
	from := SchemaLocation{JSONPointer: pointer}
	schemas, err := documents.IndexSchemas(t.Context(), []SchemaLocation{from}, SchemaReferenceLimits{
		MaxSchemas: 1, MaxIndexBytes: 4096,
	})
	require.NoError(t, err)

	// Only the real schema claims the anchor. Metadata remains present as data.
	target, err := schemas.Resolve(t.Context(), from, "#same")
	require.NoError(t, err)
	require.Equal(t, pointer, target.JSONPointer)
	require.Contains(t, string(target.Value), `"x-metadata":{"$anchor":"same","$id":"#invalid-as-schema-id","type":"string"}`)

	// Only indexed schema locations can be pointer targets.
	for _, suffix := range []string{"/examples/0", "/enum/0", "/x-metadata"} {
		target, err := schemas.Resolve(t.Context(), from, "#"+pointer+suffix)
		require.ErrorIs(t, err, ErrReferenceTargetNotFound)
		require.Nil(t, target)
	}
}
