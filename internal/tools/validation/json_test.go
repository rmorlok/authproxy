package validation

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testLimits supplies small explicit allowances that keep test failures local
// to the one bound each scenario changes.
func testLimits() Limits {
	return Limits{MaxInputBytes: 4096, MaxOutputBytes: 4096, MaxDepth: 8, MaxValues: 100}
}

// TestJSONDataBounds checks inclusive configured byte and structural limits
// through the input validator.
func TestJSONDataBounds(t *testing.T) {
	for name, test := range map[string]struct {
		raw   string
		limit func(*Limits)
		ok    bool
	}{
		"byte boundary":          {` {"a":0} `, func(l *Limits) { l.MaxInputBytes = 9 }, true},
		"byte overflow":          {` {"a":0} `, func(l *Limits) { l.MaxInputBytes = 8 }, false},
		"root container":         {`{"a":0}`, func(l *Limits) { l.MaxDepth = 1 }, true},
		"nested container":       {`{"a":[]}`, func(l *Limits) { l.MaxDepth = 1 }, false},
		"depth boundary":         {`{"a":[0]}`, func(l *Limits) { l.MaxDepth = 2 }, true},
		"depth overflow":         {`{"a":[[]]}`, func(l *Limits) { l.MaxDepth = 2 }, false},
		"values boundary":        {`{"a":[null,false]}`, func(l *Limits) { l.MaxValues = 4 }, true},
		"values overflow":        {`{"a":[null,false,0]}`, func(l *Limits) { l.MaxValues = 4 }, false},
		"keys are not values":    {`{"a":null,"b":false}`, func(l *Limits) { l.MaxValues = 3 }, true},
		"empty containers count": {`{"a":[],"b":{}}`, func(l *Limits) { l.MaxValues = 2 }, false},
	} {
		t.Run(name, func(t *testing.T) {
			// Isolate the configured bound from schema constraints.
			limits := testLimits()
			test.limit(&limits)
			program, err := Compile(common.RawJSON(`{"type":"object"}`), nil, limits)
			require.NoError(t, err)
			value, err := program.ValidateInput(context.Background(), common.RawJSON(test.raw))
			if test.ok {
				require.NoError(t, err)
				require.NotNil(t, value)
			} else {
				require.ErrorIs(t, err, ErrLimit)
				assert.Nil(t, value, "rejected data must not produce partial arguments")
			}
		})
	}
}

// TestJSONOutputBounds verifies output has its own byte allowance and shares
// the input's configured structural bounds.
func TestJSONOutputBounds(t *testing.T) {
	limits := testLimits()
	limits.MaxOutputBytes = 4
	limits.MaxDepth = 1
	limits.MaxValues = 2
	program, err := Compile(common.RawJSON(`{"type":"object"}`), common.RawJSON(`true`), limits)
	require.NoError(t, err)

	// Values exactly at the output limits remain valid, including JSON null.
	for _, raw := range []string{`null`, `[1]`, `1e2`} {
		require.NoError(t, program.ValidateOutput(context.Background(), common.RawJSON(raw)))
	}
	for _, raw := range []string{`null `, `[[]]`, `[1,2]`} {
		require.ErrorIs(t, program.ValidateOutput(context.Background(), common.RawJSON(raw)), ErrLimit)
	}
	// The separate input cap still permits an object larger than four bytes.
	_, err = program.ValidateInput(context.Background(), common.RawJSON(`{"long-name":true}`))
	require.NoError(t, err)
}

// TestJSONNumberBounds checks the fixed number budget on both runtime paths.
func TestJSONNumberBounds(t *testing.T) {
	// A numeric constraint exercises native comparisons for admitted values.
	program, err := Compile(
		common.RawJSON(`{"type":"object","properties":{"n":{"minimum":0}}}`),
		common.RawJSON(`{"minimum":0}`),
		testLimits(),
	)
	require.NoError(t, err)
	for _, test := range []struct {
		name   string
		number string
		valid  bool
	}{
		{"positive exponent at limit", "1e+4095", true},
		{"positive exponent over limit", "1e+4096", false},
		{"negative exponent at limit", "1E-4095", true},
		{"negative exponent over limit", "1E-4096", false},
		{"fractional mantissa at limit", "1.25e4093", true},
		{"fractional mantissa over limit", "1.25e4094", false},
		{"leading exponent zeros", "1e000004095", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Use the same number as one argument and as a scalar result.
			params, inputErr := program.ValidateInput(t.Context(), common.RawJSON(`{"n":`+test.number+`}`))
			outputErr := program.ValidateOutput(t.Context(), common.RawJSON(test.number))
			if test.valid {
				require.NoError(t, inputErr)
				require.Equal(t, json.Number(test.number), params["n"])
				require.NoError(t, outputErr)
			} else {
				require.ErrorIs(t, inputErr, ErrLimit)
				require.Nil(t, params)
				require.ErrorIs(t, outputErr, ErrLimit)
			}
		})
	}
}

// TestJSONRejectsAmbiguousOrMalformedData checks that parser errors cannot
// echo caller text and that duplicate properties are not silently overwritten.
func TestJSONRejectsAmbiguousOrMalformedData(t *testing.T) {
	program, err := Compile(common.RawJSON(`{"type":"object"}`), common.RawJSON(`true`), testLimits())
	require.NoError(t, err)
	for _, raw := range []string{
		``, ` `, `{"secret":"private"`, `{"secret":private}`, `{} null`, `{} private`,
		`{"secret":null,"secret":1}`, `{"nested":{"a":1,"\u0061":2}}`,
		`{"a":[1,]}`, `{"a":]}`, `{"a":[}`, "{\"a\":\"\xff\"}",
	} {
		// Both boundaries discard detailed decoder messages and partial data.
		value, err := program.ValidateInput(context.Background(), common.RawJSON(raw))
		require.ErrorIs(t, err, ErrInvalidInput, "input %q", raw)
		assert.Equal(t, ErrInvalidInput.Error(), err.Error())
		assert.Nil(t, value)
		err = program.ValidateOutput(context.Background(), common.RawJSON(raw))
		require.ErrorIs(t, err, ErrInvalidOutput, "output %q", raw)
		assert.Equal(t, ErrInvalidOutput.Error(), err.Error())
	}
}

// TestJSONDeepInputStopsAtConfiguredDepth exercises nesting well beyond the
// configured allowance without building the whole decoded tree first.
func TestJSONDeepInputStopsAtConfiguredDepth(t *testing.T) {
	limits := testLimits()
	raw := []byte(strings.Repeat("[", 1000) + "null" + strings.Repeat("]", 1000))
	_, err := decode(context.Background(), raw, limits.MaxOutputBytes, limits)
	require.ErrorIs(t, err, ErrLimit)
}

// FuzzJSONDecode compares accepted bounded values with encoding/json so token
// handling cannot silently change arrays, nulls, strings, or numeric spelling.
func FuzzJSONDecode(f *testing.F) {
	for _, raw := range []string{`{}`, `null`, `{"n":9007199254740993}`, `{"a":[false,[],{},null]}`, `1e99999999999`, `{"a":1,"a":2}`, `"\ud800"`, `[{]`} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		limits := testLimits()
		value, err := decode(context.Background(), []byte(raw), limits.MaxInputBytes, limits)
		if err != nil {
			return
		}
		require.True(t, json.Valid([]byte(raw)))
		decoder := json.NewDecoder(bytes.NewBufferString(raw))
		decoder.UseNumber()
		var expected any
		require.NoError(t, decoder.Decode(&expected))
		assert.Equal(t, expected, value)
	})
}
