package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	authservice "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	coreIface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/stretchr/testify/require"
)

// recordingToolInvokeCore forwards invocation admission to real core while
// recording the route boundary. Tests can inject a dependency error here.
type recordingToolInvokeCore struct {
	coreIface.C
	calls    int
	auth     *authcore.RequestAuth
	id       apid.ID
	rev      *uint64
	args     common.RawJSON
	override func() (*schemaapi.ToolResult, error)
}

// InvokeTool records the forwarded request without altering its authorization.
func (c *recordingToolInvokeCore) InvokeTool(ctx context.Context, ra *authcore.RequestAuth, id apid.ID, expectedRevision *uint64, arguments common.RawJSON) (*schemaapi.ToolResult, error) {
	c.calls++
	c.auth = ra
	c.id = id
	c.rev = expectedRevision
	c.args = bytes.Clone(arguments)
	if c.override != nil {
		return c.override()
	}
	return c.C.InvokeTool(ctx, ra, id, expectedRevision, arguments)
}

// toolInvokeRouteBody constructs a canonical request while preserving argument numbers.
func toolInvokeRouteBody(t *testing.T, id string, arguments string, revision *uint64) []byte {
	t.Helper()
	request := schemaapi.NewToolInvokeRequest(meta.ObjectReference{
		APIVersion: meta.APIVersionV1Alpha1, Kind: tools.ToolKind, ID: id,
	}, schemaapi.ToolInvokeSpec{Arguments: common.RawJSON(arguments), ExpectedRevision: revision})
	body, err := json.Marshal(request)
	require.NoError(t, err)
	return body
}

// toolInvokeRouteRequest exercises the registered route with an actual bearer token.
func toolInvokeRouteRequest(t *testing.T, s *toolsTestSetup, path, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := newToolInvokeRouteRequest(t.Context(), path, token, body)
	w := httptest.NewRecorder()
	s.Gin.ServeHTTP(w, req)
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	return w
}

// newToolInvokeRouteRequest creates a signed action for context/stream tests.
func newToolInvokeRouteRequest(ctx context.Context, path, token string, body []byte) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(authservice.JwtHeaderKey, authservice.JwtBearerHeaderVal(token))
	}
	return req
}

// TestInvokeToolRoute follows publication, scoped authorization, invocation and
// action rendering through the same route stack used by management clients.
func TestInvokeToolRoute(t *testing.T) {
	s, connections := newToolsTestSetup(t)
	connection := connections["calendar"]
	installToolJavascriptConnector(t, s, connection, 1, "", database.ConnectorGenerationStatePrimary)

	// One local provider records possible side effects. Its cancellation path
	// waits for the incoming request to be canceled instead of returning output.
	var sends atomic.Int32
	started := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		if r.URL.Path == "/cancel" {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)
	body := javascriptToolBody(connection, "invokable-calendar", `async function execute(params, context) {
		if (params.fail) throw new ToolError("CUSTOMER_MISSING", "Customer was not found.", {status:404});
		const response = await context.connections[0].fetch(`+strconv.Quote(upstream.URL)+` + (params.cancel ? "/cancel" : "/save"), {method:"POST"});
		if (response.status !== 200) throw new Error("Unexpected provider status");
		if (params.failAfterSend) throw new ToolError("CUSTOMER_REJECTED", "Customer cannot be changed.", {reason:"locked"});
		return toolResult({structuredContent:{saved:true,empty:null},content:[{type:"text",text:"Saved"},{type:"image",data:"aGk=",mimeType:"image/png"}],provider:{requestId:"request-42"}});
	}`)
	body["spec"].(map[string]any)["inputSchema"] = map[string]any{
		"type": "object",
		"properties": map[string]any{
			"fail":          map[string]any{"type": "boolean"},
			"cancel":        map[string]any{"type": "boolean"},
			"failAfterSend": map[string]any{"type": "boolean"},
		},
	}
	created := s.do(t, http.MethodPost, "/tools", body, authschema.AllPermissions())
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	toolID := decodeTool(t, created).Metadata.ID
	path := "/tools/" + toolID + "/_invoke"

	// Register the production routes around the forwarding seam. The real core
	// still resolves the Tool and checks permission using the signed request.
	spy := &recordingToolInvokeCore{C: s.Core}
	s.Gin = apgin.ForTest(nil)
	NewToolsRoutes(s.Cfg, s.Auth, spy).Register(s.Gin)
	actor := agentDescribeGrant(connection.Namespace, connection.Id, "tool:calendar.list", "tool:readonly")
	scope := agentDescribeGrant(connection.Namespace, connection.Id, "tool:calendar.list")
	token := agentDescribeToken(t, s, actor, scope)
	const arguments = `{"number":9007199254740993,"marker":"private-argument"}`
	valid := toolInvokeRouteBody(t, toolID, arguments, util.ToPtr(uint64(1)))

	t.Run("rich success with restricted token", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		w := toolInvokeRouteRequest(t, s, path, token, valid)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, before+1, spy.calls)
		require.Equal(t, beforeSends+1, sends.Load())
		require.Equal(t, apid.ID(toolID), spy.id)
		require.Equal(t, util.ToPtr(uint64(1)), spy.rev)
		require.Equal(t, arguments, string(spy.args))
		require.True(t, spy.auth.Allows(connection.Namespace, "connections", "tool:calendar.list", connection.Id.String()))
		require.False(t, spy.auth.Allows(connection.Namespace, "connections", "tool:readonly", connection.Id.String()))
		require.False(t, spy.auth.Allows(connection.Namespace, "connections", "proxy", connection.Id.String()))
		require.False(t, spy.auth.Allows(connection.Namespace, "tools", "get", toolID))

		// The result envelope preserves rich content and captured identities;
		// request arguments are never echoed by the action itself.
		var got schemaapi.ToolInvokeResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NoError(t, got.ValidateResponse(schemaapi.ToolInvokeActionKind))
		require.Equal(t, toolID, got.Metadata.Target.ID)
		result := got.Status.Result
		require.Equal(t, toolID, result.ToolID)
		require.EqualValues(t, 1, result.Revision)
		require.Equal(t, connection.Id.String(), result.Metadata.ConnectionID)
		require.False(t, result.IsError)
		require.JSONEq(t, `{"saved":true,"empty":null}`, string(result.StructuredContent))
		require.Len(t, result.Content, 2)
		require.Equal(t, schemaapi.ToolContentTypeText, result.Content[0].Type)
		require.Equal(t, util.ToPtr("Saved"), result.Content[0].Text)
		require.Equal(t, schemaapi.ToolContentTypeImage, result.Content[1].Type)
		require.Equal(t, util.ToPtr("aGk="), result.Content[1].Data)
		require.Equal(t, "image/png", result.Content[1].MIMEType)
		require.JSONEq(t, `{"requestId":"request-42"}`, string(result.Provider))
		var wire struct{ Spec json.RawMessage }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &wire))
		require.JSONEq(t, `{}`, string(wire.Spec))
		require.NotContains(t, w.Body.String(), "private-argument")
	})

	t.Run("tool failure is a completed action response", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		w := toolInvokeRouteRequest(t, s, path, token, toolInvokeRouteBody(t, toolID, `{"fail":true}`, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, before+1, spy.calls)
		require.Equal(t, beforeSends, sends.Load())
		require.Nil(t, spy.rev)
		var got schemaapi.ToolInvokeResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NoError(t, got.ValidateResponse(schemaapi.ToolInvokeActionKind))
		require.True(t, got.Status.Result.IsError)
		require.Equal(t, "CUSTOMER_MISSING", got.Status.Result.Error.Code)
		require.Equal(t, schemaapi.ToolExecutionStateNotStarted, got.Status.Result.Error.ExecutionState)
		require.False(t, got.Status.Result.Error.Retryable)
		require.JSONEq(t, `{"status":404}`, string(got.Status.Result.Error.Details))
	})

	t.Run("invalid schema input returns a Tool error before sending", func(t *testing.T) {
		// The action is well formed but its arguments fail the captured schema.
		beforeSends := sends.Load()
		w := toolInvokeRouteRequest(t, s, path, token, toolInvokeRouteBody(t, toolID, `{"fail":"yes"}`, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got schemaapi.ToolInvokeResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NoError(t, got.ValidateResponse(schemaapi.ToolInvokeActionKind))
		require.True(t, got.Status.Result.IsError)
		require.Equal(t, "INPUT_INVALID", got.Status.Result.Error.Code)
		require.Equal(t, schemaapi.ToolExecutionStateNotStarted, got.Status.Result.Error.ExecutionState)
		require.Equal(t, beforeSends, sends.Load())
	})

	t.Run("tool failure after sending preserves execution uncertainty", func(t *testing.T) {
		// Throw after the provider receives the POST to verify the returned state.
		beforeSends := sends.Load()
		w := toolInvokeRouteRequest(t, s, path, token, toolInvokeRouteBody(t, toolID, `{"failAfterSend":true}`, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got schemaapi.ToolInvokeResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NoError(t, got.ValidateResponse(schemaapi.ToolInvokeActionKind))
		require.True(t, got.Status.Result.IsError)
		require.Equal(t, "CUSTOMER_REJECTED", got.Status.Result.Error.Code)
		require.Equal(t, schemaapi.ToolExecutionStateMayHaveExecuted, got.Status.Result.Error.ExecutionState)
		require.False(t, got.Status.Result.Error.Retryable)
		require.Equal(t, beforeSends+1, sends.Load())
	})

	t.Run("invalid requests never enter core", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		unauthenticated := toolInvokeRouteRequest(t, s, path, "", valid)
		require.Equal(t, http.StatusUnauthorized, unauthenticated.Code, unauthenticated.Body.String())
		for _, tc := range []struct {
			name string
			path string
			body []byte
		}{
			{"malformed body", path, []byte(`{"private-argument":`)},
			{"wrong URL resource type", "/tools/" + connection.Id.String() + "/_invoke", valid},
			{"mismatched target", path, toolInvokeRouteBody(t, apid.New(apid.PrefixTool).String(), `{}`, nil)},
			{"missing arguments", path, bytes.Replace(valid, []byte(`"arguments":`+arguments+`,`), nil, 1)},
			{"non-object argument", path, toolInvokeRouteBody(t, toolID, `[]`, nil)},
			{"zero revision", path, toolInvokeRouteBody(t, toolID, `{}`, util.ToPtr(uint64(0)))},
			{"unknown kind", path, bytes.Replace(valid, []byte(`"kind":"ToolInvoke"`), []byte(`"kind":"Other"`), 1)},
			{"unknown spec field", path, bytes.Replace(valid, []byte(`"spec":{`), []byte(`"spec":{"private-argument":true,`), 1)},
			{"client status", path, []byte(strings.TrimSuffix(string(valid), "}") + `,"status":{}}`)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := toolInvokeRouteRequest(t, s, tc.path, token, tc.body)
				require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				require.NotContains(t, w.Body.String(), "private-argument")
			})
		}
		// The wire body limit includes a bounded allowance for the action envelope.
		oversized := toolInvokeRouteRequest(t, s, path, token, []byte(strings.Repeat(" ", (1<<20)+(64<<10)+1)))
		require.Equal(t, http.StatusRequestEntityTooLarge, oversized.Code, oversized.Body.String())
		require.Equal(t, before, spy.calls)
		require.Equal(t, beforeSends, sends.Load())
	})

	t.Run("configured request body cap also applies to streamed bodies", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		root := s.Cfg.GetRoot()
		original := root.Tools
		var settings sconfig.Tools
		require.NoError(t, json.Unmarshal([]byte(`{"invocation":{"maxInputBytes":"1kib"}}`), &settings))
		root.Tools = &settings
		t.Cleanup(func() { root.Tools = original })

		// No declared length can bypass the configured ceiling.
		req := newToolInvokeRouteRequest(t.Context(), path, token, []byte(strings.Repeat(" ", (1<<10)+(64<<10)+1)))
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
		w := httptest.NewRecorder()
		s.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, before, spy.calls)
		require.Equal(t, beforeSends, sends.Load())
	})

	t.Run("missing and unauthorized are indistinguishable", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		missingID := apid.New(apid.PrefixTool).String()
		missing := toolInvokeRouteRequest(t, s, "/tools/"+missingID+"/_invoke", token, toolInvokeRouteBody(t, missingID, `{}`, nil))
		require.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
		require.JSONEq(t, `{"error":"Tool not found"}`, missing.Body.String())
		// An actor grant alone cannot bypass the JWT restriction. A proxy grant
		// alone cannot authorize this Tool either, even with a stale revision.
		broad := agentDescribeGrant("root.**", apid.Nil, "tool:calendar.list", "tool:unrelated", "proxy")
		for _, deniedScope := range [][]authschema.Permission{
			agentDescribeGrant(connection.Namespace, connection.Id, "proxy"),
			agentDescribeGrant(connection.Namespace, connections["crm"].Id, "tool:calendar.list"),
			agentDescribeGrant("root.other", apid.Nil, "tool:calendar.list"),
			agentDescribeGrant(connection.Namespace, connection.Id, "tool:unrelated"),
		} {
			denied := agentDescribeToken(t, s, broad, deniedScope)
			w := toolInvokeRouteRequest(t, s, path, denied, toolInvokeRouteBody(t, toolID, `{}`, util.ToPtr(uint64(2))))
			require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
			require.JSONEq(t, missing.Body.String(), w.Body.String())
		}
		require.Equal(t, before+5, spy.calls)
		require.Equal(t, beforeSends, sends.Load())
	})

	t.Run("revision conflict and infrastructure errors", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		stale := toolInvokeRouteRequest(t, s, path, token, toolInvokeRouteBody(t, toolID, `{}`, util.ToPtr(uint64(2))))
		require.Equal(t, http.StatusConflict, stale.Code, stale.Body.String())
		require.JSONEq(t, `{"error":"TOOL_REVISION_CHANGED"}`, stale.Body.String())

		// Failures outside a ToolResult and malformed core results map to HTTP
		// errors without private diagnostics or a partial action response.
		t.Cleanup(func() { spy.override = nil })
		for _, tc := range []struct {
			name   string
			status int
			result *schemaapi.ToolResult
			err    error
		}{
			{"invalid request", http.StatusBadRequest, nil, coreIface.ErrInvalidArgument},
			{"dependency failure", http.StatusInternalServerError, nil, errors.New("private dependency failure")},
			{"HTTP-aware dependency failure", http.StatusInternalServerError, nil, httperr.New(http.StatusBadGateway, "private provider diagnostic")},
			{"absent result", http.StatusInternalServerError, nil, nil},
			{"invalid result", http.StatusInternalServerError, &schemaapi.ToolResult{ToolID: toolID}, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				spy.override = func() (*schemaapi.ToolResult, error) { return tc.result, tc.err }
				failed := toolInvokeRouteRequest(t, s, path, token, valid)
				require.Equal(t, tc.status, failed.Code, failed.Body.String())
				require.NotContains(t, failed.Body.String(), "private")
				require.NotContains(t, failed.Body.String(), `"status"`)
			})
		}
		require.Equal(t, before+6, spy.calls)
		require.Equal(t, beforeSends, sends.Load())
	})

	t.Run("caller cancellation after send does not retry", func(t *testing.T) {
		before := spy.calls
		beforeSends := sends.Load()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req := newToolInvokeRouteRequest(ctx, path, token, toolInvokeRouteBody(t, toolID, `{"cancel":true}`, nil))
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.Gin.ServeHTTP(w, req)
		}()
		// Cancel only once the local provider received the request. The route
		// must not reinterpret caller cancellation as a retryable Tool failure.
		select {
		case <-started:
			cancel()
		case <-ctx.Done():
			t.Fatal("provider did not receive the invocation")
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("invocation did not return after cancellation")
		}
		require.Equal(t, httperr.StatusClientClosedRequest, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		require.Equal(t, before+1, spy.calls)
		require.Equal(t, beforeSends+1, sends.Load())
		require.NotContains(t, w.Body.String(), `"status"`)
	})
}
