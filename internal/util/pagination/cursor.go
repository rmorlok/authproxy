package pagination

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rmorlok/authproxy/internal/encfield"
)

// ErrStaleCursor reports that a continuation token is authentic and belongs to
// the same caller and collection path, but the caller's authorization context
// has changed since the token was minted. Callers should restart the list.
var ErrStaleCursor = errors.New("stale cursor")

var (
	cursorV1Header = []byte("list:v1:")
	cursorV2Header = []byte("list:v2:")
)

// cursorScopeKey identifies a request's pagination binding in its context.
type cursorScopeKey struct{}

// cursorScope keeps the collection path and caller identity separate from query
// parameters (which are restored from the encrypted cursor) and from the
// authorization fingerprint (which distinguishes stale tokens from foreign or
// cross-endpoint tokens).
type cursorScope struct {
	path        string
	owner       string
	fingerprint func() (string, error)
}

// WithCursorScope binds cursors to one collection path, caller identity
// (owner), and authorization context. Resolve the fingerprint lazily so
// requests that never page pay no hashing cost.
//
// When a token matches both owner and path but fails the fingerprint check,
// ParseCursor returns ErrStaleCursor so routes can respond with HTTP 410 Gone
// rather than HTTP 400 Bad Request.
func WithCursorScope(
	ctx context.Context,
	path string,
	owner string,
	fingerprint func() (string, error),
) context.Context {
	return context.WithValue(
		ctx,
		cursorScopeKey{},
		cursorScope{
			path:        path,
			owner:       owner,
			fingerprint: fingerprint,
		},
	)
}

// cursorDigests computes the owner+path digest and authorization-scope digest
// for a scoped request. Keeping the two digests separate lets ParseCursor tell
// whether a valid encrypted token is stale for the current caller and endpoint
// (HTTP 410) versus belonging to another actor or endpoint (HTTP 400).
func cursorDigests(scope cursorScope) (ownerPathDigest, scopeDigest [sha256.Size]byte, err error) {
	fingerprint, err := scope.fingerprint()
	if err != nil {
		return ownerPathDigest, scopeDigest, fmt.Errorf("failed to fingerprint cursor permissions: %w", err)
	}

	ownerPathDigest = sha256.Sum256([]byte(scope.owner + "\n" + scope.path))
	scopeDigest = sha256.Sum256([]byte(fingerprint))
	return ownerPathDigest, scopeDigest, nil
}

// cursorPrefix builds the authenticated v2 header prepended to JSON pagination
// state for scoped requests. A non-JSON prefix prevents an unscoped reader from
// treating a scoped cursor as a valid query with empty filters. Internal walks
// retain their existing encrypted JSON format.
func cursorPrefix(ctx context.Context) ([]byte, error) {
	scope, ok := ctx.Value(cursorScopeKey{}).(cursorScope)
	if !ok {
		return nil, nil
	}

	ownerPathDigest, scopeDigest, err := cursorDigests(scope)
	if err != nil {
		return nil, err
	}

	prefix := make([]byte, 0, len(cursorV2Header)+2*sha256.Size)
	prefix = append(prefix, cursorV2Header...)
	prefix = append(prefix, ownerPathDigest[:]...)
	prefix = append(prefix, scopeDigest[:]...)
	return prefix, nil
}

// MakeCursor encrypts the request binding and JSON pagination state together.
func MakeCursor(ctx context.Context, enc CursorEncryptor, c interface{}) (string, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("failed to marshal cursor: %w", err)
	}

	prefix, err := cursorPrefix(ctx)
	if err != nil {
		return "", err
	}

	if prefix != nil {
		data = append(prefix, data...)
	}

	ef, err := enc.EncryptGlobal(ctx, data)
	if err != nil {
		return "", fmt.Errorf("failed to encrypt cursor: %w", err)
	}

	return ef.ToInlineString(), nil
}

// ParseCursor verifies the current scope before restoring any saved filters.
// Scoped requests reject legacy cursors that carry no binding, reject tokens
// from another actor or collection path as invalid, and return ErrStaleCursor
// when the same actor and collection path present a token whose authorization
// fingerprint has changed.
func ParseCursor[C any](ctx context.Context, enc CursorEncryptor, c string) (*C, error) {
	ef, err := encfield.ParseInlineString(c)
	if err != nil {
		return nil, fmt.Errorf("failed to parse cursor inline string: %w", err)
	}

	data, err := enc.Decrypt(ctx, ef)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt cursor: %w", err)
	}

	if scope, ok := ctx.Value(cursorScopeKey{}).(cursorScope); ok {
		ownerPathDigest, scopeDigest, err := cursorDigests(scope)
		if err != nil {
			return nil, err
		}

		rest, hasHeader := bytes.CutPrefix(data, cursorV2Header)
		if !hasHeader || len(rest) < 2*sha256.Size {
			return nil, errors.New("invalid cursor")
		}
		if !hmac.Equal(rest[:sha256.Size], ownerPathDigest[:]) {
			return nil, errors.New("invalid cursor")
		}
		if !hmac.Equal(rest[sha256.Size:2*sha256.Size], scopeDigest[:]) {
			return nil, ErrStaleCursor
		}
		data = rest[2*sha256.Size:]
	} else if bytes.HasPrefix(data, cursorV2Header) || bytes.HasPrefix(data, cursorV1Header) {
		return nil, errors.New("invalid cursor")
	}

	result := new(C)
	if err := json.Unmarshal(data, result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cursor: %w", err)
	}

	return result, nil
}
