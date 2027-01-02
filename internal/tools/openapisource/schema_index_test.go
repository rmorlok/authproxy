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
		{"dialect on a non-resource subschema", `{"properties":{"a":{"$schema":"https://json-schema.org/draft/2020-12/schema"}}}`, ErrInvalidSchemaDialectLocation},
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

// TestSchemaIndexIgnoresOpenAPIDocumentSchema checks that an editor's OpenAPI
// document schema does not act as the dialect of embedded Schema Objects.
func TestSchemaIndexIgnoresOpenAPIDocumentSchema(t *testing.T) {
	for _, fixture := range []struct {
		name            string
		documentURI     string
		documentDefault string
		dialect         string
	}{
		{
			name:    "built-in dialect",
			dialect: "https://spec.openapis.org/oas/3.1/dialect/base",
		},
		{
			name:            "declared dialect",
			documentDefault: `"jsonSchemaDialect": "https://json-schema.org/draft/2020-12/schema",`,
			dialect:         JSONSchema202012Dialect,
		},
		{
			name:        "captured OpenAPI document",
			documentURI: "https://example.test/captured.json",
			dialect:     "https://spec.openapis.org/oas/3.1/dialect/base",
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Use the same OpenAPI document as either the entry or a captured reference.
			document := common.RawJSON(`{
				"openapi": "3.1.0",
				"$schema": "https://spec.openapis.org/oas/3.1/schema/2022-10-07",
				` + fixture.documentDefault + `
				"components": {"schemas": {"V": {"type": "string"}}}
			}`)
			source := &Normalized{Document: document}
			if fixture.documentURI != "" {
				source.Document = common.RawJSON(`{"openapi":"3.2.1"}`)
				source.References = map[string]common.RawJSON{fixture.documentURI: document}
			}
			resolver, err := NewReferenceResolver(t.Context(), source, testReferenceLimits())
			require.NoError(t, err)
			location := SchemaLocation{DocumentURI: fixture.documentURI, JSONPointer: "/components/schemas/V"}

			// Index V alone and use the containing document's dialect default.
			index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{location}, SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: 128})
			require.NoError(t, err)
			target, err := index.Lookup(t.Context(), location)
			require.NoError(t, err)
			require.Equal(t, fixture.dialect, target.Dialect)
		})
	}
}

// TestSchemaIndexRequiresStandaloneDialectRoot checks that a genuine $schema
// declaration at the root of a captured schema still applies to its children.
func TestSchemaIndexRequiresStandaloneDialectRoot(t *testing.T) {
	const documentURI = "https://example.test/model.json"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.1.0"}`),
		References: map[string]common.RawJSON{
			documentURI: common.RawJSON(`{
				"$schema": "https://json-schema.org/draft/2020-12/schema",
				"openapi": "3.1.0",
				"$defs": {"value": true}
			}`),
		},
	}, testReferenceLimits())
	require.NoError(t, err)
	child := SchemaLocation{DocumentURI: documentURI, JSONPointer: "/$defs/value"}
	limits := SchemaReferenceLimits{MaxSchemas: 2, MaxIndexBytes: 128}

	// The OpenAPI-looking annotation does not hide the declaring resource.
	index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{child}, limits)
	require.ErrorIs(t, err, ErrUnindexedSchemaScope)
	require.Nil(t, index)

	// Selecting the standalone root gives its child the declared dialect.
	root := SchemaLocation{DocumentURI: documentURI}
	index, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{root}, limits)
	require.NoError(t, err)
	target, err := index.Lookup(t.Context(), child)
	require.NoError(t, err)
	require.Equal(t, JSONSchema202012Dialect, target.Dialect)
}

// TestSchemaIndexBuiltInDialectByVersion pins the implicit dialect of each
// supported modern OpenAPI version, including boolean Schema Objects.
func TestSchemaIndexBuiltInDialectByVersion(t *testing.T) {
	for _, fixture := range []struct {
		version string
		dialect string
	}{
		{"3.1.2", "https://spec.openapis.org/oas/3.1/dialect/base"},
		{"3.2.0", "https://spec.openapis.org/oas/3.1/dialect/base"},
		{"3.2.1", "https://spec.openapis.org/oas/3.2/dialect/2026-02-26"},
	} {
		t.Run(fixture.version, func(t *testing.T) {
			// Index a schema without a resource or document dialect declaration.
			resolver, err := NewReferenceResolver(t.Context(), &Normalized{
				Document: common.RawJSON(`{"openapi":"` + fixture.version + `","components":{"schemas":{"Root":false}}}`),
			}, testReferenceLimits())
			require.NoError(t, err)
			root := SchemaLocation{JSONPointer: "/components/schemas/Root"}
			index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{root}, SchemaReferenceLimits{MaxSchemas: 1, MaxIndexBytes: 128})
			require.NoError(t, err)

			// The indexed target carries the source version's built-in dialect.
			target, err := index.Lookup(t.Context(), root)
			require.NoError(t, err)
			require.Equal(t, fixture.dialect, target.Dialect)
		})
	}
}

// TestSchemaIndexDialectResourceScope checks that declarations apply only to
// their own schema resource, with inheritance into nested resources.
func TestSchemaIndexDialectResourceScope(t *testing.T) {
	const nativeDialect = "https://json-schema.org/draft/2020-12/schema#"
	const nestedDialect = "https://spec.openapis.org/oas/3.1/dialect/2024-10-25"
	const rootPointer = "/components/schemas/Root"
	const barePointer = rootPointer + "/properties/bare"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		DocumentURI: "https://example.test/api",
		Document: common.RawJSON(`{
			"openapi":"3.2.1",
			"components":{"schemas":{
				"Root":{"$schema":"` + nativeDialect + `","properties":{
					"bare":false,
					"inherited":{"$id":"inherited.json","properties":{"leaf":true}},
					"override":{"$id":"override.json","$schema":"` + nestedDialect + `","properties":{"leaf":true}}
				}},
				"Sibling":{"type":"string"}
			}}
		}`),
	}, testReferenceLimits())
	require.NoError(t, err)
	limits := SchemaReferenceLimits{MaxSchemas: 8, MaxIndexBytes: 1024}
	bare := SchemaLocation{JSONPointer: barePointer}
	root := SchemaLocation{JSONPointer: rootPointer}

	// Selecting only the child hides a dialect declaration on its enclosing root.
	index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{bare}, limits)
	require.ErrorIs(t, err, ErrUnindexedSchemaScope)
	require.Nil(t, index)

	// Index the root and its sibling. Listing the child first must still use
	// the enclosing scope established by the root.
	sibling := SchemaLocation{JSONPointer: "/components/schemas/Sibling"}
	index, err = resolver.IndexSchemas(t.Context(), []SchemaLocation{bare, root, sibling}, limits)
	require.NoError(t, err)
	for _, fixture := range []struct {
		pointer string
		dialect string
	}{
		{rootPointer, nativeDialect},
		{barePointer, nativeDialect},
		{rootPointer + "/properties/inherited/properties/leaf", nativeDialect},
		{rootPointer + "/properties/override/properties/leaf", nestedDialect},
		{sibling.JSONPointer, "https://spec.openapis.org/oas/3.2/dialect/2026-02-26"},
	} {
		target, err := index.Lookup(t.Context(), SchemaLocation{JSONPointer: fixture.pointer})
		require.NoError(t, err)
		require.Equal(t, fixture.dialect, target.Dialect, fixture.pointer)
	}

	// A link crossing resources returns the target's dialect and lexical base.
	target, err := index.Resolve(t.Context(), root, "override.json#/properties/leaf")
	require.NoError(t, err)
	require.Equal(t, nestedDialect, target.Dialect)
	require.Equal(t, "https://example.test/override.json", target.BaseURI)
}

// TestSchemaIndexCapturedDialectDefaults checks that captured documents
// choose their own defaults and that entry declarations stay local.
func TestSchemaIndexCapturedDialectDefaults(t *testing.T) {
	const entryDialect = "https://json-schema.org/draft/2020-12/schema"
	const defaultDialect = "https://spec.openapis.org/oas/3.2/dialect/2026-02-26"
	const capturedDialect = "https://spec.openapis.org/oas/3.1/dialect/2024-11-10#"
	entry := SchemaLocation{JSONPointer: "/components/schemas/Root"}
	roots := []SchemaLocation{entry}
	references := make(map[string]common.RawJSON)
	fixtures := []struct {
		location SchemaLocation
		document string
		dialect  string
	}{
		{
			location: SchemaLocation{DocumentURI: "https://example.test/standalone"},
			document: `{"type":"string","openapi":"3.1.0","jsonSchemaDialect":"urn:annotation"}`,
			dialect:  defaultDialect,
		},
		{
			location: SchemaLocation{DocumentURI: "https://example.test/fragment", JSONPointer: "/schemas/Root"},
			document: `{"schemas":{"Root":false}}`,
			dialect:  defaultDialect,
		},
		{
			location: SchemaLocation{DocumentURI: "https://example.test/built-in", JSONPointer: entry.JSONPointer},
			document: `{"openapi":"3.1.0","components":{"schemas":{"Root":true}}}`,
			dialect:  "https://spec.openapis.org/oas/3.1/dialect/base",
		},
		{
			location: SchemaLocation{DocumentURI: "https://example.test/declared", JSONPointer: entry.JSONPointer},
			document: `{"openapi":"3.1.0","jsonSchemaDialect":"` + capturedDialect + `","components":{"schemas":{"Root":true}}}`,
			dialect:  capturedDialect,
		},
	}
	for _, fixture := range fixtures {
		roots = append(roots, fixture.location)
		references[fixture.location.DocumentURI] = common.RawJSON(fixture.document)
	}
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document:   common.RawJSON(`{"openapi":"3.2.1","jsonSchemaDialect":"` + entryDialect + `","components":{"schemas":{"Root":true}}}`),
		References: references,
	}, testReferenceLimits())
	require.NoError(t, err)
	index, err := resolver.IndexSchemas(t.Context(), roots, SchemaReferenceLimits{MaxSchemas: len(roots), MaxIndexBytes: 1024})
	require.NoError(t, err)

	// Only schemas inside the entry document inherit its declared default.
	target, err := index.Lookup(t.Context(), entry)
	require.NoError(t, err)
	require.Equal(t, entryDialect, target.Dialect)
	for _, fixture := range fixtures {
		target, err := index.Resolve(t.Context(), entry, fixture.location.DocumentURI+"#"+fixture.location.JSONPointer)
		require.NoError(t, err)
		require.Equal(t, fixture.dialect, target.Dialect, fixture.location.DocumentURI)
	}
}

// TestSchemaIndexRejectsLegacyDescriptions checks that a captured legacy
// document cannot silently inherit the entry document's modern dialect.
func TestSchemaIndexRejectsLegacyDescriptions(t *testing.T) {
	const swaggerURI = "https://example.test/swagger.json"
	const openAPIURI = "https://example.test/openapi.json"
	const standaloneURI = "https://example.test/schema.json"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.2.1"}`),
		References: map[string]common.RawJSON{
			swaggerURI:    common.RawJSON(`{"swagger":"2.0","definitions":{"Value":{"type":"integer"}}}`),
			openAPIURI:    common.RawJSON(`{"openapi":"3.0.4","components":{"schemas":{"Value":{"type":"integer","nullable":true}}}}`),
			standaloneURI: common.RawJSON(`{"openapi":"3.0.4","$defs":{"value":{"type":"string"}}}`),
		},
	}, testReferenceLimits())
	require.NoError(t, err)
	limits := SchemaReferenceLimits{MaxSchemas: 4, MaxIndexBytes: 1024}

	// Both legacy description types require the legacy schema compiler.
	for _, location := range []SchemaLocation{
		{DocumentURI: swaggerURI, JSONPointer: "/definitions/Value"},
		{DocumentURI: openAPIURI, JSONPointer: "/components/schemas/Value"},
	} {
		index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{location}, limits)
		require.ErrorIs(t, err, ErrUnsupportedSchemaDialect)
		require.Nil(t, index)
	}

	// An openapi annotation in a standalone schema does not set its dialect.
	location := SchemaLocation{DocumentURI: standaloneURI, JSONPointer: "/$defs/value"}
	index, err := resolver.IndexSchemas(t.Context(), []SchemaLocation{location}, limits)
	require.NoError(t, err)
	target, err := index.Lookup(t.Context(), location)
	require.NoError(t, err)
	require.Equal(t, openAPI32Dialect, target.Dialect)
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
