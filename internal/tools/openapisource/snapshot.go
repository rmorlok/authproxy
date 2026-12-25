package openapisource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/util"
)

// ErrSnapshotLimit identifies data that exceeds the snapshot byte budget or
// a caller that did not set a positive budget.
var ErrSnapshotLimit = errors.New("OpenAPI source snapshot byte limit exceeded")

// ErrInvalidSnapshot indicates a missing, malformed, or unreadable source
// snapshot. The error never includes its contents or URLs.
var ErrInvalidSnapshot = errors.New("invalid OpenAPI source snapshot")

// ErrSnapshotDigestMismatch indicates the supplied digest does not identify
// the plaintext snapshot bytes. Encryption and decryption belong to the caller.
var ErrSnapshotDigestMismatch = errors.New("OpenAPI source snapshot digest mismatch")

// snapshotFormatVersion versions the storage envelope independently of both
// the provider's OpenAPI version and the normalization rules used at capture.
const snapshotFormatVersion = 1

// snapshotEnvelope contains private replay material. Attempt diagnostics and
// ownership live with the generation rather than in the content identity.
type snapshotEnvelope struct {
	FormatVersion int         `json:"formatVersion"`
	Source        *Normalized `json:"source"`
}

// EncodeSnapshot serializes the output of Normalize and returns private bytes
// and their lowercase SHA-256 digest. Map entries are emitted in key order.
// Preserve the captured base URI so the resolver can apply content-defined
// identities such as $self on replay. The caller must encrypt the bytes before
// storing them and keep source unchanged during this call.
func EncodeSnapshot(
	ctx context.Context,
	source *Normalized,
	maxBytes int,
) ([]byte, string, error) {
	if err := checkSnapshotSource(ctx, source, maxBytes); err != nil {
		return nil, "", err
	}

	encoded, err := json.Marshal(snapshotEnvelope{
		FormatVersion: snapshotFormatVersion,
		Source:        source,
	})
	if err != nil {
		return nil, "", ErrInvalidSnapshot
	}

	if len(encoded) > maxBytes {
		return nil, "", ErrSnapshotLimit
	}

	digest := snapshotDigest(encoded)

	if err := ctx.Err(); err != nil {
		return nil, "", err
	}

	return encoded, digest, nil
}

// DecodeSnapshot verifies and restores a decrypted snapshot. It preserves the
// captured JSON and versions without renormalizing or retrieving documents.
// The result owns its JSON buffers. The caller can rebuild the offline resolver
// with the restored capture and its usual traversal limits.
func DecodeSnapshot(
	ctx context.Context,
	raw []byte,
	expectedDigest string,
	maxBytes int,
) (*Normalized, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxBytes <= 0 || len(raw) > maxBytes {
		return nil, ErrSnapshotLimit
	}
	if len(raw) == 0 {
		return nil, ErrInvalidSnapshot
	}
	if snapshotDigest(raw) != expectedDigest {
		return nil, ErrSnapshotDigestMismatch
	}

	var envelope snapshotEnvelope
	if err := util.DecodeJSONStrict(raw, &envelope); err != nil ||
		envelope.FormatVersion != snapshotFormatVersion {
		return nil, ErrInvalidSnapshot
	}

	if err := checkSnapshotSource(ctx, envelope.Source, maxBytes); err != nil {
		return nil, err
	}

	if envelope.Source.References == nil {
		envelope.Source.References = make(map[string]common.RawJSON)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return envelope.Source, nil
}

// checkSnapshotSource admits normalized bytes and metadata before allocating
// the envelope. Encoding can add escaping and framing, so EncodeSnapshot also
// checks the final size. The caller admits document depth/values in Normalize
// or NewReferenceResolver.
func checkSnapshotSource(
	ctx context.Context,
	source *Normalized,
	maxBytes int,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if maxBytes <= 0 {
		return ErrSnapshotLimit
	}
	if source == nil ||
		len(source.Document) == 0 ||
		source.Document[0] != '{' ||
		source.NormalizationVersion <= 0 {
		return ErrInvalidSnapshot
	}

	remaining := maxBytes
	for _, size := range [...]int{
		len(source.Document),
		len(source.DocumentURI),
		len(source.BaseURI),
		len(source.Version),
	} {
		if size > remaining {
			return ErrSnapshotLimit
		}
		remaining -= size
	}

	if source.Version != "2.0" &&
		!supportedOpenAPIVersion.MatchString(source.Version) {
		return ErrInvalidSnapshot
	}

	for uri, document := range source.References {
		if err := ctx.Err(); err != nil {
			return err
		}

		if uri == "" || len(document) == 0 {
			return ErrInvalidSnapshot
		}

		if len(uri) > remaining || len(document) > remaining-len(uri) {
			return ErrSnapshotLimit
		}

		remaining -= len(uri) + len(document)
	}

	return nil
}

// snapshotDigest identifies exact plaintext bytes and is independent of the
// namespace encryption key and the time of a refresh.
func snapshotDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
