package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testBearer       = "private-scoped-token"
	testConnectionID = "cxn_01example0000001"
	testToolID       = "tol_01example0000001"
)

// discoveryEnv configures a test command without changing process environment.
func discoveryEnv(serverURL string) func(string) string {
	values := map[string]string{"AUTHPROXY_URL": serverURL, "AUTHPROXY_TOKEN": testBearer}
	return func(key string) string { return values[key] }
}

// discoveryDescriptor supplies the essential descriptor fields at the chosen
// schema detail, including an exact integer that exceeds float precision.
func discoveryDescriptor(detail api.ToolSchemaDetail) api.ToolDescriptor {
	descriptor := api.NewToolDescriptor()
	descriptor.ToolID = testToolID
	descriptor.Revision = 7
	descriptor.Name = "calendar-list"
	descriptor.Description = "Find upcoming events."
	descriptor.Connection = api.ToolConnectionIdentity{ID: testConnectionID, Name: "calendar"}
	descriptor.Schema = detail
	descriptor.InputSchema = common.RawJSON(`{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}}}`)
	return *descriptor
}

// TestDiscoveryCommands runs every read-only command against the actual HTTP
// transport and checks the typed output, URL encoding, and request defaults.
func TestDiscoveryCommands(t *testing.T) {
	const cursor = "opaque+/= &value"
	const toolSetID = "tls_01example0000001"
	const selector = "apxy/cxn/-/id=" + testConnectionID + ",env in (prod, test)"
	connection := api.NewAgentConnectionSummary(api.ToolConnectionIdentity{ID: testConnectionID, Name: "calendar"}, false)
	compact := discoveryDescriptor(api.ToolSchemaDetailCompact)
	full := discoveryDescriptor(api.ToolSchemaDetailFull)
	full.Usage = "Select the relevant calendar."
	full.Examples = common.RawJSON(`[{"limit":9007199254740993,"calendar":null}]`)

	for _, test := range []struct {
		name   string
		args   []string
		path   string
		params url.Values
		result any
	}{
		{
			name: "connection page", args: []string{"connections", "list", "--continue", cursor},
			path: "/agent/connections", params: url.Values{"limit": {"5"}, "continue": {cursor}},
			result: api.NewAgentConnectionList([]api.AgentConnectionSummary{connection}, cursor),
		},
		{
			name: "tool search", args: []string{"tools", "search", "list calendar", "--limit", "2", "--continue", cursor,
				"--tool-set-id", toolSetID, "--label-selector", selector, "--include-unavailable", "--order-by", "updated_at desc"},
			path: "/agent/tools", params: url.Values{
				"query": {"list calendar"}, "limit": {"2"}, "schema": {"compact"}, "continue": {cursor},
				"toolSetId": {toolSetID}, "labelSelector": {selector}, "includeUnavailable": {"true"}, "orderBy": {"updated_at desc"},
			},
			result: api.NewToolDescriptorList([]api.ToolDescriptor{compact}, cursor),
		},
		{
			name: "tool describe", args: []string{"tools", "describe", testToolID},
			path: "/agent/tools/" + testToolID, params: url.Values{"schema": {"full"}}, result: full,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			// A host may mount AuthProxy below a path prefix. Requests must use
			// that prefix and send the bearer token only in the header.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/mounted/api/v1"+test.path, r.URL.Path)
				assert.Equal(t, test.params, r.URL.Query())
				assert.Equal(t, "Bearer "+testBearer, r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Accept"))
				assert.NoError(t, json.NewEncoder(w).Encode(test.result))
			}))
			defer server.Close()

			var out, diagnostics bytes.Buffer
			code := run(t.Context(), test.args, discoveryEnv(server.URL+"/mounted/"), &out, &diagnostics)
			require.Zero(t, code, diagnostics.String())
			require.Empty(t, diagnostics.String())
			require.EqualValues(t, 1, calls.Load())
			expected, err := json.MarshalIndent(test.result, "", "  ")
			require.NoError(t, err)
			require.Equal(t, string(expected)+"\n", out.String())
			require.NotContains(t, out.String(), testBearer)
		})
	}
}

// TestDiscoveryErrorOutput ensures API failures never print untrusted response
// bodies and that clients can distinguish HTTP status and local usage errors.
func TestDiscoveryErrorOutput(t *testing.T) {
	for _, test := range []struct {
		name, response, diagnostic string
		status                     int
	}{
		{"expired token", "expired " + testBearer, "authentication_failed", http.StatusUnauthorized},
		{"forbidden", "private diagnostic", "permission_denied", http.StatusForbidden},
		{"malformed success", `{"private":"` + testBearer + `"}`, "discovery_failed", http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = fmt.Fprint(w, test.response)
			}))
			defer server.Close()
			var out, diagnostics bytes.Buffer
			code := run(t.Context(), []string{"connections", "list"}, discoveryEnv(server.URL), &out, &diagnostics)
			require.Equal(t, exitAPI, code)
			require.Empty(t, out.String())
			require.NotContains(t, diagnostics.String(), test.response)
			require.NotContains(t, diagnostics.String(), testBearer)
			var got failure
			require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
			require.Equal(t, test.diagnostic, got.Code)
			if test.status != http.StatusOK {
				require.Equal(t, test.status, got.HTTPStatus)
			}
		})
	}

	// Local help and validation do not need credentials or make API requests.
	var out, diagnostics bytes.Buffer
	noEnv := func(string) string { return "" }
	require.Zero(t, run(t.Context(), []string{"tools", "search", "--help"}, noEnv, &out, &diagnostics))
	require.Contains(t, out.String(), "--label-selector")
	require.Empty(t, diagnostics.String())
	for _, args := range [][]string{
		{"tools", "describe", "../tools"},
		{"tools", "describe", "tol_123/../tools"},
		{"connections", "list", "--limit", "101"},
		{"tools", "search", "--schema="},
		{"tools", "search", "--order-by", "relevance"},
	} {
		out.Reset()
		diagnostics.Reset()
		require.Equal(t, exitUsage, run(t.Context(), args, noEnv, &out, &diagnostics))
		require.Empty(t, out.String())
		var got failure
		require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
		require.Equal(t, "local_error", got.Code)
		require.NotContains(t, got.Message, "AUTHPROXY_URL")
	}
}

// TestDiscoveryRejectsMismatchedResponse checks that a response cannot override
// the command's requested page size or schema detail.
func TestDiscoveryRejectsMismatchedResponse(t *testing.T) {
	connection := api.NewAgentConnectionSummary(api.ToolConnectionIdentity{ID: testConnectionID, Name: "calendar"}, false)
	for _, test := range []struct {
		name   string
		args   []string
		result any
	}{
		{"oversized page", []string{"connections", "list", "--limit", "1"},
			api.NewAgentConnectionList([]api.AgentConnectionSummary{connection, connection}, "")},
		{"expanded search schemas", []string{"tools", "search"},
			api.NewToolDescriptorList([]api.ToolDescriptor{discoveryDescriptor(api.ToolSchemaDetailFull)}, "")},
		{"expanded describe schema", []string{"tools", "describe", testToolID, "--schema", "none"},
			discoveryDescriptor(api.ToolSchemaDetailFull)},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The server returns a correctly shaped, but mismatched, result.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				assert.NoError(t, json.NewEncoder(w).Encode(test.result))
			}))
			defer server.Close()
			var out, diagnostics bytes.Buffer
			require.Equal(t, exitAPI, run(t.Context(), test.args, discoveryEnv(server.URL), &out, &diagnostics))
			require.Empty(t, out.String())
			require.Contains(t, diagnostics.String(), "invalid discovery response")
		})
	}
}

// shortWriter simulates a caller that cannot accept a complete output document.
type shortWriter struct{}

// Write reports a short write without consuming the supplied document.
func (shortWriter) Write([]byte) (int, error) { return 0, nil }

// TestDiscoveryCancellationAndOutputFailure verifies request cancellation and
// confirms a failed output write never triggers another API request.
func TestDiscoveryCancellationAndOutputFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		assert.NoError(t, json.NewEncoder(w).Encode(api.NewAgentConnectionList(nil, "")))
	}))
	defer server.Close()
	args := []string{"connections", "list"}
	env := discoveryEnv(server.URL)
	var diagnostics bytes.Buffer

	// A canceled command stops before any output or successful exchange.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, exitAPI, run(ctx, args, env, io.Discard, &diagnostics))
	require.Contains(t, diagnostics.String(), context.Canceled.Error())
	require.Zero(t, calls.Load())

	// A transient writer failure is a local error even after a successful GET.
	diagnostics.Reset()
	require.Equal(t, exitUsage, run(t.Context(), args, env, shortWriter{}, &diagnostics))
	require.Contains(t, strings.TrimSpace(diagnostics.String()), io.ErrShortWrite.Error())
	require.EqualValues(t, 1, calls.Load())
}
