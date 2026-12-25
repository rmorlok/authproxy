package openapisource

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

const snapshotTestLimit = 4096

// snapshotDigestForTest hashes the stored bytes independently of the codec.
func snapshotDigestForTest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// TestSnapshotRoundTrip preserves source identities and exact JSON values
// through detached storage, including the base used to resolve relative $self.
func TestSnapshotRoundTrip(t *testing.T) {
	const documentURI = "https://provider.example/download?token=private"
	const baseURI = "https://provider.example/config/root.json"
	const effectiveURI = "https://provider.example/config/spec/root.json"
	const modelURI = "https://provider.example/config/spec/models.json"
	const falseURI = "urn:example:deny"
	const nullURI = "urn:example:null"
	capture := &Acquired{
		Document:    []byte("openapi: 3.2.1\n$self: spec/root.json\npaths: {}\nx-precision: 9007199254740993\n"),
		DocumentURI: documentURI,
		BaseURI:     baseURI,
		References: map[string][]byte{
			modelURI: []byte("maximum: 1.2300e+02\n"),
			falseURI: []byte("false"),
			nullURI:  []byte("null"),
		},
	}
	source, err := Normalize(t.Context(), capture, normalizationLimits())
	require.NoError(t, err)

	// Normalization erases formatting and property order differences while
	// retaining exact numeric lexemes and the authored reference addresses.
	jsonSource, err := Normalize(t.Context(), &Acquired{
		Document:    []byte(`{"paths":{},"x-precision":9007199254740993,"openapi":"3.2.1","$self":"spec/root.json"}`),
		DocumentURI: documentURI,
		BaseURI:     baseURI,
		References: map[string][]byte{
			nullURI:  []byte(" null \n"),
			falseURI: []byte(" false \n"),
			modelURI: []byte(`{"maximum":1.2300e+02}`),
		},
	}, normalizationLimits())
	require.NoError(t, err)
	payload, digest, err := EncodeSnapshot(t.Context(), source, snapshotTestLimit)
	require.NoError(t, err)
	require.Equal(t, snapshotDigestForTest(payload), digest)
	require.Contains(t, string(payload), `"formatVersion":1`)
	otherPayload, otherDigest, err := EncodeSnapshot(t.Context(), jsonSource, snapshotTestLimit)
	require.NoError(t, err)
	require.Equal(t, payload, otherPayload)
	require.Equal(t, digest, otherDigest)

	// Neither the source object nor the storage buffer owns the loaded values.
	clear(source.Document)
	clear(source.References[modelURI])
	delete(source.References, falseURI)
	loaded, err := DecodeSnapshot(t.Context(), payload, digest, snapshotTestLimit)
	require.NoError(t, err)
	clear(payload)
	require.Equal(t, jsonSource, loaded)
	require.Contains(t, string(loaded.Document), `"x-precision":9007199254740993`)
	require.Equal(t, common.RawJSON(`{"maximum":1.2300e+02}`), loaded.References[modelURI])
	require.Equal(t, common.RawJSON(`false`), loaded.References[falseURI])
	require.Equal(t, common.RawJSON(`null`), loaded.References[nullURI])

	// Offline replay resolves the relative $self against the stored pre-$self
	// context exactly once, then uses that effective base for the bundled model.
	resolver, err := NewReferenceResolver(t.Context(), loaded, testReferenceLimits())
	require.NoError(t, err)
	root, err := resolver.Resolve(t.Context(), documentURI, "")
	require.NoError(t, err)
	require.Equal(t, effectiveURI, root.BaseURI)
	model, err := resolver.Resolve(t.Context(), documentURI, "models.json#/maximum")
	require.NoError(t, err)
	require.Equal(t, modelURI, model.DocumentURI)
	require.Equal(t, common.RawJSON(`1.2300e+02`), model.Value)
}

// TestSnapshotDigestTracksSourceContent includes the document, version, bundle
// and URI context. Equivalent missing and empty bundles share an identity.
func TestSnapshotDigestTracksSourceContent(t *testing.T) {
	source, err := Normalize(t.Context(), &Acquired{
		Document:    []byte(`{"openapi":"3.1.0","paths":{}}`),
		DocumentURI: "https://provider.example/root.json",
		BaseURI:     "https://provider.example/api/root.json",
	}, normalizationLimits())
	require.NoError(t, err)
	payload, digest, err := EncodeSnapshot(t.Context(), source, snapshotTestLimit)
	require.NoError(t, err)

	withoutRefs := *source
	withoutRefs.References = nil
	otherPayload, otherDigest, err := EncodeSnapshot(t.Context(), &withoutRefs, snapshotTestLimit)
	require.NoError(t, err)
	require.Equal(t, payload, otherPayload)
	require.Equal(t, digest, otherDigest)
	for _, fixture := range []struct {
		name   string
		change func(*Normalized)
	}{
		{"document", func(s *Normalized) { s.Document = common.RawJSON(`{"openapi":"3.1.0","paths":{},"x-added":true}`) }},
		{"document URI", func(s *Normalized) { s.DocumentURI = "https://provider.example/change.json" }},
		{"base URI", func(s *Normalized) { s.BaseURI = "https://provider.example/changed/root.json" }},
		{"reference", func(s *Normalized) {
			s.References = map[string]common.RawJSON{"urn:example:model": common.RawJSON("false")}
		}},
		{"source version", func(s *Normalized) {
			s.Version = "3.1.1"
			s.Document = common.RawJSON(`{"openapi":"3.1.1","paths":{}}`)
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Changing captured content or its interpretation changes the digest.
			changed := *source
			fixture.change(&changed)
			_, changedDigest, err := EncodeSnapshot(t.Context(), &changed, snapshotTestLimit)
			require.NoError(t, err)
			require.NotEqual(t, digest, changedDigest)
		})
	}
}

// TestSnapshotVerification checks exact bounds, the snapshot digest,
// version validation, private errors, and cancellation.
func TestSnapshotVerification(t *testing.T) {
	source, err := Normalize(t.Context(), &Acquired{
		Document:    []byte(`{"openapi":"3.1.0","paths":{}}`),
		DocumentURI: "https://provider.example/root.json?token=private",
	}, normalizationLimits())
	require.NoError(t, err)
	payload, digest, err := EncodeSnapshot(t.Context(), source, snapshotTestLimit)
	require.NoError(t, err)
	encoded, actualDigest, err := EncodeSnapshot(t.Context(), source, len(payload))
	require.NoError(t, err)
	require.Equal(t, payload, encoded)
	require.Equal(t, digest, actualDigest)
	_, err = DecodeSnapshot(t.Context(), payload, digest, len(payload))
	require.NoError(t, err)

	// One byte under the exact stored size fails at either boundary.
	encoded, actualDigest, err = EncodeSnapshot(t.Context(), source, len(payload)-1)
	require.ErrorIs(t, err, ErrSnapshotLimit)
	require.Nil(t, encoded)
	require.Empty(t, actualDigest)
	decoded, err := DecodeSnapshot(t.Context(), payload, digest, len(payload)-1)
	require.ErrorIs(t, err, ErrSnapshotLimit)
	require.Nil(t, decoded)

	unsupported := bytes.Replace(payload, []byte(`"formatVersion":1`), []byte(`"formatVersion":2`), 1)
	for _, fixture := range []struct {
		name   string
		raw    []byte
		digest string
		err    error
	}{
		{"wrong digest", payload, strings.Repeat("0", 64), ErrSnapshotDigestMismatch},
		{"tampered payload", bytes.Replace(payload, []byte("private"), []byte("changed"), 1), digest, ErrSnapshotDigestMismatch},
		{"unsupported format", unsupported, snapshotDigestForTest(unsupported), ErrInvalidSnapshot},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Errors tell the caller why decoding failed without exposing source data.
			decoded, err := DecodeSnapshot(t.Context(), fixture.raw, fixture.digest, snapshotTestLimit)
			require.ErrorIs(t, err, fixture.err)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, decoded)
		})
	}

	// A canceled preparation or load preserves the context's error identity.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = EncodeSnapshot(ctx, source, snapshotTestLimit)
	require.ErrorIs(t, err, context.Canceled)
	_, err = DecodeSnapshot(ctx, payload, digest, snapshotTestLimit)
	require.ErrorIs(t, err, context.Canceled)
}
