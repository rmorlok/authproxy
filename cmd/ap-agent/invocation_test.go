package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// agentInvokeResult supplies a rich result with exact numbers and ordered
// content blocks, including both text and binary payloads.
func agentInvokeResult() api.ToolResult {
	return api.ToolResult{
		ToolID:            testToolID,
		Revision:          7,
		InvocationID:      apid.New(apid.PrefixToolInvocation).String(),
		StructuredContent: common.RawJSON(`{"count":9007199254740993,"decimal":1.234567890123456789,"optional":null}`),
		Content: []api.ToolContentBlock{
			{Type: api.ToolContentTypeText, Text: util.ToPtr("private-event-text")},
			{Type: api.ToolContentTypeImage, Data: util.ToPtr("aGk="), MIMEType: "image/png"},
			{Type: api.ToolContentTypeText, Text: util.ToPtr("private-second-text")},
		},
		Metadata: api.ToolResultMetadata{ConnectionID: testConnectionID},
		Provider: common.RawJSON(`{"marker":"private-upstream-marker"}`),
	}
}

// serveAgentInvocation verifies the wire request uses one authenticated POST
// directly to the Tool ID. Each test supplies the action outcome and records
// whether a failure caused another request.
func serveAgentInvocation(t *testing.T, handler func(http.ResponseWriter, *http.Request, api.ToolInvokeRequest)) (func(string) string, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/mounted/api/v1/tools/"+testToolID+"/_invoke", r.URL.Path)
		assert.Empty(t, r.URL.RawQuery)
		assert.Equal(t, "Bearer "+testBearer, r.Header.Get("Authorization"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		var request api.ToolInvokeRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		assert.NoError(t, decoder.Decode(&request))
		assert.NoError(t, request.ValidateRequest(api.ToolInvokeActionKind))
		assert.Equal(t, tools.NewToolReference(apid.ID(testToolID)), request.Metadata.Target)
		handler(w, r, request)
	}))
	t.Cleanup(server.Close)
	return discoveryEnv(server.URL + "/mounted/"), &calls
}

// checkInvocationFailure checks the machine-readable diagnostic and verifies
// that invocation failures always say whether execution may have occurred.
func checkInvocationFailure(t *testing.T, diagnostics *bytes.Buffer, code string, mayHaveExecuted bool) failure {
	t.Helper()
	var got failure
	require.NoError(t, json.Unmarshal(diagnostics.Bytes(), &got))
	require.Equal(t, code, got.Code)
	require.NotNil(t, got.MayHaveExecuted)
	require.Equal(t, mayHaveExecuted, *got.MayHaveExecuted)
	require.NotEmpty(t, got.Message)
	require.NotContains(t, diagnostics.String(), testBearer)
	return got
}

// TestAgentInvocationInputsAndOutputs verifies input and output through the
// command boundary, including exact numerical spellings and the result root.
func TestAgentInvocationInputsAndOutputs(t *testing.T) {
	const arguments = `{"number":9007199254740993,"decimal":1.234567890123456789,"optional":null}`
	path := filepath.Join(t.TempDir(), "arguments.json")
	require.NoError(t, os.WriteFile(path, []byte(arguments), 0o600))
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte(testBearer+"\n"), 0o600))
	result := agentInvokeResult()

	for _, test := range []struct {
		name, input, stdin, format, projection string
		expectedRevision                       bool
	}{
		{name: "default arguments and JSON"},
		{name: "inline arguments and YAML", input: arguments, format: "yaml", expectedRevision: true},
		{name: "file and JSONPath", input: "@" + path, format: "jsonpath={.structuredContent.decimal}", projection: "1.234567890123456789"},
		{name: "stdin and Go template", input: "-", stdin: arguments, format: "go-template={{.structuredContent.count}}", projection: "9007199254740993"},
		{name: "at-stdin and JSON projection", input: "@-", stdin: arguments, format: "jsonpath-as-json={.structuredContent.count}", projection: "9007199254740993"},
	} {
		t.Run(test.name, func(t *testing.T) {
			env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
				want := arguments
				if test.input == "" {
					want = `{}`
				}
				// Compare raw arguments so a float-based JSON decoder cannot hide
				// corruption of the exact numbers on the wire.
				assert.Equal(t, want, string(request.Spec.Arguments))
				if test.expectedRevision {
					assert.Equal(t, util.ToPtr(uint64(7)), request.Spec.ExpectedRevision)
				} else {
					assert.Nil(t, request.Spec.ExpectedRevision)
				}
				assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
			})

			args := []string{"tools", "invoke", testToolID}
			if test.input != "" {
				args = append(args, "--input", test.input)
			}
			if test.expectedRevision {
				args = append(args, "--expected-revision", "7")
			}
			if test.format != "" {
				args = append(args, "-o", test.format)
			}
			if test.input == "@"+path {
				// The mounted token file takes precedence over an environment
				// token. The server's header check confirms which was used.
				baseEnv := env
				env = func(key string) string {
					switch key {
					case "AUTHPROXY_TOKEN_FILE":
						return tokenPath
					case "AUTHPROXY_TOKEN":
						return "unused-environment-token"
					default:
						return baseEnv(key)
					}
				}
				args = append(args, "--request-timeout=0")
			}
			var out, diagnostics bytes.Buffer
			require.Zero(t, runWithInput(t.Context(), args, env, strings.NewReader(test.stdin), &out, &diagnostics), diagnostics.String())
			require.Empty(t, diagnostics.String())
			require.EqualValues(t, 1, calls.Load())

			// The root is the unwrapped ToolResult, and the full format retains
			// the structured content, provider metadata, and rich content order.
			if test.projection != "" {
				if strings.HasPrefix(test.format, "jsonpath-as-json") {
					var values []json.Number
					require.NoError(t, json.Unmarshal(out.Bytes(), &values))
					require.Equal(t, []json.Number{json.Number(test.projection)}, values)
				} else {
					require.Equal(t, test.projection, out.String())
				}
				return
			}
			require.Contains(t, out.String(), "9007199254740993")
			require.Contains(t, out.String(), "1.234567890123456789")
			if test.format == "yaml" {
				var got api.ToolResult
				require.NoError(t, yaml.Unmarshal(out.Bytes(), &got))
				require.Equal(t, result, got)
			} else {
				want, err := json.MarshalIndent(result, "", "  ")
				require.NoError(t, err)
				require.Equal(t, string(want)+"\n", out.String())
			}
		})
	}
}

// TestAgentInvocationPreflight rejects local errors before credentials or a
// network exchange can be used to execute a Tool.
func TestAgentInvocationPreflight(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
	}{
		{"missing ID", nil},
		{"non-Tool ID", []string{testConnectionID}},
		{"path separators", []string{"tol_123/../tools"}},
		{"invalid JSON", []string{testToolID, "--input", `{"private-argument":`}},
		{"non-object", []string{testToolID, "--input", "null"}},
		{"trailing JSON", []string{testToolID, "--input", "{} {}"}},
		{"missing input file", []string{testToolID, "--input", "@" + filepath.Join(t.TempDir(), "missing.json")}},
		{"zero revision", []string{testToolID, "--expected-revision=0"}},
		{"negative revision", []string{testToolID, "--expected-revision=-1"}},
		{"negative timeout", []string{testToolID, "--request-timeout=-1s"}},
		{"bad output format", []string{testToolID, "-o", "name"}},
		{"bad output syntax", []string{testToolID, "-o", "jsonpath={[}"}},
		{"empty result file", []string{testToolID, "--result-file="}},
		{"overwrite without file", []string{testToolID, "--overwrite"}},
		{"result file and YAML", []string{testToolID, "--result-file", filepath.Join(t.TempDir(), "result.json"), "-o", "yaml"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var lookups int
			getenv := func(string) string {
				lookups++
				return ""
			}
			args := append([]string{"tools", "invoke"}, test.args...)
			var out, diagnostics bytes.Buffer
			require.Equal(t, exitUsage, runWithInput(t.Context(), args, getenv, strings.NewReader(""), &out, &diagnostics))
			require.Zero(t, lookups)
			require.Empty(t, out.String())
			checkInvocationFailure(t, &diagnostics, "local_error", false)
			require.NotContains(t, diagnostics.String(), "private-argument")
		})
	}

	// Help is command-local and works without host credentials.
	var out, diagnostics bytes.Buffer
	require.Zero(t, run(t.Context(), []string{"tools", "invoke", "--help"}, func(string) string { return "" }, &out, &diagnostics))
	require.Contains(t, out.String(), "--result-file")
	require.Contains(t, out.String(), "--expected-revision")
	require.Empty(t, diagnostics.String())
}

// TestAgentInvocationAPIErrors ensures status refusals and invalid responses
// preserve the execution uncertainty contract without printing private bodies.
func TestAgentInvocationAPIErrors(t *testing.T) {
	for _, test := range []struct {
		name, code, body string
		status           int
		mayHaveExecuted  bool
	}{
		{"expired token", "authentication_failed", "expired " + testBearer, http.StatusUnauthorized, false},
		{"forbidden", "permission_denied", "private-diagnostic", http.StatusForbidden, false},
		{"missing or denied Tool", "tool_not_found", "private-diagnostic", http.StatusNotFound, false},
		{"revision conflict", "TOOL_REVISION_CHANGED", "private-diagnostic", http.StatusConflict, false},
		{"bad request", "invalid_request", "private-diagnostic", http.StatusBadRequest, false},
		{"oversized request", "request_too_large", "private-diagnostic", http.StatusRequestEntityTooLarge, false},
		{"server error", "invocation_failed", "private-diagnostic", http.StatusInternalServerError, true},
		{"malformed result", "invocation_failed", `{"private":"private-diagnostic"}`, http.StatusOK, true},
		{"mismatched revision", "invocation_failed", "", http.StatusOK, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
				assert.Equal(t, util.ToPtr(uint64(7)), request.Spec.ExpectedRevision)
				w.WriteHeader(test.status)
				if test.body == "" {
					result := agentInvokeResult()
					result.Revision++
					assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
					return
				}
				_, _ = fmt.Fprint(w, test.body)
			})
			var out, diagnostics bytes.Buffer
			args := []string{"tools", "invoke", testToolID, "--expected-revision=7"}
			require.Equal(t, exitAPI, runWithInput(t.Context(), args, env, strings.NewReader(""), &out, &diagnostics))
			require.Empty(t, out.String())
			got := checkInvocationFailure(t, &diagnostics, test.code, test.mayHaveExecuted)
			if test.status != http.StatusOK {
				require.Equal(t, test.status, got.HTTPStatus)
			}
			require.NotContains(t, diagnostics.String(), "private-diagnostic")
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// TestAgentInvocationToolErrors verifies formed Tool errors preserve rich output
// and return a distinct exit code with the server's public failure information.
func TestAgentInvocationToolErrors(t *testing.T) {
	for _, state := range []api.ToolExecutionState{
		api.ToolExecutionStateNotStarted, api.ToolExecutionStateMayHaveExecuted, api.ToolExecutionStateCompleted,
	} {
		t.Run(string(state), func(t *testing.T) {
			result := agentInvokeResult()
			result.IsError = true
			result.Error = &api.ToolResultError{
				Code: "SERVICE_ERROR", Message: "Provider rejected the request", ExecutionState: state,
				Details: common.RawJSON(`{"id":9007199254740993}`),
			}
			env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
				assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
			})
			var out, diagnostics bytes.Buffer
			require.Equal(t, exitTool, runWithInput(t.Context(), []string{"tools", "invoke", testToolID}, env, strings.NewReader(""), &out, &diagnostics))
			want, err := json.MarshalIndent(result, "", "  ")
			require.NoError(t, err)
			require.Equal(t, string(want)+"\n", out.String())
			got := checkInvocationFailure(t, &diagnostics, result.Error.Code, state != api.ToolExecutionStateNotStarted)
			require.Equal(t, result.Error.Message, got.Message)
			require.Equal(t, state, got.ExecutionState)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

// TestAgentInvocationCancellationAndOutputFailure covers failures after the
// request has been sent. Neither cancellation nor output failure can replay it.
func TestAgentInvocationCancellationAndOutputFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	env, calls := serveAgentInvocation(t, func(_ http.ResponseWriter, r *http.Request, _ api.ToolInvokeRequest) {
		cancel()
		<-r.Context().Done()
	})
	args := []string{"tools", "invoke", testToolID}
	var out, diagnostics bytes.Buffer
	require.Equal(t, exitAPI, runWithInput(ctx, args, env, strings.NewReader(""), &out, &diagnostics))
	require.Empty(t, out.String())
	checkInvocationFailure(t, &diagnostics, "invocation_failed", true)
	require.EqualValues(t, 1, calls.Load())

	// A canceled context before submission has no possible execution.
	diagnostics.Reset()
	require.Equal(t, exitAPI, runWithInput(ctx, args, env, strings.NewReader(""), &out, &diagnostics))
	checkInvocationFailure(t, &diagnostics, "invocation_failed", false)
	require.EqualValues(t, 1, calls.Load())

	result := agentInvokeResult()
	env, calls = serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
		assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
	})
	// A valid expression can fail during rendering. No partial prefix or
	// response payload is exposed in the diagnostic.
	diagnostics.Reset()
	projectionArgs := append([]string{}, args...)
	projectionArgs = append(projectionArgs, "-o", "go-template=prefix{{.missing}}", "--allow-missing-template-keys=false")
	require.Equal(t, exitUsage, runWithInput(t.Context(), projectionArgs, env, strings.NewReader(""), &out, &diagnostics))
	require.Empty(t, out.String())
	checkInvocationFailure(t, &diagnostics, "output_failed", true)
	require.NotContains(t, diagnostics.String(), "private-event-text")
	require.EqualValues(t, 1, calls.Load())

	// A short stdout write must also yield an honest failure without retrying.
	diagnostics.Reset()
	require.Equal(t, exitUsage, runWithInput(t.Context(), args, env, strings.NewReader(""), shortWriter{}, &diagnostics))
	checkInvocationFailure(t, &diagnostics, "output_failed", true)
	require.EqualValues(t, 2, calls.Load())
}

// TestAgentInvocationResultFile verifies the file is reserved before invocation
// and stdout carries only the compact manifest, even for formed Tool errors.
func TestAgentInvocationResultFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	result := agentInvokeResult()
	var previous []byte
	var mu sync.Mutex
	env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
		mu.Lock()
		defer mu.Unlock()
		info, err := os.Stat(path)
		if assert.NoError(t, err) {
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			// A new file is reserved empty, and an overwrite leaves the old
			// file intact until the replacement result has been received.
			stored, err := os.ReadFile(path)
			assert.NoError(t, err)
			assert.True(t, bytes.Equal(previous, stored))
		}
		assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
	})
	args := []string{"tools", "invoke", testToolID, "--result-file", path}
	var out, diagnostics bytes.Buffer
	require.Zero(t, runWithInput(t.Context(), args, env, strings.NewReader(""), &out, &diagnostics), diagnostics.String())
	require.Empty(t, diagnostics.String())
	require.EqualValues(t, 1, calls.Load())
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	want, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(stored))
	require.Contains(t, string(stored), "9007199254740993")
	var manifest map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &manifest))
	require.Equal(t, map[string]any{
		"path": path, "bytes": float64(len(stored)), "toolId": testToolID, "revision": float64(7),
		"invocationId": result.InvocationID, "isError": false, "contentTypes": []any{"text", "image"},
	}, manifest)
	require.NotContains(t, out.String(), "private-event-text")
	require.NotContains(t, out.String(), "aGk=")

	// An existing destination is refused immediately unless overwrite is
	// explicitly requested. A formed Tool error still writes the full result.
	out.Reset()
	diagnostics.Reset()
	require.Equal(t, exitUsage, runWithInput(t.Context(), args, env, strings.NewReader(""), &out, &diagnostics))
	checkInvocationFailure(t, &diagnostics, "local_error", false)
	require.Empty(t, out.String())
	require.EqualValues(t, 1, calls.Load())
	mu.Lock()
	previous = stored
	result.IsError = true
	result.Error = &api.ToolResultError{Code: "SERVICE_ERROR", Message: "Provider rejected", ExecutionState: api.ToolExecutionStateMayHaveExecuted}
	mu.Unlock()
	out.Reset()
	diagnostics.Reset()
	require.Equal(t, exitTool, runWithInput(t.Context(), append(args, "--overwrite"), env, strings.NewReader(""), &out, &diagnostics))
	checkInvocationFailure(t, &diagnostics, result.Error.Code, true)
	require.EqualValues(t, 2, calls.Load())
	stored, err = os.ReadFile(path)
	require.NoError(t, err)
	want, err = json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(stored))
	require.NoError(t, json.Unmarshal(out.Bytes(), &manifest))
	require.Equal(t, true, manifest["isError"])
	require.NotContains(t, out.String(), result.Error.Message)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestAgentInvocationResultFileSurvivesOutputFailure checks that a successfully
// saved result remains available when the manifest cannot be written to stdout.
func TestAgentInvocationResultFileSurvivesOutputFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	result := agentInvokeResult()
	env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
		assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
	})
	var diagnostics bytes.Buffer
	args := []string{"tools", "invoke", testToolID, "--result-file", path}
	require.Equal(t, exitUsage, runWithInput(t.Context(), args, env, strings.NewReader(""), shortWriter{}, &diagnostics))
	checkInvocationFailure(t, &diagnostics, "output_failed", true)
	require.EqualValues(t, 1, calls.Load())
	stored, err := os.ReadFile(path)
	require.NoError(t, err)
	want, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(stored))
}

// TestAgentInvocationResultFileLateFailure checks that a destination changed
// during the API call cannot be overwritten while publishing the result. The
// resulting output failure is explicit, and the command never retries.
func TestAgentInvocationResultFileLateFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	result := agentInvokeResult()
	env, calls := serveAgentInvocation(t, func(w http.ResponseWriter, _ *http.Request, request api.ToolInvokeRequest) {
		// Replace the reserved path after the request starts, before its response.
		assert.NoError(t, os.Remove(path))
		assert.NoError(t, os.Mkdir(path, 0o700))
		assert.NoError(t, json.NewEncoder(w).Encode(api.NewToolInvokeResponse(request.Metadata.Target, result)))
	})
	var out, diagnostics bytes.Buffer
	args := []string{"tools", "invoke", testToolID, "--result-file", path}
	require.Equal(t, exitUsage, runWithInput(t.Context(), args, env, strings.NewReader(""), &out, &diagnostics))
	got := checkInvocationFailure(t, &diagnostics, "output_failed", true)
	require.Equal(t, api.ToolExecutionStateCompleted, got.ExecutionState)
	require.Empty(t, out.String())
	require.EqualValues(t, 1, calls.Load())
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}
