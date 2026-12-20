package output

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProjectionFormats exercises the supported expression languages and their
// file-based variants on JSON-shaped data.
func TestProjectionFormats(t *testing.T) {
	value := []any{map[string]any{"kind": "Actor"}}
	for _, test := range []struct{ format, expression, want string }{
		{"go-template", `{{range .}}{{.kind}}{{"\n"}}{{end}}`, "Actor\n"},
		{"jsonpath", `{range [*]}{.kind}{"\n"}{end}`, "Actor\n"},
		{"jsonpath-as-json", `{[*].kind}`, "[\n    \"Actor\"\n]\n"},
	} {
		t.Run(test.format, func(t *testing.T) {
			// Parse an inline expression and render the selected values.
			project, err := NewProjection("test", test.format, test.expression, true)
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, project(&out, value))
			require.Equal(t, test.want, out.String())
		})
		if test.format != "jsonpath-as-json" {
			t.Run(test.format+"-file", func(t *testing.T) {
				// File variants parse the same expression before rendering.
				file := filepath.Join(t.TempDir(), "template")
				require.NoError(t, os.WriteFile(file, []byte(test.expression), 0600))
				project, err := NewProjection("test", test.format+"-file", file, true)
				require.NoError(t, err)
				var out bytes.Buffer
				require.NoError(t, project(&out, value))
				require.Equal(t, test.want, out.String())
			})
		}
	}
}

// TestProjectionConfiguration distinguishes plain output owned by the caller
// from malformed projection options that must fail before use.
func TestProjectionConfiguration(t *testing.T) {
	// Plain formats leave encoding and formatting to the caller.
	for _, format := range []string{"", "name", "json", "yaml"} {
		project, err := NewProjection("test", format, "", true)
		require.NoError(t, err)
		require.Nil(t, project)
	}

	// Invalid formats, invalid expressions, and ambiguous options fail at parse time.
	for _, test := range []struct{ format, expression string }{
		{"go-template={{", ""},
		{"jsonpath={[}", ""},
		{"unknown", ""},
		{"jsonpath", ""},
		{"jsonpath={.kind}", "{.kind}"},
		{"json", "{.kind}"},
	} {
		project, err := NewProjection("test", test.format, test.expression, true)
		require.Error(t, err, test.format)
		require.Nil(t, project)
	}
}

// TestProjectionBuffersRenderFailures ensures that a strict missing-key error
// discards a successful prefix. Permissive mode keeps its existing output.
func TestProjectionBuffersRenderFailures(t *testing.T) {
	for _, test := range []struct{ format, permissive string }{
		{"go-template=prefix{{.missing}}", "prefix<no value>"},
		{"jsonpath=prefix{.missing}", "prefix"},
	} {
		t.Run(test.format, func(t *testing.T) {
			// The expression parses, but execution with no matching field fails.
			project, err := NewProjection("test", test.format, "", false)
			require.NoError(t, err)
			var out bytes.Buffer
			require.Error(t, project(&out, map[string]any{}))
			require.Empty(t, out.String())

			// The same data is valid when missing keys are permitted.
			project, err = NewProjection("test", test.format, "", true)
			require.NoError(t, err)
			require.NoError(t, project(&out, map[string]any{}))
			require.Equal(t, test.permissive, out.String())
		})
	}
}

// TestProjectionPreservesJSONNumbers checks that projection leaves exact
// numbers and nulls in already-normalized JSON input intact.
func TestProjectionPreservesJSONNumbers(t *testing.T) {
	// Select the values as JSON to verify the large number remains numeric.
	project, err := NewProjection("test", "jsonpath-as-json={.values[*]}", "", false)
	require.NoError(t, err)
	value := map[string]any{"values": []any{json.Number("9007199254740993"), nil}}
	var out bytes.Buffer
	require.NoError(t, project(&out, value))
	require.Equal(t, "[\n    9007199254740993,\n    null\n]\n", out.String())
}
