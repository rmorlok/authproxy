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

// TestCursorScopeIsolation verifies that scoped and unscoped cursors are
// isolated, foreign/cross-path cursors fail as invalid, and changed grants for
// the same owner and path fail with ErrStaleCursor.
func TestCursorScopeIsolation(t *testing.T) {
	t.Parallel()
	enc := NewRandomCursorEncryptor()
	scoped := WithCursorScope(t.Context(), "/actors", "act_1", func() (string, error) { return "scope-1", nil })

	// An old server or internal walk issues a cursor with no request binding.
	legacy, err := MakeCursor(t.Context(), enc, FakeCursor{Value: "old filters"})
	require.NoError(t, err)
	_, err = ParseCursor[FakeCursor](scoped, enc, legacy)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrStaleCursor)

	// An unscoped reader must also reject a scoped token instead of decoding
	// its binding as a zero-valued filter object.
	bound, err := MakeCursor(scoped, enc, FakeCursor{Value: "new filters"})
	require.NoError(t, err)
	_, err = ParseCursor[FakeCursor](t.Context(), enc, bound)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrStaleCursor)

	// Same path and owner with unchanged scope round-trips cleanly.
	parsed, err := ParseCursor[FakeCursor](scoped, enc, bound)
	require.NoError(t, err)
	require.Equal(t, "new filters", parsed.Value)

	// Same path and owner with changed authorization fingerprint returns ErrStaleCursor.
	changedScope := WithCursorScope(t.Context(), "/actors", "act_1", func() (string, error) { return "scope-2", nil })
	_, err = ParseCursor[FakeCursor](changedScope, enc, bound)
	require.ErrorIs(t, err, ErrStaleCursor)

	// Different collection path for the same owner is invalid, not stale.
	otherPath := WithCursorScope(t.Context(), "/keys", "act_1", func() (string, error) { return "scope-1", nil })
	_, err = ParseCursor[FakeCursor](otherPath, enc, bound)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrStaleCursor)

	// Different owner on the same path is invalid, not stale.
	otherOwner := WithCursorScope(t.Context(), "/actors", "act_2", func() (string, error) { return "scope-1", nil })
	_, err = ParseCursor[FakeCursor](otherOwner, enc, bound)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrStaleCursor)

	// Failure to obtain the current scope must never fall back to an unbound cursor.
	failure := errors.New("scope unavailable")
	broken := WithCursorScope(t.Context(), "/actors", "act_1", func() (string, error) { return "", failure })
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
