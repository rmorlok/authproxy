package openapisource

import (
	"context"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestSchemaIndexRejectsInvalidDeclarations covers errors in selected schema
// locations and ensures URI and keyword values remain private.
func TestSchemaIndexRejectsInvalidDeclarations(t *testing.T) {
	for _, fixture := range []struct {
		name   string
		schema string
		want   error
	}{
		{"scalar entry", `"private"`, ErrInvalidSchemaLocation},
		{"invalid nested schema", `{"properties":{"a":"private"}}`, ErrInvalidSchemaLocation},
		{"relative ID without a base", `{"$id":"private.json"}`, ErrInvalidSchemaIdentifier},
		{"nonempty ID fragment", `{"$id":"https://example.test/schema#private"}`, ErrInvalidSchemaIdentifier},
		{"invalid ID type", `{"$id":{"private":true}}`, ErrInvalidSchemaIdentifier},
		{"invalid anchor", `{"$anchor":"private.name/invalid"}`, ErrInvalidSchemaAnchor},
		{"invalid dynamic anchor type", `{"$dynamicAnchor":{"private":true}}`, ErrInvalidSchemaAnchor},
		{"unsupported dialect", `{"$schema":"https://example.test/dialect?token=private"}`, ErrUnsupportedSchemaDialect},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Capture a valid document with an invalid schema declaration.
			resolver, err := NewReferenceResolver(t.Context(), &Normalized{
				Document: common.RawJSON(`{"openapi":"3.1.0","components":{"schemas":{"Root":` + fixture.schema + `}}}`),
			}, testReferenceLimits())
			require.NoError(t, err)

			// Build the index from the selected schema only.
			index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{{JSONPointer: "/components/schemas/Root"}}, SchemaReferenceLimits{MaxSchemas: 16, MaxIndexBytes: 1024})
			require.ErrorIs(t, err, fixture.want)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, index)
		})
	}
}

// TestSchemaIndexOpenAPIDialectDefault checks that Schema Objects inherit the
// document's dialect unless they declare one explicitly.
func TestSchemaIndexOpenAPIDialectDefault(t *testing.T) {
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{
			"openapi":"3.1.0",
			"jsonSchemaDialect":"https://example.test/dialect?token=private",
			"components":{"schemas":{
				"Default":{"type":"string"},
				"Override":{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"string"}
			}}
		}`),
		References: map[string]common.RawJSON{
			"urn:example:model": common.RawJSON(`{"type":"string","openapi":"3.1.0","jsonSchemaDialect":"https://example.test/annotation"}`),
		},
	}, testReferenceLimits())
	require.NoError(t, err)
	limits := SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: 1024}

	// An unsupported default prevents a bare Schema Object from being indexed.
	index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{{JSONPointer: "/components/schemas/Default"}}, limits)
	require.ErrorIs(t, err, ErrUnsupportedSchemaDialect)
	require.NotContains(t, err.Error(), "private")
	require.Nil(t, index)

	// An explicit compatible dialect overrides the document default.
	index, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{{JSONPointer: "/components/schemas/Override"}}, limits)
	require.NoError(t, err)
	require.NotNil(t, index)

	// A standalone schema can use those field names as opaque annotations.
	index, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{{DocumentURI: "urn:example:model"}}, limits)
	require.NoError(t, err)
	require.NotNil(t, index)
}

// TestSchemaIndexRejectsIdentityConflicts ensures an identifier or anchor
// cannot redirect lookup to a different source location.
func TestSchemaIndexRejectsIdentityConflicts(t *testing.T) {
	const capturedURI = "https://example.test/schema?token=private"
	for _, fixture := range []struct {
		name   string
		schema string
	}{
		{"captured document alias", `{"$id":"https://EXAMPLE.TEST/schema?token=private"}`},
		{"duplicate canonical ID", `{"$defs":{"a":{"$id":"https://example.test/private.json"},"b":{"$id":"https://EXAMPLE.TEST/private.json"}}}`},
		{"shared static and dynamic anchor namespace", `{"$anchor":"private","$defs":{"a":{"$dynamicAnchor":"private"}}}`},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Capture a document under a URI that schema IDs cannot override.
			resolver, err := NewReferenceResolver(t.Context(), &Normalized{
				Document:   common.RawJSON(`{"openapi":"3.1.0","schema":` + fixture.schema + `}`),
				References: map[string]common.RawJSON{capturedURI: common.RawJSON(`false`)},
			}, testReferenceLimits())
			require.NoError(t, err)

			// Each collision rejects the entire index without exposing the address.
			index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{{JSONPointer: "/schema"}}, SchemaReferenceLimits{MaxSchemas: 16, MaxIndexBytes: 1024})
			require.ErrorIs(t, err, ErrReferenceIdentityConflict)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, index)
		})
	}
}

// TestSchemaIndexBounds counts traversed schemas and their full source paths.
func TestSchemaIndexBounds(t *testing.T) {
	const rootPointer = "/$defs/root"
	const childPointer = rootPointer + "/properties/a"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.1.0","$defs":{"root":{"properties":{"a":true}}}}`),
	}, testReferenceLimits())
	require.NoError(t, err)
	root := SchemaLocation{JSONPointer: rootPointer}
	limits := SchemaReferenceLimits{MaxSchemas: 2, MaxIndexBytes: len(rootPointer) + len(childPointer)}

	// The root and its child fit exactly in both budgets.
	_, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{root}, limits)
	require.NoError(t, err)
	for _, fixture := range []struct {
		name   string
		roots  []SchemaLocation
		limits SchemaReferenceLimits
	}{
		{"traversed schemas", []SchemaLocation{root}, SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: limits.MaxIndexBytes}},
		{"stored pointers", []SchemaLocation{root}, SchemaReferenceLimits{MaxSchemas: limits.MaxSchemas, MaxIndexBytes: limits.MaxIndexBytes - 1}},
		{"explicit root list", []SchemaLocation{root, root, root}, limits},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Charge the root list even when it repeats a selected location.
			index, err := resolver.IndexSchemas(t.Context(), fixture.roots, fixture.limits)
			require.ErrorIs(t, err, ErrReferenceResolutionLimit)
			require.Nil(t, index)
		})
	}
}

// TestSchemaIndexIdentityBytes charges both authored and indexed identities.
func TestSchemaIndexIdentityBytes(t *testing.T) {
	const pointer = "/schema"
	const id = "urn:example:model"
	const anchor = "entry"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.1.0","schema":{"$id":"` + id + `","$anchor":"` + anchor + `"}}`),
	}, testReferenceLimits())
	require.NoError(t, err)
	roots := []SchemaLocation{{JSONPointer: pointer}}

	// The authored identifier and its canonical key both count, along with
	// the source pointer and the anchor name.
	limits := SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: len(pointer) + 2*len(id) + len(anchor)}
	_, err = resolver.IndexSchemas(t.Context(), roots, limits)
	require.NoError(t, err)
	limits.MaxIndexBytes--
	index, err := resolver.IndexSchemas(t.Context(), roots, limits)
	require.ErrorIs(t, err, ErrReferenceResolutionLimit)
	require.Nil(t, index)
}

// TestSchemaIndexCancellation checks cancellation while indexing or resolving.
func TestSchemaIndexCancellation(t *testing.T) {
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.1.0","schema":true}`),
	}, testReferenceLimits())
	require.NoError(t, err)
	from := SchemaLocation{JSONPointer: "/schema"}
	limits := SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: len(from.JSONPointer)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Cancellation prevents indexing even when the selections are valid.
	index, err := resolver.IndexSchemas(ctx, []SchemaLocation{from}, limits)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, index)

	// A canceled lookup also preserves the cancellation error.
	index, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{from}, limits)
	require.NoError(t, err)
	target, err := index.Resolve(ctx, from, "#/schema")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, target)
}
