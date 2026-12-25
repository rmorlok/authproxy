package openapisource

import (
	"context"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// testReferenceLimits accommodates the small documents in the resolver fixtures.
func testReferenceLimits() ReferenceLimits {
	return ReferenceLimits{
		MaxDocuments: 16,
		JSON:         common.JSONDecodeLimits{MaxBytes: 4096, MaxDepth: 16, MaxValues: 128},
	}
}

// TestReferenceResolverInlineCapture uses normalized YAML, with no base URI
// required for fragment-only references or supplied absolute document URIs.
func TestReferenceResolverInlineCapture(t *testing.T) {
	const modelsURI = "file:///offline/models.yaml"
	const booleanURI = "urn:example:boolean"
	source, err := Normalize(t.Context(), &Acquired{
		Document: []byte("openapi: 3.1.0\nx-precision: 9007199254740993\nx-null: null\nx-cycle: {$ref: '#/x-cycle'}\n"),
		References: map[string][]byte{
			modelsURI:  []byte("Item name: {type: string}\n"),
			booleanURI: []byte("false\n"),
		},
	}, normalizationLimits())
	require.NoError(t, err)
	resolver, err := NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.NoError(t, err)

	// Change the caller's capture after indexing to exercise resolver ownership.
	clear(source.Document)
	clear(source.References[modelsURI])
	delete(source.References, booleanURI)
	for _, fixture := range []struct {
		name     string
		ref      string
		document string
		pointer  string
		value    string
	}{
		{"exact number", "#/x-precision", "", "/x-precision", "9007199254740993"},
		{"present null", "#/x-null", "", "/x-null", "null"},
		{"recursive link", "#/x-cycle", "", "/x-cycle", `{"$ref":"#/x-cycle"}`},
		{"supplied file identity", modelsURI + "#/Item%20name", modelsURI, "/Item name", `{"type":"string"}`},
		{"supplied URN", booleanURI, booleanURI, "", "false"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Look up one value without expanding its references or loading a URI.
			target, err := resolver.Resolve(t.Context(), "", fixture.ref)
			require.NoError(t, err)
			require.Equal(t, &ReferenceTarget{
				DocumentURI: fixture.document,
				BaseURI:     fixture.document,
				JSONPointer: fixture.pointer,
				Value:       common.RawJSON(fixture.value),
			}, target)

			// A caller can modify the returned bytes without changing future lookups.
			clear(target.Value)
			target, err = resolver.Resolve(t.Context(), "", fixture.ref)
			require.NoError(t, err)
			require.Equal(t, fixture.value, string(target.Value))
		})
	}
}

// TestReferenceResolverDocumentBases follows references through documents with
// different retrieval identities and effective OAS 3.2 self-assigned bases.
func TestReferenceResolverDocumentBases(t *testing.T) {
	const rootURI = "https://provider.example/download?revision=4"
	const baseURI = "https://provider.example/config/root.yaml"
	const rootSelf = "https://provider.example/config/spec/root.yaml"
	const modelURI = "https://provider.example/config/spec/models/entry.json"
	const modelSelf = "https://provider.example/config/spec/registry/model.json"
	const leafURI = "https://provider.example/config/spec/registry/properties/item.json"
	source := &Normalized{
		Document:    common.RawJSON(`{"openapi":"3.2.1","$self":"spec/root.yaml#entry","x-root":true}`),
		DocumentURI: rootURI,
		BaseURI:     baseURI,
		Version:     "3.2.1",
		References: map[string]common.RawJSON{
			modelURI: common.RawJSON(`{"openapi":"3.2.1","$self":"../registry/model.json","x-model":{"$ref":"properties/item.json"}}`),
			leafURI:  common.RawJSON(`{"type":"object"}`),
		},
	}
	resolver, err := NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.NoError(t, err)

	// The root's retrieval URI, configured base, and fragment-free $self
	// address the same document.
	for _, alias := range []string{rootURI, baseURI, rootSelf} {
		target, err := resolver.Resolve(t.Context(), "", alias+"#/x-root")
		require.NoError(t, err)
		require.Equal(t, rootURI, target.DocumentURI)
		require.Equal(t, rootSelf, target.BaseURI)
	}

	// A relative reference uses the caller's $self-based context, even when
	// the caller is named by its retrieval URI.
	model, err := resolver.Resolve(t.Context(), rootURI, "models/entry.json#/x-model")
	require.NoError(t, err)
	require.Equal(t, modelURI, model.DocumentURI)
	require.Equal(t, modelSelf, model.BaseURI)
	require.Equal(t, `{"$ref":"properties/item.json"}`, string(model.Value))
	canonical, err := resolver.Resolve(t.Context(), rootURI, "registry/model.json#/x-model")
	require.NoError(t, err)
	require.Equal(t, model, canonical)

	// The next lookup uses the containing document's effective base.
	for _, from := range []string{model.DocumentURI, model.BaseURI} {
		leaf, err := resolver.Resolve(t.Context(), from, "properties/item.json")
		require.NoError(t, err)
		require.Equal(t, leafURI, leaf.DocumentURI)
		require.Equal(t, `{"type":"object"}`, string(leaf.Value))
	}
}

// TestReferenceResolverInlineSelf covers the OpenAPI 3.2 base with no
// configured retrieval context.
func TestReferenceResolverInlineSelf(t *testing.T) {
	const self = "https://provider.example/root.json"
	const model = "https://provider.example/model.json"
	source := &Normalized{
		Document:   common.RawJSON(`{"openapi":"3.2.1","$self":"` + self + `"}`),
		Version:    "3.2.1",
		References: map[string]common.RawJSON{model: common.RawJSON(`false`)},
	}

	// An absolute self URI supplies all the context needed for a relative lookup.
	resolver, err := NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.NoError(t, err)
	target, err := resolver.Resolve(t.Context(), "", "model.json")
	require.NoError(t, err)
	require.Equal(t, model, target.DocumentURI)

	// A relative self URI needs an independent base before it can name the root.
	source.Document = common.RawJSON(`{"openapi":"3.2.1","$self":"private.json"}`)
	resolver, err = NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.ErrorIs(t, err, ErrInvalidReferenceURI)
	require.NotContains(t, err.Error(), "private")
	require.Nil(t, resolver)

	// In OpenAPI 3.1 the same field stays ordinary data with no effect on the base.
	source.Version = "3.1.0"
	source.Document = common.RawJSON(`{"openapi":"3.1.0","$self":"private.json"}`)
	resolver, err = NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.NoError(t, err)
	target, err = resolver.Resolve(t.Context(), "", "#/$self")
	require.NoError(t, err)
	require.Empty(t, target.BaseURI)
	require.Equal(t, `"private.json"`, string(target.Value))
}

// TestReferenceResolverDistinctIdentities keeps query and path semantics when
// resolving escaped absolute and relative references.
func TestReferenceResolverDistinctIdentities(t *testing.T) {
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		Document: common.RawJSON(`{"openapi":"3.1.0"}`),
		BaseURI:  "https://provider.example/api/root.json",
		Version:  "3.1.0",
		References: map[string]common.RawJSON{
			"https://provider.example/api/x%2Fy?edition=A": common.RawJSON(`"encoded upper"`),
			"https://provider.example/api/x%2Fy?edition=a": common.RawJSON(`"encoded lower"`),
			"https://provider.example/api/x/y?edition=A":   common.RawJSON(`"path separator"`),
		},
	}, testReferenceLimits())
	require.NoError(t, err)

	// Host case does not change identity, while escaped slashes and query case do.
	for ref, want := range map[string]string{
		"https://PROVIDER.EXAMPLE/api/x%2Fy?edition=A": `"encoded upper"`,
		"x%2Fy?edition=a": `"encoded lower"`,
		"x/y?edition=A":   `"path separator"`,
	} {
		target, err := resolver.Resolve(t.Context(), "", ref)
		require.NoError(t, err, ref)
		require.Equal(t, want, string(target.Value), ref)
	}
}

// TestReferenceResolverRejectsIdentityConflicts checks collisions between
// differently authored names for different documents.
func TestReferenceResolverRejectsIdentityConflicts(t *testing.T) {
	for _, fixture := range []struct {
		name        string
		documentURI string
		self        string
		reference   string
	}{
		{"root retrieval alias", "https://provider.example/root?token=private", "canonical.json", "https://PROVIDER.EXAMPLE/root?token=private"},
		{"root self alias", "https://provider.example/root", "canonical.json?token=private", "https://provider.example/canonical.json?token=private"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// An ambiguous index fails atomically and does not disclose the URI.
			resolver, err := NewReferenceResolver(t.Context(), &Normalized{
				Document:    common.RawJSON(`{"openapi":"3.2.1","$self":"` + fixture.self + `"}`),
				DocumentURI: fixture.documentURI,
				Version:     "3.2.1",
				References:  map[string]common.RawJSON{fixture.reference: common.RawJSON(`false`)},
			}, testReferenceLimits())
			require.ErrorIs(t, err, ErrReferenceIdentityConflict)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, resolver)
		})
	}
}

// TestReferenceResolverBoundsIndexing charges root and bundled documents
// against one byte budget and independent per-document traversal budgets.
func TestReferenceResolverBoundsIndexing(t *testing.T) {
	const root = `{"openapi":"3.1.0","x-list":[true]}`
	const model = `[false]`
	source := &Normalized{
		Document:   common.RawJSON(root),
		Version:    "3.1.0",
		References: map[string]common.RawJSON{"urn:example:model": common.RawJSON(model)},
	}
	limits := ReferenceLimits{
		MaxDocuments: 2,
		JSON:         common.JSONDecodeLimits{MaxBytes: len(root) + len(model), MaxDepth: 2, MaxValues: 4},
	}

	// The root consumes four values and two container levels. The second
	// document receives its own allowance for both.
	_, err := NewReferenceResolver(t.Context(), source, limits)
	require.NoError(t, err)
	for _, fixture := range []struct {
		name   string
		reduce func(*ReferenceLimits)
	}{
		{"documents", func(l *ReferenceLimits) { l.MaxDocuments-- }},
		{"aggregate bytes", func(l *ReferenceLimits) { l.JSON.MaxBytes-- }},
		{"document depth", func(l *ReferenceLimits) { l.JSON.MaxDepth-- }},
		{"document values", func(l *ReferenceLimits) { l.JSON.MaxValues-- }},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Lower one allowance to isolate the failing limit.
			bounded := limits
			fixture.reduce(&bounded)
			resolver, err := NewReferenceResolver(t.Context(), source, bounded)
			require.ErrorIs(t, err, ErrReferenceResolutionLimit)
			require.Nil(t, resolver)
		})
	}
}

// TestReferenceResolverSafeFailures retains error categories without quoting
// provider addresses, pointer names, or private query values.
func TestReferenceResolverSafeFailures(t *testing.T) {
	const documentURI = "https://provider.example/document?token=private"
	resolver, err := NewReferenceResolver(t.Context(), &Normalized{
		DocumentURI: documentURI,
		Document:    common.RawJSON(`{"openapi":"3.1.0"}`),
		Version:     "3.1.0",
	}, testReferenceLimits())
	require.NoError(t, err)

	for _, fixture := range []struct {
		name string
		from string
		ref  string
		want error
	}{
		{"undeclared referring document", "https://provider.example/missing?token=private", "#", ErrReferenceDocumentNotFound},
		{"undeclared external target", "", "file:///private/missing.json", ErrReferenceDocumentNotFound},
		{"invalid URI", "", "https://provider.example/%private", ErrInvalidReferenceURI},
		{"missing pointer target", "", documentURI + "#/missing-private", ErrReferenceTargetNotFound},
		{"malformed pointer", "", "#/private~2", ErrInvalidReferencePointer},
		{"unsupported fragment", "", "#private-anchor", ErrUnsupportedReferenceFragment},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Reject the reference without returning a partial target or private input.
			target, err := resolver.Resolve(t.Context(), fixture.from, fixture.ref)
			require.ErrorIs(t, err, fixture.want)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, target)
		})
	}
}

// TestReferenceResolverCancellation verifies cancellation survives both stages.
func TestReferenceResolverCancellation(t *testing.T) {
	source := &Normalized{Document: common.RawJSON(`{"openapi":"3.1.0"}`), Version: "3.1.0"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Use the same valid input at both stages so cancellation is the sole error.
	resolver, err := NewReferenceResolver(ctx, source, testReferenceLimits())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, resolver)
	resolver, err = NewReferenceResolver(t.Context(), source, testReferenceLimits())
	require.NoError(t, err)
	target, err := resolver.Resolve(ctx, "", "#")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, target)
}
