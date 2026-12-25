package common

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeBoundedJSONLimits checks the inclusive budgets and decoded result
// at the shared decoder boundary.
func TestDecodeBoundedJSONLimits(t *testing.T) {
	const document = ` {"items":[9007199254740993,1.2300e+2],"name":"example"} `
	// Count whitespace toward bytes, both containers toward depth, and only
	// containers and their values toward the value budget.
	exact := JSONDecodeLimits{MaxBytes: len(document), MaxDepth: 2, MaxValues: 5}
	raw := []byte(document)
	value, err := DecodeBoundedJSON(t.Context(), raw, exact)
	require.NoError(t, err)

	// The result retains exact number text and owns its decoded storage.
	clear(raw)
	require.Equal(t, map[string]any{
		"items": []any{json.Number("9007199254740993"), json.Number("1.2300e+2")},
		"name":  "example",
	}, value)

	for name, limits := range map[string]JSONDecodeLimits{
		"bytes exceeded":     {MaxBytes: exact.MaxBytes - 1, MaxDepth: exact.MaxDepth, MaxValues: exact.MaxValues},
		"depth exceeded":     {MaxBytes: exact.MaxBytes, MaxDepth: exact.MaxDepth - 1, MaxValues: exact.MaxValues},
		"values exceeded":    {MaxBytes: exact.MaxBytes, MaxDepth: exact.MaxDepth, MaxValues: exact.MaxValues - 1},
		"nonpositive bytes":  {MaxBytes: 0, MaxDepth: exact.MaxDepth, MaxValues: exact.MaxValues},
		"nonpositive depth":  {MaxBytes: exact.MaxBytes, MaxDepth: 0, MaxValues: exact.MaxValues},
		"nonpositive values": {MaxBytes: exact.MaxBytes, MaxDepth: exact.MaxDepth, MaxValues: 0},
	} {
		t.Run(name, func(t *testing.T) {
			// An invalid or exhausted budget returns no partial value.
			value, err := DecodeBoundedJSON(t.Context(), []byte(document), limits)
			require.ErrorIs(t, err, ErrJSONDecodeLimit)
			require.Nil(t, value)
		})
	}
}

// TestDecodeBoundedJSONRejectsInvalidInput keeps parse errors distinct from
// budget failures, even when a complete value precedes the error.
func TestDecodeBoundedJSONRejectsInvalidInput(t *testing.T) {
	limits := JSONDecodeLimits{MaxBytes: 128, MaxDepth: 4, MaxValues: 16}
	for name, document := range map[string]string{
		"empty input":           "",
		"malformed value":       `{"value":[1,]}`,
		"duplicate decoded key": `{"nested":{"a":1,"\u0061":2}}`,
		"trailing value":        `{"value":1} null`,
		"trailing invalid text": `{"value":1} x`,
		"invalid UTF-8":         "\"\xff\"",
	} {
		t.Run(name, func(t *testing.T) {
			// Keep all limits above the fixture size to isolate the syntax error.
			value, err := DecodeBoundedJSON(t.Context(), []byte(document), limits)
			require.Error(t, err)
			require.NotErrorIs(t, err, ErrJSONDecodeLimit)
			require.Nil(t, value)
		})
	}
}

// TestDecodeBoundedJSONNumberLimit isolates the number budget from byte and
// structural limits by using a scalar with a short exponent spelling.
func TestDecodeBoundedJSONNumberLimit(t *testing.T) {
	limits := JSONDecodeLimits{MaxBytes: 32, MaxDepth: 1, MaxValues: 1}
	// A one-digit mantissa leaves the rest of the digit budget to the exponent.
	boundary := "1e-" + strconv.Itoa(MaxJSONSchemaNumberDigits-1)
	value, err := DecodeBoundedJSON(t.Context(), []byte(boundary), limits)
	require.NoError(t, err)
	require.Equal(t, json.Number(boundary), value)

	// One more digit of expansion exceeds the number budget.
	overflow := "1e-" + strconv.Itoa(MaxJSONSchemaNumberDigits)
	value, err = DecodeBoundedJSON(t.Context(), []byte(overflow), limits)
	require.ErrorIs(t, err, ErrJSONDecodeLimit)
	require.Nil(t, value)
}

// TestDecodeBoundedJSONCancellation checks the direct context error contract.
func TestDecodeBoundedJSONCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// A valid document returns the context error when its caller has canceled.
	value, err := DecodeBoundedJSON(ctx, []byte(`null`), JSONDecodeLimits{MaxBytes: 4, MaxDepth: 1, MaxValues: 1})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, value)
}
