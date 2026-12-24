package openapisource

import (
	"context"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// normalizationLimits provides finite bounds for the small source fixtures.
func normalizationLimits() NormalizationLimits {
	return NormalizationLimits{MaxInputBytes: 4096, MaxOutputBytes: 4096, MaxDepth: 32, MaxValues: 512}
}

// TestNormalizeOpenAPIVersions checks the accepted document envelope versions.
// Operation and schema compatibility are evaluated after this format step.
func TestNormalizeOpenAPIVersions(t *testing.T) {
	for _, fixture := range []struct {
		version string
		root    string
	}{
		{"2.0", `{"swagger":"2.0","paths":{}}`},
		{"3.0.0", `{"openapi":"3.0.0","paths":{}}`},
		{"3.0.4", "openapi: 3.0.4\npaths: {}\n"},
		{"3.1.0", `{"openapi":"3.1.0","paths":{}}`},
		{"3.1.2", "{openapi: 3.1.2, paths: {}}\n"},
		{"3.2.0", `{"openapi":"3.2.0","paths":{}}`},
		{"3.2.1", "openapi: 3.2.1\npaths: {}\n"},
	} {
		t.Run(fixture.version, func(t *testing.T) {
			result, err := Normalize(t.Context(), &Acquired{Document: []byte(fixture.root)}, normalizationLimits())
			require.NoError(t, err)
			require.Equal(t, fixture.version, result.Version)
			require.Equal(t, NormalizationVersion, result.NormalizationVersion)
		})
	}
}

// TestNormalizePreservesSourceValues checks deterministic JSON, detached
// buffers, and exact identities for a mixed JSON and YAML capture.
func TestNormalizePreservesSourceValues(t *testing.T) {
	const documentURI = "https://provider.example/openapi.json?revision=4"
	const baseURI = "https://provider.example/spec/root.yaml"
	const referenceURI = "https://provider.example/spec/models.yaml"
	acquired := &Acquired{
		DocumentURI: documentURI,
		BaseURI:     baseURI,
		Document: []byte(` {
			"paths": {}, "openapi": "3.1.0", "jsonSchemaDialect": "https://json-schema.org/draft/2020-12/schema",
			"components": {"schemas":{"Item":{"$ref":"models.yaml#/Item"}}},
			"x-note":{"integer":9007199254740993,"decimal":1.2300e+02}
		} `),
		References: map[string][]byte{
			referenceURI: []byte(`defaults: &defaults
  example: 2026-12-24
  maximum: 9007199254740993
  x-large: 1e400
Item:
  <<: *defaults
  example: 2026-12-25
  $ref: https://unlisted.example/item.yaml
responses:
  200: *defaults
`),
			"urn:example:deny":  []byte(" false \n"),
			"urn:example:empty": []byte("null\n"),
		},
	}

	// Normalize each document independently, including opaque reference values.
	result, err := Normalize(t.Context(), acquired, normalizationLimits())
	require.NoError(t, err)
	require.Equal(t, documentURI, result.DocumentURI)
	require.Equal(t, baseURI, result.BaseURI)
	require.Equal(t, `{"components":{"schemas":{"Item":{"$ref":"models.yaml#/Item"}}},"jsonSchemaDialect":"https://json-schema.org/draft/2020-12/schema","openapi":"3.1.0","paths":{},"x-note":{"decimal":1.2300e+02,"integer":9007199254740993}}`, string(result.Document))
	require.Equal(t, map[string]common.RawJSON{
		referenceURI:        common.RawJSON(`{"Item":{"$ref":"https://unlisted.example/item.yaml","example":"2026-12-25","maximum":9007199254740993,"x-large":1e400},"defaults":{"example":"2026-12-24","maximum":9007199254740993,"x-large":1e400},"responses":{"200":{"example":"2026-12-24","maximum":9007199254740993,"x-large":1e400}}}`),
		"urn:example:deny":  common.RawJSON(`false`),
		"urn:example:empty": common.RawJSON(`null`),
	}, result.References)

	// Owned bytes and maps survive independent changes to the input capture.
	acquired.Document[1] = '!'
	acquired.References[referenceURI][0] = '!'
	delete(acquired.References, "urn:example:deny")
	require.Equal(t, byte('{'), result.Document[0])
	require.Equal(t, byte('{'), result.References[referenceURI][0])
	require.Contains(t, result.References, "urn:example:deny")
}

// TestNormalizeRejectsMalformedDocuments covers malformed representations and
// ambiguous or unsupported document versions without public provider data.
func TestNormalizeRejectsMalformedDocuments(t *testing.T) {
	for _, fixture := range []struct {
		name string
		root string
	}{
		{"missing version", `{"info":{"version":"3.1.0"}}`},
		{"both markers", `{"swagger":"2.0","openapi":"3.1.0"}`},
		{"wrong marker type", `{"swagger":2.0}`},
		{"wrong marker family", `{"swagger":"3.1.0"}`},
		{"future major", `{"openapi":"4.0.0"}`},
		{"unrecognized 3.2 patch", `{"openapi":"3.2.2"}`},
		{"noncanonical patch", `{"openapi":"3.1.01"}`},
		{"untrusted version", `{"openapi":"3.1.0-private-provider"}`},
		{"version padded with whitespace", `{"openapi":" 3.1.0 "}`},
		{"nonobject root", `[{"openapi":"3.1.0"}]`},
		{"duplicate JSON members", `{"openapi":"3.1.0","info":{"private-provider":1,"private-provider":2}}`},
		{"duplicate YAML members", "openapi: 3.1.0\ninfo:\n  private-provider: 1\n  private-provider: 2\n"},
		{"invalid YAML integer tag", "openapi: 3.1.0\nprivate-provider: !!int 1.5\n"},
		{"invalid YAML tagged key", "openapi: 3.1.0\n!!int private-provider: 1\n"},
		{"invalid YAML merge key", "openapi: 3.1.0\n!!merge private-provider: {paths: {}}\n"},
		{"multiple YAML documents", "openapi: 3.1.0\n---\nprivate-provider: value\n"},
		{"recursive YAML alias", "openapi: 3.1.0\nprivate-provider: &loop [*loop]\n"},
		{"malformed input", "openapi: 3.1.0\nprivate-provider: [\n"},
		{"invalid encoding", "openapi: 3.1.0\nprivate-provider: \xff\n"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			result, err := Normalize(t.Context(), &Acquired{Document: []byte(fixture.root)}, normalizationLimits())
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-provider")
			require.Nil(t, result)
		})
	}

	// Even when the root and some references are valid, reject a malformed
	// reference without disclosing its address or the provider's source text.
	result, err := Normalize(t.Context(), &Acquired{
		Document: []byte(`{"openapi":"3.1.0"}`),
		References: map[string][]byte{
			"urn:example:valid": []byte("true"),
			"https://provider.example/broken.yaml?token=private-query": []byte("private-provider: [\n"),
		},
	}, normalizationLimits())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-query")
	require.NotContains(t, err.Error(), "private-provider")
	require.Nil(t, result)
}

// TestNormalizeBoundsResourceUse checks aggregate byte limits, per-document
// parser limits, and expanded YAML scalar size before accepting a capture.
func TestNormalizeBoundsResourceUse(t *testing.T) {
	root := []byte(`{"openapi":"3.1.0","x-extra":[0]}`)
	const reference = "urn:example:array"
	acquired := &Acquired{Document: root, References: map[string][]byte{reference: []byte("[1, 2, 3]\n")}}
	limits := NormalizationLimits{
		MaxInputBytes:  len(root) + len(acquired.References[reference]),
		MaxOutputBytes: len(root) + len("[1,2,3]"),
		MaxDepth:       2,
		MaxValues:      4,
	}

	// Both documents fit the exact byte limits, and each has four JSON values.
	_, err := Normalize(t.Context(), acquired, limits)
	require.NoError(t, err)
	for _, fixture := range []struct {
		name string
		trim func(*NormalizationLimits)
	}{
		{"aggregate input bytes", func(l *NormalizationLimits) { l.MaxInputBytes-- }},
		{"aggregate output bytes", func(l *NormalizationLimits) { l.MaxOutputBytes-- }},
		{"container depth", func(l *NormalizationLimits) { l.MaxDepth-- }},
		{"values per document", func(l *NormalizationLimits) { l.MaxValues-- }},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			bounded := limits
			fixture.trim(&bounded)
			result, err := Normalize(t.Context(), acquired, bounded)
			require.ErrorIs(t, err, ErrNormalizationLimit)
			require.Nil(t, result)
		})
	}

	// A compact YAML document still consumes output budget for each use of
	// its anchored string.
	yaml := "openapi: 3.1.0\nx-value: &text " + strings.Repeat("a", 120) +
		"\nx-list: [*text, *text, *text, *text]\n"
	bounded := normalizationLimits()
	bounded.MaxOutputBytes = 400
	result, err := Normalize(t.Context(), &Acquired{Document: []byte(yaml)}, bounded)
	require.ErrorIs(t, err, ErrNormalizationLimit)
	require.Nil(t, result)
}

// TestNormalizeHonorsCancellation requires cancellation errors to retain their
// identity across the source normalization boundary.
func TestNormalizeHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := Normalize(ctx, &Acquired{Document: []byte(`{"openapi":"3.1.0"}`)}, normalizationLimits())
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
}
