package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// serveDiscoveryOutput provides one fake API response and counts requests so
// each test can separate CLI formatting from API behavior.
func serveDiscoveryOutput(t *testing.T, path string, value any) (func(string) string, *atomic.Int32) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1"+path, r.URL.Path)
		assert.Equal(t, "Bearer "+testBearer, r.Header.Get("Authorization"))
		_, err := w.Write(data)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	return discoveryEnv(server.URL), &calls
}

// TestDiscoveryOutputFormats exercises each discovery command with an output
// format that reads the published response shape.
func TestDiscoveryOutputFormats(t *testing.T) {
	connection := api.NewAgentConnectionSummary(api.ToolConnectionIdentity{ID: testConnectionID, Name: "calendar"}, false)
	connections := api.NewAgentConnectionList([]api.AgentConnectionSummary{connection}, "opaque+/=")
	compact := discoveryDescriptor(api.ToolSchemaDetailCompact)
	full := discoveryDescriptor(api.ToolSchemaDetailFull)
	full.InputSchema = common.RawJSON(`{"type":"object","properties":{"limit":{"type":"number","maximum":9007199254740993,"multipleOf":1.234567890123456789e-12}}}`)
	// Both file-based output formats accept local expressions.
	dir := t.TempDir()
	pathFile := filepath.Join(dir, "connection.jsonpath")
	require.NoError(t, os.WriteFile(pathFile, []byte(`{.items[0].id}`), 0600))
	templateFile := filepath.Join(dir, "tool.tmpl")
	require.NoError(t, os.WriteFile(templateFile, []byte(`{{.toolId}} {{.schema}}{{"\n"}}`), 0600))

	for _, test := range []struct {
		name  string
		args  []string
		path  string
		value any
		check func(*testing.T, string)
	}{
		{
			name: "connection page as YAML", args: []string{"connections", "list", "--output", "yaml"},
			path: "/agent/connections", value: connections,
			check: func(t *testing.T, stdout string) {
				t.Helper()
				require.False(t, json.Valid([]byte(stdout)))
				var got api.AgentConnectionList
				require.NoError(t, yaml.Unmarshal([]byte(stdout), &got))
				require.Equal(t, connections, got)
			},
		},
		{
			name: "connection JSONPath file", args: []string{"connections", "list", "-o", "jsonpath-file=" + pathFile},
			path: "/agent/connections", value: connections,
			check: func(t *testing.T, stdout string) {
				t.Helper()
				require.Equal(t, testConnectionID, stdout)
			},
		},
		{
			name: "search inline JSONPath", args: []string{"tools", "search", "calendar", "-o", `jsonpath={.items[0].name}{"\n"}`},
			path: "/agent/tools", value: api.NewToolDescriptorList([]api.ToolDescriptor{compact}, ""),
			check: func(t *testing.T, stdout string) {
				t.Helper()
				require.Equal(t, "calendar-list\n", stdout)
			},
		},
		{
			name: "describe Go-template file",
			args: []string{"tools", "describe", testToolID, "--output", "go-template-file", "--template", templateFile},
			path: "/agent/tools/" + testToolID, value: full,
			check: func(t *testing.T, stdout string) {
				t.Helper()
				require.Equal(t, testToolID+" full\n", stdout)
			},
		},
		{
			name: "describe YAML schema", args: []string{"tools", "describe", testToolID, "-o", "yaml"},
			path: "/agent/tools/" + testToolID, value: full,
			check: func(t *testing.T, stdout string) {
				t.Helper()
				// Round-trip the YAML to confirm schema values stay exact numeric scalars.
				var got api.ToolDescriptor
				require.NoError(t, yaml.Unmarshal([]byte(stdout), &got))
				require.Contains(t, string(got.InputSchema), `"maximum":9007199254740993`)
				require.Contains(t, string(got.InputSchema), `"multipleOf":1.234567890123456789e-12`)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Alternate output formats still make one ordinary authenticated GET.
			env, calls := serveDiscoveryOutput(t, test.path, test.value)
			var out, diagnostics bytes.Buffer
			require.Zero(t, run(t.Context(), test.args, env, &out, &diagnostics), diagnostics.String())
			require.Empty(t, diagnostics.String())
			require.EqualValues(t, 1, calls.Load())
			test.check(t, out.String())
		})
	}
}

// TestDiscoveryProjectionNumbers checks exact JSON output and native integer
// comparison through the discovery command's projection input.
func TestDiscoveryProjectionNumbers(t *testing.T) {
	const examples = `[{"limit":5,"signed":9007199254740993,"unsigned":18446744073709551615,"wide":18446744073709551616,"decimal":1.234567890123456789,"optional":null}]`
	full := discoveryDescriptor(api.ToolSchemaDetailFull)
	full.Revision = 9007199254740993
	full.Examples = common.RawJSON(examples)

	for _, test := range []struct{ name, format, want string }{
		{"exact JSONPath JSON values", "jsonpath-as-json={.examples[*]}", ""},
		{"JSONPath integer comparison", "jsonpath={.examples[?(@.limit==5)].decimal}", "1.234567890123456789"},
		{"Go-template integer comparison", `go-template={{if and (eq .revision (index .examples 0).signed) (gt (index .examples 0).unsigned .revision)}}{{printf "%d/%d" .revision (index .examples 0).unsigned}}{{end}}`, "9007199254740993/18446744073709551615"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env, calls := serveDiscoveryOutput(t, "/agent/tools/"+testToolID, full)
			var out, diagnostics bytes.Buffer
			args := []string{"tools", "describe", testToolID, "-o", test.format}
			require.Zero(t, run(t.Context(), args, env, &out, &diagnostics), diagnostics.String())
			require.Empty(t, diagnostics.String())
			require.EqualValues(t, 1, calls.Load())
			if test.want != "" {
				require.Equal(t, test.want, out.String())
				return
			}
			// UseNumber distinguishes JSON numbers from strings and avoids
			// rounding the expected and actual values during comparison.
			decoder := json.NewDecoder(&out)
			decoder.UseNumber()
			var got []map[string]any
			require.NoError(t, decoder.Decode(&got))
			require.Equal(t, []map[string]any{{
				"limit": json.Number("5"), "signed": json.Number("9007199254740993"), "unsigned": json.Number("18446744073709551615"),
				"wide": json.Number("18446744073709551616"), "decimal": json.Number("1.234567890123456789"), "optional": nil,
			}}, got)
		})
	}
}

// TestDiscoveryRejectsInvalidOutputBeforeCredentials verifies early local
// validation for invalid formats, expressions, or expression sources.
func TestDiscoveryRejectsInvalidOutputBeforeCredentials(t *testing.T) {
	missingFile := filepath.Join(t.TempDir(), "missing-template")
	for _, test := range []struct {
		name string
		args []string
	}{
		{"unsupported format", []string{"connections", "list", "-o", "name"}},
		{"empty format", []string{"connections", "list", "--output="}},
		{"malformed expression", []string{"tools", "search", "-o", "jsonpath={[}"}},
		{"competing expressions", []string{"tools", "describe", testToolID, "-o", "go-template={{.name}}", "--template", "{{.toolId}}"}},
		{"missing template file", []string{"tools", "describe", testToolID, "-o", "go-template-file", "--template", missingFile}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// No environment reads are needed to discover these local errors.
			var lookups int
			getenv := func(string) string {
				lookups++
				return ""
			}
			var out, diagnostics bytes.Buffer
			require.Equal(t, exitUsage, run(t.Context(), test.args, getenv, &out, &diagnostics))
			require.Zero(t, lookups)
			require.Empty(t, out.String())
			var got failure
			require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
			require.Equal(t, "local_error", got.Code)
		})
	}
}

// TestDiscoveryProjectionFailure verifies that a valid server descriptor is
// projected without unrelated fields, and strict render failures stay private.
func TestDiscoveryProjectionFailure(t *testing.T) {
	// The fake API sends a private field outside the supported Tool descriptor.
	data, err := json.Marshal(discoveryDescriptor(api.ToolSchemaDetailFull))
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &fields))
	fields["private"] = json.RawMessage(`"private-server-value"`)
	env, calls := serveDiscoveryOutput(t, "/agent/tools/"+testToolID, fields)
	args := []string{"tools", "describe", testToolID, "-o", `go-template=prefix:{{.private}}`}

	var out, diagnostics bytes.Buffer
	// Missing fields are allowed by default, including server-only fields.
	require.Zero(t, run(t.Context(), args, env, &out, &diagnostics), diagnostics.String())
	require.Equal(t, "prefix:<no value>", out.String())
	require.Empty(t, diagnostics.String())
	require.EqualValues(t, 1, calls.Load())

	// Strict missing-field handling discards the template's rendered prefix.
	out.Reset()
	strict := append(slices.Clone(args), "--allow-missing-template-keys=false")
	require.Equal(t, exitUsage, run(t.Context(), strict, env, &out, &diagnostics))
	require.Empty(t, out.String())
	require.EqualValues(t, 2, calls.Load())
	var got failure
	require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
	require.Equal(t, "local_error", got.Code)
	require.Equal(t, "cannot render discovery projection", got.Message)
}
