package input

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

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
			got, err := ReadArguments(t.Context(), tc.input, tc.stdin)
			require.NoError(t, err)
			require.Equal(t, arguments, string(got))
		})
	}

	// A command may default to the empty object without reading stdin.
	got, err := ReadArguments(context.Background(), "{}", nil)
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
			got, err := ReadArguments(t.Context(), tc.input, nil)
			require.EqualError(t, err, "invocation arguments must be a single JSON object")
			require.Nil(t, got)
		})
	}

	// Bad arguments are rejected consistently across file and stdin inputs.
	file := filepath.Join(t.TempDir(), "private-marker.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"private-marker":broken}`), 0600))
	got, err := ReadArguments(t.Context(), "@"+file, nil)
	require.EqualError(t, err, "invocation arguments must be a single JSON object")
	require.Nil(t, got)
	got, err = ReadArguments(t.Context(), "-", strings.NewReader(`{"private-marker":broken}`))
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
			got, err := ReadArguments(t.Context(), tc.input, tc.stdin)
			require.EqualError(t, err, tc.want)
			require.Nil(t, got)
			require.NotContains(t, err.Error(), "private-marker")
		})
	}
}

// TestReadArgumentsCanceledStream verifies that cancellation interrupts a wait
// for stdin even if the writer has sent arguments and has not closed the pipe.
func TestReadArgumentsCanceledStream(t *testing.T) {
	for _, source := range []string{"-", "@-"} {
		t.Run(source, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader, writer := io.Pipe()
			t.Cleanup(func() {
				_ = writer.Close()
				_ = reader.Close()
			})

			type readResult struct {
				data []byte
				err  error
			}
			done := make(chan readResult, 1)
			go func() {
				data, err := ReadArguments(ctx, source, reader)
				done <- readResult{data: data, err: err}
			}()

			// A completed pipe write establishes that argument reading has begun,
			// while the open writer keeps ReadAll waiting for the end of input.
			written := make(chan error, 1)
			go func() {
				_, err := io.WriteString(writer, `{"private-marker":true}`)
				written <- err
			}()
			select {
			case err := <-written:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("argument read did not start")
			}

			// Cancellation must discard arguments and return before stdin closes.
			cancel()
			select {
			case result := <-done:
				require.ErrorIs(t, result.err, context.Canceled)
				require.Nil(t, result.data)
				require.NotContains(t, result.err.Error(), "private-marker")
			case <-time.After(5 * time.Second):
				t.Fatal("canceled argument read did not return")
			}
		})
	}
}

// TestReadArgumentsAlreadyCanceled checks that a canceled external read stops
// immediately and inline JSON still follows synchronous validation.
func TestReadArgumentsAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, source := range []string{"-", "@-", "@" + filepath.Join(t.TempDir(), "private-marker.json")} {
		got, err := ReadArguments(ctx, source, iotest.ErrReader(errors.New("private-marker")))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, got)
	}

	// Inline arguments need no external read, so normal validation applies.
	got, err := ReadArguments(ctx, "{}", nil)
	require.NoError(t, err)
	require.Equal(t, "{}", string(got))
}
