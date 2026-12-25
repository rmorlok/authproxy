package common

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeBoundedYAMLExactLimits isolates the raw and expanded budgets.
func TestDecodeBoundedYAMLExactLimits(t *testing.T) {
	raw := []byte("value: &text é\ncopies: [*text, *text]\n")
	const expandedBytes = len("value") + len("copies") + 3*len("é")
	limits := JSONDecodeLimits{
		MaxBytes:  len(raw),
		MaxDepth:  3, // Root mapping, sequence, then alias traversal.
		MaxValues: 9, // Two containers, two keys, two aliases, and three string visits.
	}

	// Each use of the anchor consumes its own node and UTF-8 byte allowance.
	value, err := DecodeBoundedYAML(t.Context(), raw, limits, expandedBytes)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"value": "é", "copies": []any{"é", "é"}}, value)

	for _, fixture := range []struct {
		name    string
		reduce  func(*JSONDecodeLimits)
		maximum int
	}{
		{"input bytes", func(l *JSONDecodeLimits) { l.MaxBytes-- }, expandedBytes},
		{"depth including aliases", func(l *JSONDecodeLimits) { l.MaxDepth-- }, expandedBytes},
		{"nodes including keys and aliases", func(l *JSONDecodeLimits) { l.MaxValues-- }, expandedBytes},
		{"expanded scalar bytes", nil, expandedBytes - 1},
		{"invalid expanded limit", nil, 0},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Lower only one allowance so a different budget cannot mask the failure.
			bounded := limits
			if fixture.reduce != nil {
				fixture.reduce(&bounded)
			}
			value, err := DecodeBoundedYAML(t.Context(), raw, bounded, fixture.maximum)
			require.ErrorIs(t, err, ErrJSONDecodeLimit)
			require.Nil(t, value)
		})
	}
}

// TestDecodeBoundedYAMLNumberLimit exercises the numeric budget after
// converting a leading-zero YAML decimal to JSON number syntax.
func TestDecodeBoundedYAMLNumberLimit(t *testing.T) {
	digits := strings.Repeat("7", MaxJSONSchemaNumberDigits)
	limits := JSONDecodeLimits{MaxBytes: len(digits) + 2, MaxDepth: 1, MaxValues: 1}

	// Redundant zeroes consume scalar bytes but do not increase the magnitude.
	value, err := DecodeBoundedYAML(t.Context(), []byte("0"+digits), limits, limits.MaxBytes)
	require.NoError(t, err)
	require.Equal(t, json.Number(digits), value)

	// One more significant digit exceeds the numeric budget alone.
	value, err = DecodeBoundedYAML(t.Context(), []byte("0"+digits+"7"), limits, limits.MaxBytes)
	require.ErrorIs(t, err, ErrJSONDecodeLimit)
	require.Nil(t, value)
}

// TestDecodeBoundedYAMLRejectsInvalidDocuments distinguishes malformed input
// from a budget failure and verifies that no partial document is returned.
func TestDecodeBoundedYAMLRejectsInvalidDocuments(t *testing.T) {
	limits := JSONDecodeLimits{MaxBytes: 128, MaxDepth: 10, MaxValues: 32}
	for _, fixture := range []struct {
		name string
		raw  string
	}{
		{"duplicate key through alias", "first: &key 010\n010: one\n*key: two\n"},
		{"recursive alias", "value: &loop [*loop]\n"},
		{"additional document", "value: true\n---\nfalse\n"},
		{"non-scalar key", "? [one, two]\n: value\n"},
		{"invalid UTF-8", "value: \xff\n"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			// Keep every limit above the fixture size to isolate input validation.
			value, err := DecodeBoundedYAML(t.Context(), []byte(fixture.raw), limits, 128)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrJSONDecodeLimit)
			require.Nil(t, value)
		})
	}
}

// TestDecodeBoundedYAMLHonorsCancellation verifies cancellation is returned
// directly to the caller.
func TestDecodeBoundedYAMLHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Pass a valid document within the limits so cancellation is the only error.
	limits := JSONDecodeLimits{MaxBytes: 4, MaxDepth: 1, MaxValues: 1}
	value, err := DecodeBoundedYAML(ctx, []byte("true"), limits, 4)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, value)
}
