package pagination

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type FakeCursor struct {
	Value string `json:"value"`
}

// TestCursorScopeIsolation verifies that an encrypted legacy cursor cannot
// bypass a request binding, even when both readers share the same key.
func TestCursorScopeIsolation(t *testing.T) {
	t.Parallel()
	enc := NewRandomCursorEncryptor()
	scoped := WithCursorScope(t.Context(), "/actors", func() (string, error) { return "scope", nil })

	// An old server or internal walk issues a cursor with no request binding.
	legacy, err := MakeCursor(t.Context(), enc, FakeCursor{Value: "old filters"})
	require.NoError(t, err)
	_, err = ParseCursor[FakeCursor](scoped, enc, legacy)
	require.Error(t, err)

	// An unscoped reader must also reject a new token instead of decoding
	// its binding as a zero-valued filter object.
	bound, err := MakeCursor(scoped, enc, FakeCursor{Value: "new filters"})
	require.NoError(t, err)
	_, err = ParseCursor[FakeCursor](t.Context(), enc, bound)
	require.Error(t, err)

	// Failure to obtain the current scope must never fall back to an unbound cursor.
	failure := errors.New("scope unavailable")
	broken := WithCursorScope(t.Context(), "/actors", func() (string, error) { return "", failure })
	token, err := MakeCursor(broken, enc, FakeCursor{})
	require.ErrorIs(t, err, failure)
	require.Empty(t, token)
	_, err = ParseCursor[FakeCursor](broken, enc, bound)
	require.ErrorIs(t, err, failure)
}

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()
	enc := NewDefaultCursorEncryptor([]byte("0123456789abcdef0123456789abcdef"))

	cursor, err := MakeCursor(context.Background(), enc, &FakeCursor{
		Value: "some-value",
	})
	require.NoError(t, err)
	require.NotEmpty(t, cursor)

	parsed, err := ParseCursor[FakeCursor](context.Background(), enc, cursor)
	require.NoError(t, err)
	require.Equal(t, "some-value", parsed.Value)
}
