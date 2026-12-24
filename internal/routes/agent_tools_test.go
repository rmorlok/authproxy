package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	authservice "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	toolschema "github.com/rmorlok/authproxy/internal/schema/resources/tools"
	"github.com/stretchr/testify/require"
)

// agentDescribeGrant builds a connection grant for the specified namespace and
// optional exact connection ID. Tool permissions are connection verbs.
func agentDescribeGrant(namespace string, id apid.ID, verbs ...string) []authschema.Permission {
	grant := authschema.Permission{Namespace: namespace, Resources: []string{"connections"}, Verbs: verbs}
	if !id.IsNil() {
		grant.ResourceIds = []string{id.String()}
	}
	return []authschema.Permission{grant}
}

// agentDescribeToken signs separate actor grants and JWT restrictions.
func agentDescribeToken(t *testing.T, s *toolsTestSetup, actor, scope []authschema.Permission) string {
	t.Helper()
	token, err := s.AuthUtil.GenerateScopedBearerToken(t.Context(), "tool-describe-agent", "root", actor, scope)
	require.NoError(t, err)
	return token
}

// agentDescribeRequest sends an agent GET with the supplied bearer token.
func agentDescribeRequest(t *testing.T, s *toolsTestSetup, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set(authservice.JwtHeaderKey, authservice.JwtBearerHeaderVal(token))
	}
	w := httptest.NewRecorder()
	s.Gin.ServeHTTP(w, req)
	return w
}

// TestAgentDescribeTool uses real publication and authorization to verify that
// the agent route returns safe descriptors under correctly scoped Tool grants.
func TestAgentDescribeTool(t *testing.T) {
	const lookup, read = "tool:calendar.list", "tool:readonly"
	const inputSchema = `{"type":"object","description":"input guidance","examples":[{"limit":1}],"properties":{"limit":{"type":"integer","maximum":9007199254740993,"description":"limit guidance","examples":[1]},"description":{"type":"string","default":"instance data","description":"field guidance"}}}`
	const compactInputSchema = `{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993},"description":{"type":"string","default":"instance data"}}}`
	const usage = "Choose a calendar before listing appointments."
	const examples = `[{"limit":9007199254740993,"filter":{"calendar":null,"options":[null]}}]`
	s, connections := newToolsTestSetup(t)
	calendar := connections["calendar"]
	installToolJavascriptConnector(t, s, calendar, calendar.ConnectorGeneration, "", database.ConnectorGenerationStatePrimary)

	// Only guidance authored on the Tool can reach its full descriptor. The
	// matching keys on its connection and unrelated Tool annotations stay private.
	_, err := s.Db.UpdateConnectionAnnotations(t.Context(), calendar.Id, map[string]string{
		toolschema.UsageAnnotation:    "private connection guidance",
		toolschema.ExamplesAnnotation: `[{"calendar":"private connection example"}]`,
	})
	require.NoError(t, err)
	// Publish the approved annotations together with private executable source.
	body := javascriptToolBody(calendar, "calendar-lookup", `async function execute() { return "private executable source"; }`)
	toolSpec := body["spec"].(map[string]any)
	toolSpec["inputSchema"] = json.RawMessage(inputSchema)
	toolSpec["outputSchema"] = false
	body["metadata"].(map[string]any)["annotations"] = map[string]string{
		toolschema.UsageAnnotation:    " \n\t" + usage + "\r\n ",
		toolschema.ExamplesAnnotation: examples,
		"agent.authproxy.net/example": "private similarly named annotation",
		"note":                        "private management annotation",
	}
	created := s.do(t, http.MethodPost, "/tools", body, authschema.AllPermissions())
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	toolID := decodeTool(t, created).Metadata.ID
	path := "/agent/tools/" + toolID

	// The actor and JWT share only one exact alias on this connection. Neither grants proxy.
	actor := agentDescribeGrant(calendar.Namespace, calendar.Id, lookup, read)
	token := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, calendar.Id, lookup))

	t.Run("requires authentication", func(t *testing.T) {
		w := agentDescribeRequest(t, s, path, "")
		require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	})

	t.Run("projects only safe fields at the requested schema detail", func(t *testing.T) {
		for _, test := range []struct {
			query  string
			detail schemaapi.ToolSchemaDetail
		}{
			{"", schemaapi.ToolSchemaDetailFull},
			{"?schema=full", schemaapi.ToolSchemaDetailFull},
			{"?schema=compact", schemaapi.ToolSchemaDetailCompact},
			{"?schema=none", schemaapi.ToolSchemaDetailNone},
		} {
			w := agentDescribeRequest(t, s, path+test.query, token)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))

			var got schemaapi.ToolDescriptor
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			require.NoError(t, got.Validate(nil))
			require.Equal(t, toolID, got.ToolID)
			require.Equal(t, uint64(1), got.Revision)
			require.Equal(t, "calendar-lookup", got.Name)
			require.Equal(t, schemaapi.ToolConnectionIdentity{ID: calendar.Id.String(), Name: string(calendar.Name)}, got.Connection)
			require.Equal(t, schemaapi.ToolReadinessStateReady, got.Readiness.State)
			require.Equal(t, test.detail, got.Schema)
			switch test.detail {
			case schemaapi.ToolSchemaDetailFull:
				// Canonicalization can reorder keys. Check the large integer separately for precision.
				require.JSONEq(t, inputSchema, string(got.InputSchema))
				require.Contains(t, string(got.InputSchema), "9007199254740993")
				require.Equal(t, "false", string(got.OutputSchema))
				// Capture top-level authored guidance, preserving nested nulls and
				// the exact large integer across response JSON canonicalization.
				require.Equal(t, usage, got.Usage)
				require.JSONEq(t, examples, string(got.Examples))
				require.Contains(t, string(got.Examples), "9007199254740993")
			case schemaapi.ToolSchemaDetailCompact:
				// Compact detail removes only schema annotations, retaining constraint values.
				require.JSONEq(t, compactInputSchema, string(got.InputSchema))
				require.Contains(t, string(got.InputSchema), "9007199254740993")
				require.Equal(t, "false", string(got.OutputSchema))
			case schemaapi.ToolSchemaDetailNone:
				require.NotContains(t, w.Body.String(), `"inputSchema"`)
				require.NotContains(t, w.Body.String(), `"outputSchema"`)
			}
			if test.detail != schemaapi.ToolSchemaDetailFull {
				require.Empty(t, got.Usage)
				require.Empty(t, got.Examples)
				require.NotContains(t, w.Body.String(), `"usage"`)
				require.NotContains(t, w.Body.String(), `"examples"`)
			}

			// Authorized describe never returns execution aliases or management fields.
			for _, private := range []string{
				lookup, read, `"javascript"`, `"verbs"`, `"annotations"`, calendar.ConnectorId.String(),
				"private executable source", "private management annotation", calendar.Namespace,
				"private connection guidance", "private connection example", "private similarly named annotation",
			} {
				require.NotContains(t, w.Body.String(), private)
			}
		}
	})

	t.Run("includes authored guidance in search with full schemas", func(t *testing.T) {
		for _, detail := range []schemaapi.ToolSchemaDetail{
			schemaapi.ToolSchemaDetailFull, schemaapi.ToolSchemaDetailCompact, schemaapi.ToolSchemaDetailNone,
		} {
			t.Run(string(detail), func(t *testing.T) {
				// Full search returns the same schemas and guidance as describe,
				// while compact and none omit optional display annotations.
				page, w := readAgentToolSearch(t, s, url.Values{"schema": {string(detail)}}, token)
				require.Len(t, page.Items, 1)
				got := page.Items[0]
				require.Equal(t, toolID, got.ToolID)
				require.Equal(t, detail, got.Schema)
				if detail == schemaapi.ToolSchemaDetailFull {
					require.JSONEq(t, inputSchema, string(got.InputSchema))
					require.Equal(t, usage, got.Usage)
					require.JSONEq(t, examples, string(got.Examples))
					require.Contains(t, string(got.Examples), "9007199254740993")
				} else {
					require.Empty(t, got.Usage)
					require.Empty(t, got.Examples)
					require.NotContains(t, w.Body.String(), usage)
					require.NotContains(t, w.Body.String(), examples)
				}

				// Search uses the authorized Tool capture and omits private fields.
				for _, private := range []string{
					lookup, read, `"javascript"`, `"verbs"`, `"annotations"`, calendar.ConnectorId.String(),
					"private executable source", "private management annotation", calendar.Namespace,
					"private connection guidance", "private connection example", "private similarly named annotation",
				} {
					require.NotContains(t, w.Body.String(), private)
				}
			})
		}
	})

	t.Run("rejects malformed schema details and a connection ID", func(t *testing.T) {
		for _, query := range []string{"?schema=", "?schema=Compact", "?schema=invalid", "?schema=full&schema=none", "?schema=compact&schema=compact", "?schema=none&schema=none"} {
			w := agentDescribeRequest(t, s, path+query, token)
			require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", query, w.Body.String())
		}
		w := agentDescribeRequest(t, s, "/agent/tools/"+calendar.Id.String(), token)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	})

	t.Run("uses the same not-found response for missing and hidden Tools", func(t *testing.T) {
		missing := agentDescribeRequest(t, s, "/agent/tools/"+apid.New(apid.PrefixTool).String(), token)
		require.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
		require.Equal(t, "private, no-store", missing.Header().Get("Cache-Control"))
		require.JSONEq(t, `{"error":"Tool not found"}`, missing.Body.String())

		// Each token is a valid restriction of the actor's grants, but none
		// shares an invocation alias on the Tool's connection.
		actor := agentDescribeGrant("root.**", apid.Nil, lookup, read, "get", "proxy")
		for _, scope := range [][]authschema.Permission{
			agentDescribeGrant(calendar.Namespace, calendar.Id, "get"),
			agentDescribeGrant(calendar.Namespace, calendar.Id, "proxy"),
			agentDescribeGrant("root.other", apid.Nil, lookup),
			agentDescribeGrant(calendar.Namespace, connections["crm"].Id, read),
		} {
			deniedToken := agentDescribeToken(t, s, actor, scope)
			for _, query := range []string{"", "?schema=compact"} {
				denied := agentDescribeRequest(t, s, path+query, deniedToken)
				require.Equal(t, http.StatusNotFound, denied.Code, denied.Body.String())
				require.JSONEq(t, missing.Body.String(), denied.Body.String())
				require.NotContains(t, denied.Body.String(), toolID)
				require.NotContains(t, denied.Body.String(), usage)
				require.NotContains(t, denied.Body.String(), examples)
			}
			// Full search must also omit the Tool and its display annotations.
			page, w := readAgentToolSearch(t, s, url.Values{"schema": {"full"}}, deniedToken)
			require.Empty(t, page.Items)
			require.NotContains(t, w.Body.String(), usage)
			require.NotContains(t, w.Body.String(), examples)
		}
	})

	t.Run("omits invalid guidance fields independently", func(t *testing.T) {
		oversizedUsage := strings.Repeat("é", toolschema.MaxUsageAnnotationBytes/2) + "x"
		oversizedExamples := `[{"note":"` + strings.Repeat("é", toolschema.MaxExamplesAnnotationBytes/2) + `"}]`
		for _, test := range []struct {
			name         string
			usage        string
			examples     string
			wantUsage    string
			wantExamples string
		}{
			{"oversized usage bytes", oversizedUsage, examples, "", examples},
			{"blank usage", " \t\n ", examples, "", examples},
			{"oversized examples bytes", usage, oversizedExamples, usage, ""},
			{"malformed examples", usage, `[{"limit":}]`, usage, ""},
			{"non-object example", usage, `[{"limit":1},null]`, usage, ""},
			{"missing Tool guidance", "", "", "", ""},
		} {
			t.Run(test.name, func(t *testing.T) {
				// Publication can retain arbitrary annotation strings. The usage
				// projection omits invalid values without falling back to the connection.
				annotations := map[string]string{}
				if test.usage != "" {
					annotations[toolschema.UsageAnnotation] = test.usage
				}
				if test.examples != "" {
					annotations[toolschema.ExamplesAnnotation] = test.examples
				}
				patch := patchBody(map[string]any{"annotations": annotations}, nil)
				w := s.do(t, http.MethodPatch, "/tools/"+toolID, patch, authschema.AllPermissions())
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())

				// A valid sibling remains available in the full descriptor.
				w = agentDescribeRequest(t, s, path+"?schema=full", token)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var got schemaapi.ToolDescriptor
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
				require.NoError(t, got.Validate(nil))
				require.Equal(t, test.wantUsage, got.Usage)
				if test.wantExamples == "" {
					require.Empty(t, got.Examples)
				} else {
					require.JSONEq(t, test.wantExamples, string(got.Examples))
				}

				// Search projects the same bounded guidance and still returns the
				// Tool if one or both optional display annotations are invalid.
				page, w := readAgentToolSearch(t, s, url.Values{"schema": {"full"}}, token)
				require.Len(t, page.Items, 1)
				require.Equal(t, got, page.Items[0])
				require.NotContains(t, w.Body.String(), "private connection guidance")
				require.NotContains(t, w.Body.String(), "private connection example")
			})
		}
	})

	t.Run("describes an authorized Tool on a disabled connection", func(t *testing.T) {
		// Connection state changes readiness while the existing Tool grant still applies.
		require.NoError(t, s.Db.SetConnectionState(t.Context(), calendar.Id, database.ConnectionStateDisabled))
		w := agentDescribeRequest(t, s, path, token)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got schemaapi.ToolDescriptor
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.Equal(t, toolID, got.ToolID)
		require.Equal(t, schemaapi.ToolReadinessStateUnavailable, got.Readiness.State)
		require.Equal(t, "CONNECTION_UNAVAILABLE", got.Readiness.Reason)
	})
}
