package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/cli/apply"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// invocationResultFixture returns a rich result with JSON values that cannot be
// round-tripped through float64 without losing precision.
func invocationResultFixture(toolID apid.ID) schemaapi.ToolResult {
	return schemaapi.ToolResult{
		ToolID:            toolID.String(),
		Revision:          7,
		InvocationID:      apid.New(apid.PrefixToolInvocation).String(),
		StructuredContent: common.RawJSON(`{"count":9007199254740993,"decimal":0.1234567890123456789,"id":"item-42","missing":null}`),
		Content: []schemaapi.ToolContentBlock{
			{Type: schemaapi.ToolContentTypeText, Text: util.ToPtr("Saved")},
			{Type: schemaapi.ToolContentTypeImage, MIMEType: "image/png", Data: util.ToPtr("aGk=")},
		},
		Metadata: schemaapi.ToolResultMetadata{ConnectionID: apid.New(apid.PrefixConnection).String()},
		Provider: common.RawJSON(`{"requestId":"upstream-42"}`),
	}
}

// readInvocationRequest asserts that the CLI sent a single typed action for
// the requested Tool. The server helper verifies the authorization header.
func readInvocationRequest(t *testing.T, r *http.Request, toolID apid.ID) schemaapi.ToolInvokeRequest {
	t.Helper()
	assert.Equal(t, http.MethodPost, r.Method)
	assert.Equal(t, "/api/v1/tools/"+toolID.String()+"/_invoke", r.URL.Path)
	assert.Empty(t, r.URL.Query())
	assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
	var request schemaapi.ToolInvokeRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	assert.NoError(t, decoder.Decode(&request))
	assert.NoError(t, request.ValidateRequest(schemaapi.ToolInvokeActionKind))
	assert.Equal(t, tools.NewToolReference(toolID), request.Metadata.Target)
	return request
}

// TestInvokeToolInputAndOutput covers all input sources, expectedRevision, and
// projection against the unwrapped result of a signed invocation.
func TestInvokeToolInputAndOutput(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	result := invocationResultFixture(id)
	response := schemaapi.NewToolInvokeResponse(tools.NewToolReference(id), result)
	const arguments = `{"number":9007199254740993,"decimal":0.1234567890123456789,"nested":{"null":null}}`
	path := filepath.Join(t.TempDir(), "arguments.json")
	require.NoError(t, os.WriteFile(path, []byte(arguments), 0600))

	for _, tc := range []struct {
		name     string
		input    string
		stdin    string
		format   string
		revision *uint64
		want     string
	}{
		{name: "default arguments and JSON"},
		{name: "inline arguments and YAML", input: arguments, format: "yaml", revision: util.ToPtr(uint64(7))},
		{name: "input file and JSONPath", input: "@" + path, format: "jsonpath={.structuredContent.id}", want: "item-42"},
		{name: "stdin and Go template", input: "-", stdin: arguments, format: "go-template={{(index .content 0).text}}", want: "Saved"},
		{name: "at stdin and JSONPath JSON", input: "@-", stdin: arguments, format: "jsonpath-as-json={.structuredContent.count}", want: "9007199254740993"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				request := readInvocationRequest(t, r, id)
				wantArgs := arguments
				if tc.input == "" {
					wantArgs = `{}`
				}
				// Comparing raw compact JSON verifies number spellings as well as
				// types. Float-based JSON equality would miss precision loss.
				assert.Equal(t, wantArgs, string(request.Spec.Arguments))
				assert.Equal(t, tc.revision, request.Spec.ExpectedRevision)
				assert.NoError(t, json.NewEncoder(w).Encode(response))
			})

			cmd := cmdInvoke()
			cmd.SetIn(strings.NewReader(tc.stdin))
			args := []string{id.String()}
			if tc.input != "" {
				args = append(args, "--input", tc.input)
			}
			if tc.revision != nil {
				args = append(args, "--expected-revision=7")
			}
			if tc.format != "" {
				args = append(args, "-o", tc.format)
			}
			out, err := runToolRead(t, cmd, endpoint, args...)
			require.NoError(t, err)
			require.EqualValues(t, 1, requests.Load())

			// Full structured output includes all rich result fields without the
			// action wrapper. Projection uses that same result as its root.
			if tc.want != "" {
				if strings.HasPrefix(tc.format, "jsonpath-as-json") {
					require.Contains(t, out, tc.want)
				} else {
					require.Equal(t, tc.want, strings.TrimSpace(out))
				}
				return
			}
			var decoded schemaapi.ToolResult
			if tc.format == "yaml" {
				require.NoError(t, yaml.Unmarshal([]byte(out), &decoded))
			} else {
				require.NoError(t, json.Unmarshal([]byte(out), &decoded))
				var compact bytes.Buffer
				require.NoError(t, json.Compact(&compact, decoded.StructuredContent))
				decoded.StructuredContent = common.RawJSON(bytes.Clone(compact.Bytes()))
				compact.Reset()
				require.NoError(t, json.Compact(&compact, decoded.Provider))
				decoded.Provider = common.RawJSON(bytes.Clone(compact.Bytes()))
			}
			require.Contains(t, out, "9007199254740993")
			require.Contains(t, out, "0.1234567890123456789")
			require.Equal(t, result, decoded)
			require.NotContains(t, out, `"status"`)
		})
	}
}

// TestInvokeToolPreflight verifies that local usage, input, and expression
// errors leave the server untouched.
func TestInvokeToolPreflight(t *testing.T) {
	id := apid.New(apid.PrefixTool).String()
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing id", nil},
		{"name instead of id", []string{"inventory"}},
		{"wrong resource kind", []string{apid.New(apid.PrefixConnection).String()}},
		{"empty input", []string{id, "--input="}},
		{"malformed arguments", []string{id, `--input={"private-argument":`}},
		{"array arguments", []string{id, "--input=[]"}},
		{"trailing value", []string{id, "--input={} {}"}},
		{"missing input file", []string{id, "--input=@" + filepath.Join(t.TempDir(), "missing.json")}},
		{"explicit zero revision", []string{id, "--expected-revision=0"}},
		{"negative revision", []string{id, "--expected-revision=-1"}},
		{"negative timeout", []string{id, "--request-timeout=-1s"}},
		{"unsupported format", []string{id, "-o", "name"}},
		{"invalid template", []string{id, "-o", "go-template={{"}},
		{"invalid JSONPath", []string{id, "-o", "jsonpath={[}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runToolRead(t, cmdInvoke(), endpoint, tc.args...)
			require.Error(t, err)
			require.Empty(t, out)
			require.NotContains(t, err.Error(), "private-argument")
		})
	}
}

// TestInvokeToolReportsToolError verifies that an HTTP 200 carrying a Tool
// error exposes its rich result and fails the CLI command without replay.
func TestInvokeToolReportsToolError(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	result := invocationResultFixture(id)
	result.IsError = true
	result.Error = &schemaapi.ToolResultError{
		Code:           "CUSTOMER_REJECTED",
		Message:        "Customer cannot be changed.",
		Details:        common.RawJSON(`{"reason":"locked"}`),
		ExecutionState: schemaapi.ToolExecutionStateMayHaveExecuted,
	}
	var requests atomic.Int32
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		readInvocationRequest(t, r, id)
		assert.NoError(t, json.NewEncoder(w).Encode(schemaapi.NewToolInvokeResponse(tools.NewToolReference(id), result)))
	})

	out, err := runToolRead(t, cmdInvoke(), endpoint, id.String())
	require.ErrorContains(t, err, "CUSTOMER_REJECTED")
	require.ErrorContains(t, err, "mayHaveExecuted")
	require.EqualValues(t, 1, requests.Load())
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(encoded), out)
}

// TestInvokeToolDoesNotReplay checks how the command reports failures before
// admission and failures that leave the execution outcome uncertain.
func TestInvokeToolDoesNotReplay(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	for _, tc := range []struct {
		name   string
		status int
		change func(*schemaapi.ToolInvokeResponse)
	}{
		{name: "denied or missing", status: http.StatusNotFound},
		{name: "revision conflict", status: http.StatusConflict},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "mismatched response id", status: http.StatusOK, change: func(response *schemaapi.ToolInvokeResponse) {
			otherID := apid.New(apid.PrefixTool)
			response.Metadata.Target = tools.NewToolReference(otherID)
			response.Status.Result.ToolID = otherID.String()
		}},
		{name: "mismatched response revision", status: http.StatusOK, change: func(response *schemaapi.ToolInvokeResponse) {
			response.Status.Result.Revision++
		}},
		{name: "malformed response result", status: http.StatusOK, change: func(response *schemaapi.ToolInvokeResponse) {
			response.Status.Result.Content = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				request := readInvocationRequest(t, r, id)
				assert.Equal(t, util.ToPtr(uint64(7)), request.Spec.ExpectedRevision)
				w.WriteHeader(tc.status)
				if tc.change == nil {
					_, _ = w.Write([]byte(`{"error":"private-upstream-detail"}`))
					return
				}
				response := schemaapi.NewToolInvokeResponse(tools.NewToolReference(id), invocationResultFixture(id))
				tc.change(&response)
				assert.NoError(t, json.NewEncoder(w).Encode(response))
			})

			out, err := runToolRead(t, cmdInvoke(), endpoint, id.String(), "--expected-revision=7")
			require.Error(t, err)
			require.Empty(t, out)
			require.EqualValues(t, 1, requests.Load())
			require.NotContains(t, err.Error(), "private-upstream-detail")
			if tc.status >= 400 {
				var apiErr *apply.APIError
				require.ErrorAs(t, err, &apiErr)
				require.Equal(t, tc.status, apiErr.StatusCode)
			}
			if tc.status == http.StatusConflict {
				require.ErrorContains(t, err, "TOOL_REVISION_CHANGED")
			}
			if tc.status == http.StatusOK || tc.status >= 500 {
				require.ErrorContains(t, err, "may have executed")
			}
		})
	}
}

// TestInvokeToolOutputFailure checks that a late projection or stdout failure
// still reports possible execution and does not trigger another invocation.
func TestInvokeToolOutputFailure(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	var requests atomic.Int32
	endpoint := toolSetGenerationServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		readInvocationRequest(t, r, id)
		assert.NoError(t, json.NewEncoder(w).Encode(schemaapi.NewToolInvokeResponse(tools.NewToolReference(id), invocationResultFixture(id))))
	})

	// Valid template syntax fails only after the invocation response arrives.
	out, err := runToolRead(t, cmdInvoke(), endpoint, id.String(), "-o", "go-template=prefix{{.missing}}", "--allow-missing-template-keys=false")
	require.ErrorContains(t, err, "may have executed")
	require.Empty(t, out)
	require.EqualValues(t, 1, requests.Load())

	// A failing stdout writer cannot undo the acknowledged invocation either.
	cmd := cmdInvoke()
	cmd.SetOut(applyFailWriter{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{id.String()}, executionArgs(t, endpoint)[3:]...))
	require.ErrorContains(t, cmd.Execute(), "may have executed")
	require.EqualValues(t, 2, requests.Load())
}
