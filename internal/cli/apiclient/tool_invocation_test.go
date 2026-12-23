package apiclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// invocationTestClient supplies a signed HTTP test endpoint that can count
// requests and inspect the complete action body.
func invocationTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "API", DefaultRequestTimeout, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer test-token")
	})
	require.NoError(t, err)
	return client
}

// invocationTestResult returns a valid rich result with explicit null and
// content ordering that must survive the invocation envelope.
func invocationTestResult(id apid.ID) schemaapi.ToolResult {
	return schemaapi.ToolResult{
		ToolID:            id.String(),
		Revision:          7,
		InvocationID:      apid.New(apid.PrefixToolInvocation).String(),
		StructuredContent: common.RawJSON(`null`),
		Content: []schemaapi.ToolContentBlock{
			{Type: schemaapi.ToolContentTypeText, Text: util.ToPtr("value")},
			{Type: schemaapi.ToolContentTypeImage, Data: util.ToPtr("YQ=="), MIMEType: "image/png"},
		},
		Metadata: schemaapi.ToolResultMetadata{ConnectionID: apid.New(apid.PrefixConnection).String()},
		Provider: common.RawJSON(`{"count":9007199254740993}`),
	}
}

// TestInvokeTool uses the canonical action without altering argument JSON and
// returns the complete inner result, including Tool-level errors.
func TestInvokeTool(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	for _, tc := range []struct {
		name string
		rev  *uint64
		fail bool
	}{
		{"success", util.ToPtr(uint64(7)), false},
		{"tool error", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := schemaapi.ToolInvokeSpec{
				ExpectedRevision: tc.rev,
				Arguments:        common.RawJSON(`{"count":9007199254740993,"nested":{"null":null}}`),
			}
			result := invocationTestResult(id)
			if tc.fail {
				result.IsError = true
				result.Error = &schemaapi.ToolResultError{
					Code: "SERVICE_ERROR", Message: "Service returned an error",
					ExecutionState: schemaapi.ToolExecutionStateMayHaveExecuted,
					Details:        common.RawJSON(`{"externalId":9007199254740993}`),
				}
			}

			// Validate the signed invocation request and send the matching result.
			var requests atomic.Int32
			client := invocationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/tools/"+url.PathEscape(id.String())+"/_invoke", r.URL.EscapedPath())
				assert.Empty(t, r.URL.RawQuery)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var got schemaapi.ToolInvokeRequest
				decoder := json.NewDecoder(r.Body)
				decoder.DisallowUnknownFields()
				assert.NoError(t, decoder.Decode(&got))
				assert.NoError(t, got.ValidateRequest(schemaapi.ToolInvokeActionKind))
				assert.Equal(t, tools.NewToolReference(id), got.Metadata.Target)
				assert.Equal(t, spec, got.Spec)
				assert.NoError(t, json.NewEncoder(w).Encode(schemaapi.NewToolInvokeResponse(got.Metadata.Target, result)))
			})

			// Both outcomes preserve the typed result and numeric spellings.
			got, err := client.InvokeTool(t.Context(), id, spec)
			require.NoError(t, err)
			require.Equal(t, &result, got)
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

// TestInvokeToolLocalFailures confirms the client validates the local action
// before submitting it and distinguishes cancellation before the first send.
func TestInvokeToolLocalFailures(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	var requests atomic.Int32
	client := invocationTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, tc := range []struct {
		name string
		id   apid.ID
		args common.RawJSON
		rev  *uint64
	}{
		{"invalid ID", "private-invalid-id", common.RawJSON(`{}`), nil},
		{"wrong ID kind", apid.New(apid.PrefixConnection), common.RawJSON(`{}`), nil},
		{"missing arguments", id, nil, nil},
		{"non-object arguments", id, common.RawJSON(`["private-marker"]`), nil},
		{"malformed arguments", id, common.RawJSON(`{"private-marker":`), nil},
		{"trailing arguments", id, common.RawJSON(`{} {}`), nil},
		{"invalid revision", id, common.RawJSON(`{}`), util.ToPtr(uint64(0))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := client.InvokeTool(t.Context(), tc.id, schemaapi.ToolInvokeSpec{
				Arguments: tc.args, ExpectedRevision: tc.rev,
			})
			require.Nil(t, result)
			require.ErrorIs(t, err, ErrInvalidToolInvocation)
			var invocation *InvocationError
			require.ErrorAs(t, err, &invocation)
			require.False(t, invocation.MayHaveExecuted)
			require.NotContains(t, err.Error(), "private-")
		})
	}

	// Cancellation observed before the request is constructed cannot hide an
	// execution, and the context cause is still available through the wrapper.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := client.InvokeTool(ctx, id, schemaapi.ToolInvokeSpec{Arguments: common.RawJSON(`{}`)})
	require.Nil(t, result)
	require.ErrorIs(t, err, context.Canceled)
	var invocation *InvocationError
	require.ErrorAs(t, err, &invocation)
	require.False(t, invocation.MayHaveExecuted)
	require.Zero(t, requests.Load())
}

// TestInvokeToolInvalidResponses checks that the response has the requested
// identity and well-formed result before accepting it as this call's outcome.
func TestInvokeToolInvalidResponses(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	result := invocationTestResult(id)
	valid, err := json.Marshal(schemaapi.NewToolInvokeResponse(tools.NewToolReference(id), result))
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"invalid JSON", `{"private-marker":`},
		{"unknown field", `{"private-marker":true,` + string(valid[1:])},
		{"extra JSON value", string(valid) + " {}"},
		{"missing result", `{"apiVersion":"authproxy.net/v1alpha1","kind":"ToolInvoke","spec":{}}`},
		{"target mismatch", strings.ReplaceAll(string(valid), id.String(), apid.New(apid.PrefixTool).String())},
		{"revision mismatch", strings.Replace(string(valid), `"revision":7`, `"revision":8`, 1)},
		{"invalid invocation ID", strings.ReplaceAll(string(valid), result.InvocationID, "private-marker")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			client := invocationTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				_, _ = w.Write([]byte(tc.body))
			})

			// Invalid response data is never surfaced in diagnostic text, and
			// execution remains uncertain after a single request.
			got, err := client.InvokeTool(t.Context(), id, schemaapi.ToolInvokeSpec{
				Arguments: common.RawJSON(`{}`), ExpectedRevision: util.ToPtr(uint64(7)),
			})
			require.Nil(t, got)
			require.ErrorIs(t, err, ErrInvalidToolInvocationResponse)
			var invocation *InvocationError
			require.ErrorAs(t, err, &invocation)
			require.True(t, invocation.MayHaveExecuted)
			require.NotContains(t, err.Error(), "private-marker")
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

// TestInvokeToolHTTPRefusals keeps the underlying status available to command
// callers and treats only guaranteed pre-execution refusals as safe outcomes.
func TestInvokeToolHTTPRefusals(t *testing.T) {
	id := apid.New(apid.PrefixTool)
	for _, tc := range []struct {
		status          int
		mayHaveExecuted bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusForbidden, false},
		{http.StatusNotFound, false},
		{http.StatusConflict, false},
		{http.StatusRequestEntityTooLarge, false},
		{http.StatusTemporaryRedirect, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var requests atomic.Int32
			client := invocationTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Location", "/unexpected")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"private-marker"}`))
			})
			got, err := client.InvokeTool(t.Context(), id, schemaapi.ToolInvokeSpec{Arguments: common.RawJSON(`{}`)})
			require.Nil(t, got)
			var response *APIError
			require.ErrorAs(t, err, &response)
			require.Equal(t, tc.status, response.StatusCode)
			var invocation *InvocationError
			require.ErrorAs(t, err, &invocation)
			require.Equal(t, tc.mayHaveExecuted, invocation.MayHaveExecuted)
			require.NotContains(t, err.Error(), "private-marker")
			require.EqualValues(t, 1, requests.Load())
		})
	}
}

// TestInvokeToolTransportFailure simulates losing the response after send and
// verifies the client cannot hide uncertainty by resubmitting the POST.
func TestInvokeToolTransportFailure(t *testing.T) {
	var requests atomic.Int32
	client := invocationTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if assert.NoError(t, err) {
			_ = conn.Close()
		}
	})
	got, err := client.InvokeTool(t.Context(), apid.New(apid.PrefixTool), schemaapi.ToolInvokeSpec{Arguments: common.RawJSON(`{}`)})
	require.Nil(t, got)
	require.ErrorIs(t, err, ErrRequestFailed)
	var invocation *InvocationError
	require.ErrorAs(t, err, &invocation)
	require.True(t, invocation.MayHaveExecuted)
	require.EqualValues(t, 1, requests.Load())
}
