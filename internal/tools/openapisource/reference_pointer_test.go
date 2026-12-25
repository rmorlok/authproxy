package openapisource

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReferencePointerSelectsValues distinguishes root, null, and escaped keys.
func TestReferencePointerSelectsValues(t *testing.T) {
	document := map[string]any{
		"":           "empty key",
		"tasks/a~b":  []any{nil, false, map[string]any{"é": true}},
		"~1":         "literal tilde and digit",
		"encoded%2F": "literal percent encoding",
		"01":         "array index syntax does not apply to object keys",
	}
	for _, fixture := range []struct {
		name    string
		pointer string
		want    any
	}{
		{"root", "", document},
		{"empty key", "/", "empty key"},
		{"null element", "/tasks~1a~0b/0", nil},
		{"false element", "/tasks~1a~0b/1", false},
		{"Unicode key", "/tasks~1a~0b/2/é", true},
		{"single unescape", "/~01", "literal tilde and digit"},
		{"no percent decoding", "/encoded%2F", "literal percent encoding"},
		{"numeric key", "/01", "array index syntax does not apply to object keys"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// The pointer selects exactly one value, with no coercion.
			value, err := referencePointer(t.Context(), document, fixture.pointer)
			require.NoError(t, err)
			require.Equal(t, fixture.want, value)
		})
	}
}

// TestReferencePointerRejectsInvalidTargets checks syntax and lookup failures
// separately, including array tokens that would pass ordinary integer parsing.
func TestReferencePointerRejectsInvalidTargets(t *testing.T) {
	document := map[string]any{"items": []any{nil, "item"}}
	for _, fixture := range []struct {
		name    string
		pointer string
		wantErr error
	}{
		{"named anchor", "anchor", ErrUnsupportedReferenceFragment},
		{"invalid UTF-8", "/\xff", ErrInvalidReferencePointer},
		{"unknown escape", "/items~2", ErrInvalidReferencePointer},
		{"incomplete escape", "/items~", ErrInvalidReferencePointer},
		{"missing key", "/missing", ErrReferenceTargetNotFound},
		{"child of null", "/items/0/child", ErrReferenceTargetNotFound},
		{"out of range", "/items/2", ErrReferenceTargetNotFound},
		{"redundant zero", "/items/01", ErrReferenceTargetNotFound},
		{"plus sign", "/items/+1", ErrReferenceTargetNotFound},
		{"negative index", "/items/-1", ErrReferenceTargetNotFound},
		{"overflow", "/items/18446744073709551616", ErrReferenceTargetNotFound},
		{"append marker", "/items/-", ErrReferenceTargetNotFound},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Errors have stable identities and return no partial selection.
			value, err := referencePointer(t.Context(), document, fixture.pointer)
			require.ErrorIs(t, err, fixture.wantErr)
			require.Nil(t, value)
		})
	}
}

// TestReferencePointerHonorsCancellation checks that a valid pointer returns
// the caller's cancellation error when selection is already canceled.
func TestReferencePointerHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// The same pointer would otherwise resolve to a valid value.
	value, err := referencePointer(ctx, map[string]any{"item": true}, "/item")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, value)
}
