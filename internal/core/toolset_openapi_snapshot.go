package core

import (
	"context"
	"errors"

	"github.com/rmorlok/authproxy/internal/encfield"
	"github.com/rmorlok/authproxy/internal/tools/openapisource"
)

var (
	errEncryptOpenAPISourceSnapshot = errors.New("failed to encrypt OpenAPI source snapshot")
	errDecryptOpenAPISourceSnapshot = errors.New("failed to decrypt OpenAPI source snapshot")
)

// encryptOpenAPISourceSnapshot prepares a private artifact for the namespace
// that owns the ToolSet. Its caller supplies an authorized, normalized capture.
// The returned digest identifies the source independently of key rotation.
func (s *service) encryptOpenAPISourceSnapshot(
	ctx context.Context,
	toolSet *ToolSet,
	source *openapisource.Normalized,
	maxBytes int,
) (encfield.EncryptedField, string, error) {
	if toolSet == nil || toolSet.GetNamespace() == "" {
		return encfield.EncryptedField{}, "", errors.New("OpenAPI source snapshot requires an owning ToolSet namespace")
	}

	plaintext, digest, err := openapisource.EncodeSnapshot(ctx, source, maxBytes)
	if err != nil {
		return encfield.EncryptedField{}, "", err
	}

	field, err := s.encrypt.EncryptForNamespace(ctx, toolSet.GetNamespace(), plaintext)
	if err := openAPISnapshotEncryptionError(
		ctx,
		err,
		errEncryptOpenAPISourceSnapshot,
	); err != nil {
		return encfield.EncryptedField{}, "", err
	}

	if field.ID.IsNil() || field.Data == "" {
		return encfield.EncryptedField{}, "", errEncryptOpenAPISourceSnapshot
	}

	return field, digest, nil
}

// decryptOpenAPISourceSnapshot opens a captured artifact for a caller that has
// already authorized access to its generation. The codec checks its identity
// and byte limit before returning the private normalized documents.
func (s *service) decryptOpenAPISourceSnapshot(
	ctx context.Context,
	field encfield.EncryptedField,
	digest string,
	maxBytes int,
) (*openapisource.Normalized, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 {
		return nil, openapisource.ErrSnapshotLimit
	}
	if field.ID.IsNil() || field.Data == "" {
		return nil, openapisource.ErrInvalidSnapshot
	}

	plaintext, err := s.encrypt.Decrypt(ctx, field)
	if err := openAPISnapshotEncryptionError(
		ctx,
		err,
		errDecryptOpenAPISourceSnapshot,
	); err != nil {
		return nil, err
	}
	
	return openapisource.DecodeSnapshot(ctx, plaintext, digest, maxBytes)
}

// openAPISnapshotEncryptionError preserves cancellation without disclosing
// underlying storage, encryption key, or payload details.
func openAPISnapshotEncryptionError(ctx context.Context, err, failure error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		return failure
	}
}
