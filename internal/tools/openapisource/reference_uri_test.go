package openapisource

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestResolveDocumentURI covers base resolution and spelling retained for
// query-sensitive lookups and non-HTTP document identities.
func TestResolveDocumentURI(t *testing.T) {
	for _, fixture := range []struct {
		name      string
		base      string
		reference string
		want      string
	}{
		{"relative path", "https://api.example/v1/spec", "../models/Item#/$defs/T", "https://api.example/models/Item#/$defs/T"},
		{"inline fragment", "", "#/definitions/T", "#/definitions/T"},
		{"empty path and fragment", "https://api.example", "#", "https://api.example"},
		{"explicit empty query on base", "https://api.example?", "#/T", "https://api.example?#/T"},
		{"replace query", "https://api.example?token=secret", "?#/T", "https://api.example?#/T"},
		{"inherit query", "https://api.example/spec?token=secret", "#/T", "https://api.example/spec?token=secret#/T"},
		{"URN fragment", "urn:example:schema", "#/T", "urn:example:schema#/T"},
		{"absolute URN", "", "urn:example:schema#/T", "urn:example:schema#/T"},
		{"file with empty authority", "file:///bundle/spec", "shared", "file:///bundle/shared"},
		{"file without authority", "file:/bundle/spec", "shared", "file:/bundle/shared"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// An inline document can omit its base. All other bases are identities.
			var base *url.URL
			if fixture.base != "" {
				var err error
				base, err = parseReferenceURI(fixture.base)
				require.NoError(t, err)
			}
			ref, err := parseReferenceURI(fixture.reference)
			require.NoError(t, err)
			resolved, err := resolveDocumentURI(base, ref)
			require.NoError(t, err)
			require.Equal(t, fixture.want, resolved.String())
		})
	}

	// Relative paths have no meaning without a hierarchical base.
	ref, err := parseReferenceURI("models/item")
	require.NoError(t, err)
	urn, err := parseReferenceURI("urn:example:spec")
	require.NoError(t, err)
	for _, base := range []*url.URL{nil, urn} {
		_, err := resolveDocumentURI(base, ref)
		require.ErrorIs(t, err, ErrInvalidReferenceURI)
	}
}

// TestParseReferenceURIRejectsInvalidInput checks that parser errors never
// repeat credentials or other source text.
func TestParseReferenceURIRejectsInvalidInput(t *testing.T) {
	for _, raw := range []string{
		"https://secret@example.test/path",
		"https://example.test/?token=secret%",
		"https://example.test/secret\n",
		"https://example.test/secret path",
		"https://example.test/#/secret#extra",
		"urn:example:secret%xy",
		"//#/secret",
		"///secret",
		"{{secret}}",
	} {
		// Errors for these distinct inputs share a safe error identity.
		parsed, err := parseReferenceURI(raw)
		require.ErrorIs(t, err, ErrInvalidReferenceURI)
		require.NotContains(t, err.Error(), "secret")
		require.Nil(t, parsed)
	}
}

// TestDocumentURIKey checks normalized spelling without conflating distinct
// path or query encodings.
func TestDocumentURIKey(t *testing.T) {
	for raw, want := range map[string]string{
		"HTTPS://API.EXAMPLE/dir/../Item%2fspec?X=One%3aTwo#/T": "https://api.example/Item%2Fspec?X=One%3ATwo",
		"https://api.example/Item/spec?X=One:Two":               "https://api.example/Item/spec?X=One:Two",
		"https://api.example/item?z=2&a=1":                      "https://api.example/item?z=2&a=1",
		"https://api.example?":                                  "https://api.example?",
		"https://api.example/#":                                 "https://api.example/",
		"https://[FE80::1%25EN0]:8080/item":                     "https://[fe80::1%25EN0]:8080/item",
		"URN:example:Item#anchor":                               "urn:example:Item",
	} {
		// The lookup key does not alter the caller's parsed URI.
		uri, err := parseReferenceURI(raw)
		require.NoError(t, err)
		original := uri.String()
		require.Equal(t, want, documentURIKey(uri))
		require.Equal(t, original, uri.String())
	}
}
