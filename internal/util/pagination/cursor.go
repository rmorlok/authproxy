package pagination

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rmorlok/authproxy/internal/encfield"
)

// cursorScopeKey identifies a request's pagination binding in its context.
type cursorScopeKey struct{}

// cursorScope keeps the collection path separate from query parameters, which
// are restored from the encrypted cursor when a caller requests the next page.
type cursorScope struct {
	path        string
	fingerprint func() (string, error)
}

// WithCursorScope binds cursors to one collection path and authorization context.
// Resolve the fingerprint lazily so requests that never page pay no hashing cost.
func WithCursorScope(
	ctx context.Context,
	path string,
	fingerprint func() (string, error),
) context.Context {
	return context.WithValue(
		ctx,
		cursorScopeKey{},
		cursorScope{
			path:        path,
			fingerprint: fingerprint,
		},
	)
}

// cursorPrefix is authenticated by the same encryption as the saved filters.
// A non-JSON prefix prevents an unscoped reader from treating a scoped cursor
// as a valid query with empty filters. Internal walks retain their existing
// encrypted JSON format.
func cursorPrefix(ctx context.Context) ([]byte, error) {
	scope, ok := ctx.Value(cursorScopeKey{}).(cursorScope)
	if !ok {
		return nil, nil
	}

	fingerprint, err := scope.fingerprint()
	if err != nil {
		return nil, fmt.Errorf("failed to fingerprint cursor permissions: %w", err)
	}

	digest := sha256.Sum256([]byte(fingerprint + "\n" + scope.path))
	return append([]byte("list:v1:"), digest[:]...), nil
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
// Scoped requests also reject legacy cursors that carry no binding.
func ParseCursor[C any](ctx context.Context, enc CursorEncryptor, c string) (*C, error) {
	ef, err := encfield.ParseInlineString(c)
	if err != nil {
		return nil, fmt.Errorf("failed to parse cursor inline string: %w", err)
	}

	data, err := enc.Decrypt(ctx, ef)
	if err != nil {
		return nil, fmt.Errorf("failed to decrypt cursor: %w", err)
	}

	prefix, err := cursorPrefix(ctx)
	if err != nil {
		return nil, err
	}
	data, ok := bytes.CutPrefix(data, prefix)
	if !ok {
		return nil, errors.New("invalid cursor")
	}

	result := new(C)
	if err := json.Unmarshal(data, result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cursor: %w", err)
	}

	return result, nil
}
