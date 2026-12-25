package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encfield"
	encryptMock "github.com/rmorlok/authproxy/internal/encrypt/mock"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
	"github.com/stretchr/testify/require"
)

// openAPISnapshotFixture pairs a normalized source and an owning ToolSet.
func openAPISnapshotFixture(t *testing.T) (*ToolSet, *openapisource.Normalized) {
	t.Helper()
	const uri = "https://provider.example/spec/openapi.json?token=private"
	source, err := openapisource.Normalize(t.Context(), &openapisource.Acquired{
		Document:    []byte(`{"openapi":"3.1.0","x-max":9007199254740993}`),
		DocumentURI: uri,
		BaseURI:     "https://provider.example/spec/openapi.json",
		References:  map[string][]byte{"urn:example:denied": []byte(`false`)},
	}, openapisource.NormalizationLimits{
		MaxInputBytes: 1024, MaxOutputBytes: 1024, MaxDepth: 8, MaxValues: 64,
	})
	require.NoError(t, err)
	return &ToolSet{logical: database.ToolSet{Namespace: "root.product"}}, source
}

// TestOpenAPISourceSnapshotEncryptionRoundTrip verifies namespace selection
// and recovery of the exact capture through the snapshot codec.
func TestOpenAPISourceSnapshotEncryptionRoundTrip(t *testing.T) {
	toolSet, source := openAPISnapshotFixture(t)
	ctx := t.Context()
	encryption := encryptMock.NewMockE(gomock.NewController(t))
	s := &service{encrypt: encryption}
	sealed := encfield.EncryptedField{ID: "dek_snapshot", Data: "sealed-source"}
	var plaintext []byte

	// The owner namespace selects the key even though the source URI is external.
	encryption.EXPECT().EncryptForNamespace(ctx, toolSet.GetNamespace(), gomock.Any()).DoAndReturn(
		func(_ context.Context, _ string, raw []byte) (encfield.EncryptedField, error) {
			plaintext = bytes.Clone(raw)
			return sealed, nil
		},
	)
	field, digest, err := s.encryptOpenAPISourceSnapshot(ctx, toolSet, source, 4096)
	require.NoError(t, err)
	require.Equal(t, sealed, field)
	require.NotEmpty(t, digest)
	require.Contains(t, string(plaintext), "token=private")

	// Decode authenticated plaintext and verify all private provenance survived.
	encryption.EXPECT().Decrypt(ctx, sealed).Return(plaintext, nil)
	decoded, err := s.decryptOpenAPISourceSnapshot(ctx, field, digest, 4096)
	require.NoError(t, err)
	require.Equal(t, source, decoded)

	// Decrypting a payload with different bytes still requires its own digest.
	encryption.EXPECT().Decrypt(ctx, sealed).Return(append(bytes.Clone(plaintext), ' '), nil)
	decoded, err = s.decryptOpenAPISourceSnapshot(ctx, field, digest, 4096)
	require.ErrorIs(t, err, openapisource.ErrSnapshotDigestMismatch)
	require.Nil(t, decoded)
}

// TestOpenAPISourceSnapshotRejectsBeforeEncryption verifies the codec and
// owning namespace must be valid before the key service receives data.
func TestOpenAPISourceSnapshotRejectsBeforeEncryption(t *testing.T) {
	toolSet, source := openAPISnapshotFixture(t)
	// The mock has no expectations, so any encryption call would fail the test.
	s := &service{encrypt: encryptMock.NewMockE(gomock.NewController(t))}

	for _, tc := range []struct {
		name     string
		toolSet  *ToolSet
		source   *openapisource.Normalized
		maxBytes int
		want     error
	}{
		{"missing owner", nil, source, 4096, nil},
		{"missing namespace", &ToolSet{}, source, 4096, nil},
		{"invalid source", toolSet, nil, 4096, openapisource.ErrInvalidSnapshot},
		{"source exceeds budget", toolSet, source, 1, openapisource.ErrSnapshotLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Invalid input never produces a candidate ciphertext or digest.
			field, digest, err := s.encryptOpenAPISourceSnapshot(t.Context(), tc.toolSet, tc.source, tc.maxBytes)
			require.Error(t, err)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
			require.True(t, field.IsZero())
			require.Empty(t, digest)
		})
	}
}

// TestOpenAPISourceSnapshotRejectsBeforeDecryption verifies that the caller
// provides a positive limit and complete ciphertext before loading a key.
func TestOpenAPISourceSnapshotRejectsBeforeDecryption(t *testing.T) {
	s := &service{encrypt: encryptMock.NewMockE(gomock.NewController(t))}

	// Partial values from storage cannot identify a complete encrypted artifact.
	for _, field := range []encfield.EncryptedField{{}, {ID: "dek_snapshot"}, {Data: "sealed-source"}} {
		decoded, err := s.decryptOpenAPISourceSnapshot(t.Context(), field, "digest", 4096)
		require.ErrorIs(t, err, openapisource.ErrInvalidSnapshot)
		require.Nil(t, decoded)
	}

	// A missing byte limit also prevents any attempt to load a key.
	field := encfield.EncryptedField{ID: "dek_snapshot", Data: "sealed-source"}
	decoded, err := s.decryptOpenAPISourceSnapshot(t.Context(), field, "digest", 0)
	require.ErrorIs(t, err, openapisource.ErrSnapshotLimit)
	require.Nil(t, decoded)
}

// TestOpenAPISourceSnapshotEncryptionErrors removes private error details and
// preserves caller-visible cancellation categories.
func TestOpenAPISourceSnapshotEncryptionErrors(t *testing.T) {
	toolSet, source := openAPISnapshotFixture(t)
	ctx := t.Context()
	encryption := encryptMock.NewMockE(gomock.NewController(t))
	s := &service{encrypt: encryption}
	sealed := encfield.EncryptedField{ID: "dek_snapshot", Data: "sealed-source"}
	privateErr := errors.New("operation failed for token=private")

	// A write failure returns no candidate and hides key service details.
	encryption.EXPECT().EncryptForNamespace(ctx, toolSet.GetNamespace(), gomock.Any()).Return(sealed, privateErr)
	field, digest, err := s.encryptOpenAPISourceSnapshot(ctx, toolSet, source, 4096)
	require.ErrorIs(t, err, errEncryptOpenAPISourceSnapshot)
	require.NotContains(t, err.Error(), "private")
	require.True(t, field.IsZero())
	require.Empty(t, digest)

	// A decryption failure likewise exposes only the artifact operation.
	encryption.EXPECT().Decrypt(ctx, sealed).Return(nil, privateErr)
	decoded, err := s.decryptOpenAPISourceSnapshot(ctx, sealed, "digest", 4096)
	require.ErrorIs(t, err, errDecryptOpenAPISourceSnapshot)
	require.NotContains(t, err.Error(), "private")
	require.Nil(t, decoded)

	// A wrapped deadline preserves its category without the wrapper text.
	encryption.EXPECT().Decrypt(ctx, sealed).Return(nil, fmt.Errorf("token=private: %w", context.DeadlineExceeded))
	decoded, err = s.decryptOpenAPISourceSnapshot(ctx, sealed, "digest", 4096)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotContains(t, err.Error(), "private")
	require.Nil(t, decoded)
}
