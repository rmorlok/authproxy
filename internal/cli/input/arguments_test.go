package input

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// TestReadArgumentsSources checks that each source preserves exact argument
// JSON including large integers, precision, nested nulls, and whitespace.
func TestReadArgumentsSources(t *testing.T) {
	const arguments = " \n" + `{"big":9007199254740993,"decimal":0.1234567890123456789,"exponent":1E+20,"nested":[{"value":null}]}` + "\n"
	file := filepath.Join(t.TempDir(), "arguments to invoke.json")
	require.NoError(t, os.WriteFile(file, []byte(arguments), 0600))
	for _, tc := range []struct {
		name  string
		input string
		stdin io.Reader
	}{
		{"inline", arguments, iotest.ErrReader(errors.New("unexpected read"))},
		{"file", "@" + file, iotest.ErrReader(errors.New("unexpected read"))},
		{"stdin", "-", strings.NewReader(arguments)},
		{"stdin with @", "@-", strings.NewReader(arguments)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Reading the selected source must not normalize or coerce its values.
			got, err := ReadArguments(tc.input, tc.stdin)
			require.NoError(t, err)
			require.Equal(t, arguments, string(got))
		})
	}

	// A command may default to the empty object without reading stdin.
	got, err := ReadArguments("{}", nil)
	require.NoError(t, err)
	require.Equal(t, "{}", string(got))
}

// TestReadArgumentsInvalidJSON verifies that local validation accepts one
// JSON object only and replaces parser errors with a safe diagnostic.
func TestReadArgumentsInvalidJSON(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{"empty", ""},
		{"blank", " \n\t"},
		{"array", `[{"private-marker":1}]`},
		{"null", `null`},
		{"string", `"private-marker"`},
		{"number", `42`},
		{"boolean", `true`},
		{"malformed object", `{"private-marker":broken}`},
		{"trailing object", `{} {"private-marker":true}`},
		{"trailing garbage", `{}private-marker`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Reject non-object and malformed input without printing its contents.
			got, err := ReadArguments(tc.input, nil)
			require.EqualError(t, err, "invocation arguments must be a single JSON object")
			require.Nil(t, got)
		})
	}

	// Bad arguments are rejected consistently across file and stdin inputs.
	file := filepath.Join(t.TempDir(), "private-marker.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"private-marker":broken}`), 0600))
	got, err := ReadArguments("@"+file, nil)
	require.EqualError(t, err, "invocation arguments must be a single JSON object")
	require.Nil(t, got)
	got, err = ReadArguments("-", strings.NewReader(`{"private-marker":broken}`))
	require.EqualError(t, err, "invocation arguments must be a single JSON object")
	require.Nil(t, got)
}

// TestReadArgumentsReadErrors keeps read-failure details out of diagnostics.
func TestReadArgumentsReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		stdin io.Reader
		want  string
	}{
		{"empty path", "@", nil, "invocation argument file path is required"},
		{"missing file", "@" + filepath.Join(t.TempDir(), "private-marker.json"), nil, "cannot read invocation argument file"},
		{"missing stdin", "-", nil, "cannot read invocation arguments from stdin"},
		{"read failure", "@-", iotest.ErrReader(errors.New("private-marker")), "cannot read invocation arguments from stdin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Filesystem and reader errors may expose sensitive local information.
			got, err := ReadArguments(tc.input, tc.stdin)
			require.EqualError(t, err, tc.want)
			require.Nil(t, got)
			require.NotContains(t, err.Error(), "private-marker")
		})
	}
}
