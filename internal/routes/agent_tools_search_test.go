package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	authcore "github.com/rmorlok/authproxy/internal/apauth/core"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/stretchr/testify/require"
)

const (
	agentSearchInputSchema        = `{"type":"object","description":"input details","examples":[{"limit":1}],"properties":{"limit":{"type":"integer","maximum":9007199254740993,"description":"limit details"}}}`
	agentSearchCompactInputSchema = `{"type":"object","properties":{"limit":{"type":"integer","maximum":9007199254740993}}}`
)

// writeAgentSearchToolAt sets the clock on an authenticated management write so
// the search tests exercise persisted timestamps without depending on timing.
func writeAgentSearchToolAt(t *testing.T, s *toolsTestSetup, method, path string, body any, at time.Time) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	ctx := apctx.WithFixedClock(t.Context(), at)
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(encoded))
	require.NoError(t, err)
	req, err = s.AuthUtil.SignRequestHeaderAs(ctx, req, authcore.Actor{
		ExternalId: "tool-admin", Namespace: "root", Permissions: authschema.AllPermissions(),
	})
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Gin.ServeHTTP(w, req)
	return w
}

// publishAgentSearchTool exercises the management publication pipeline with
// private executor source and metadata that discovery must never return.
func publishAgentSearchTool(t *testing.T, s *toolsTestSetup, connection *database.Connection, at time.Time, name, description string, verbs ...string) string {
	t.Helper()
	body := javascriptToolBody(connection, name, `async function execute() { return "private executable source"; }`)
	metadata := body["metadata"].(map[string]any)
	metadata["labels"] = map[string]string{"env": "production", "private-label": "private-management-label"}
	metadata["annotations"] = map[string]string{"note": "private management annotation"}
	spec := body["spec"].(map[string]any)
	spec["description"], spec["verbs"] = description, verbs
	spec["inputSchema"], spec["outputSchema"] = json.RawMessage(agentSearchInputSchema), false
	created := writeAgentSearchToolAt(t, s, http.MethodPost, "/tools", body, at)
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	return decodeTool(t, created).Metadata.ID
}

// agentSearchPath encodes selectors and opaque cursors as query values.
func agentSearchPath(params url.Values) string {
	if len(params) == 0 {
		return "/agent/tools"
	}
	return "/agent/tools?" + params.Encode()
}

// readAgentToolSearch checks the public envelope and cache policy on successful
// search responses before returning the descriptors for scenario assertions.
func readAgentToolSearch(t *testing.T, s *toolsTestSetup, params url.Values, token string) (schemaapi.ToolDescriptorList, *httptest.ResponseRecorder) {
	t.Helper()
	w := agentDescribeRequest(t, s, agentSearchPath(params), token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	var result schemaapi.ToolDescriptorList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result), w.Body.String())
	require.NoError(t, result.Validate())
	return result, w
}

// TestAgentSearchTools exercises publication, access control, ranking, schema
// projection and encrypted pagination through the real authenticated REST route.
func TestAgentSearchTools(t *testing.T) {
	const lookup, privateVerb = "tool:calendar.list", "tool:private.read"
	s, connections := newToolsTestSetup(t)
	calendar, crm, other := connections["calendar"], connections["crm"], connections["other"]
	for _, connection := range connections {
		installToolJavascriptConnector(t, s, connection, connection.ConnectorGeneration, "", database.ConnectorGenerationStatePrimary)
	}

	// Two Tools are ready and permitted. One further permitted Tool has a
	// disabled connection, while two ready Tools lie outside the JWT grant.
	base := time.Now().UTC().Truncate(time.Microsecond)
	byName := publishAgentSearchTool(t, s, calendar, base, "calendar-lookup", "Find available appointments.", lookup)
	byDescription := publishAgentSearchTool(t, s, calendar, base.Add(time.Minute), "event-history", "Read calendar activity.", lookup)
	unavailable := publishAgentSearchTool(t, s, crm, base.Add(2*time.Minute), "calendar-unavailable", "Read scheduled activities.", lookup)
	privateID := publishAgentSearchTool(t, s, calendar, base.Add(3*time.Minute), "calendar-private", "Private results.", privateVerb)
	outside := publishAgentSearchTool(t, s, other, base.Add(4*time.Minute), "calendar-outside", "Another owner's events.", lookup)

	// The first Tool is now newer by update time but remains the older Tool by
	// creation time, making the requested date fields independently observable.
	updated := writeAgentSearchToolAt(t, s, http.MethodPatch, "/tools/"+byName,
		patchBody(nil, map[string]any{"description": "Find available appointments and open slots."}), base.Add(5*time.Minute))
	require.Equal(t, http.StatusOK, updated.Code, updated.Body.String())
	require.NoError(t, s.Db.SetConnectionState(t.Context(), crm.Id, database.ConnectionStateDisabled))
	actor := agentDescribeGrant("root.**", apid.Nil, lookup, privateVerb, "tool:lookup", "get", "proxy")
	scope := agentDescribeGrant("root.acme.**", apid.Nil, lookup)
	token := agentDescribeToken(t, s, actor, scope)

	t.Run("requires authentication", func(t *testing.T) {
		for _, bearer := range []string{"", "invalid-token"} {
			w := agentDescribeRequest(t, s, "/agent/tools", bearer)
			require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		}
	})

	t.Run("defaults to safe ready-only descriptors", func(t *testing.T) {
		page, w := readAgentToolSearch(t, s, nil, token)
		var ids []string
		for _, item := range page.Items {
			ids = append(ids, item.ToolID)
			require.Equal(t, schemaapi.ToolSchemaDetailNone, item.Schema)
			require.Equal(t, schemaapi.ToolReadinessStateReady, item.Readiness.State)
			require.Equal(t, calendar.Id.String(), item.Connection.ID)
			require.Empty(t, item.InputSchema)
			require.Empty(t, item.OutputSchema)
		}
		expected := []string{byName, byDescription}
		slices.Sort(expected)
		require.Equal(t, expected, ids)
		require.Empty(t, page.Metadata.Continue)
		require.Nil(t, page.Metadata.RemainingItemCount)

		// Search exposes usage descriptors and omits private source, labels,
		// permission verbs, connector and unavailable/denied Tool identities.
		for _, private := range []string{
			lookup, privateVerb, `"javascript"`, `"verbs"`, `"labels"`, `"annotations"`, `"proxyHttp"`, `"inputSchema"`, `"outputSchema"`,
			"private executable source", "private management annotation", "private-management-label", calendar.ConnectorId.String(), calendar.Namespace,
			unavailable, privateID, outside, "calendar-private", "calendar-outside",
		} {
			require.NotContains(t, w.Body.String(), private)
		}
	})

	t.Run("orders and paginates matching Tools by date, ID or relevance", func(t *testing.T) {
		ascendingIDs := []string{byName, byDescription}
		slices.Sort(ascendingIDs)
		for _, tc := range []struct {
			order string
			want  []string
		}{
			{"id asc", ascendingIDs},
			{"id desc", []string{ascendingIDs[1], ascendingIDs[0]}},
			{"created_at asc", []string{byName, byDescription}},
			{"created_at desc", []string{byDescription, byName}},
			{"updated_at asc", []string{byDescription, byName}},
			{"updated_at desc", []string{byName, byDescription}},
			{"relevance asc", []string{byDescription, byName}},
			{"relevance desc", []string{byName, byDescription}},
		} {
			t.Run(tc.order, func(t *testing.T) {
				// All sorts preserve text matching and authorization while changing
				// the order of the one-item pages returned by the public route.
				params := url.Values{"query": {"calendar"}, "orderBy": {tc.order}, "limit": {"1"}}
				first, _ := readAgentToolSearch(t, s, params, token)
				require.Len(t, first.Items, 1)
				require.Equal(t, tc.want[0], first.Items[0].ToolID)
				require.NotEmpty(t, first.Metadata.Continue)
				params.Set("continue", first.Metadata.Continue)
				second, _ := readAgentToolSearch(t, s, params, token)
				require.Len(t, second.Items, 1)
				require.Equal(t, tc.want[1], second.Items[0].ToolID)
				require.Empty(t, second.Metadata.Continue)
			})
		}
	})

	t.Run("includes only permitted unavailable Tools on request", func(t *testing.T) {
		page, _ := readAgentToolSearch(t, s, url.Values{"includeUnavailable": {"true"}}, token)
		states := make(map[string]schemaapi.ToolReadinessState)
		for _, item := range page.Items {
			states[item.ToolID] = item.Readiness.State
			if item.ToolID == unavailable {
				require.Equal(t, "CONNECTION_UNAVAILABLE", item.Readiness.Reason)
				require.Equal(t, crm.Id.String(), item.Connection.ID)
			}
		}
		require.Equal(t, map[string]schemaapi.ToolReadinessState{
			byName: schemaapi.ToolReadinessStateReady, byDescription: schemaapi.ToolReadinessStateReady,
			unavailable: schemaapi.ToolReadinessStateUnavailable,
		}, states)
	})

	t.Run("selects connection identity without widening permissions", func(t *testing.T) {
		params := url.Values{"includeUnavailable": {"true"}, "labelSelector": {"apxy/cxn/-/id=" + calendar.Id.String()}}
		page, _ := readAgentToolSearch(t, s, params, token)
		require.Len(t, page.Items, 2)
		require.ElementsMatch(t, []string{byName, byDescription}, []string{page.Items[0].ToolID, page.Items[1].ToolID})
		params.Set("labelSelector", "apxy/cxn/-/id="+crm.Id.String())
		page, _ = readAgentToolSearch(t, s, params, token)
		require.Len(t, page.Items, 1)
		require.Equal(t, unavailable, page.Items[0].ToolID)
		params.Set("labelSelector", "apxy/cxn/-/id="+other.Id.String())
		page, w := readAgentToolSearch(t, s, params, token)
		require.Empty(t, page.Items)
		require.Contains(t, w.Body.String(), `"items":[]`)
		require.Empty(t, page.Metadata.Continue)
	})

	t.Run("ranks text and returns requested executable schemas", func(t *testing.T) {
		page, _ := readAgentToolSearch(t, s, url.Values{"query": {"calendar"}}, token)
		require.Len(t, page.Items, 2)
		require.Equal(t, byName, page.Items[0].ToolID)
		require.Equal(t, byDescription, page.Items[1].ToolID)

		// An exact Tool name can be selected with either schema mode. Large
		// integers and the boolean output schema survive both projections.
		for _, detail := range []schemaapi.ToolSchemaDetail{schemaapi.ToolSchemaDetailCompact, schemaapi.ToolSchemaDetailFull} {
			page, _ = readAgentToolSearch(t, s, url.Values{"query": {"calendar-lookup"}, "schema": {string(detail)}}, token)
			require.Len(t, page.Items, 1)
			item := page.Items[0]
			require.Equal(t, byName, item.ToolID)
			require.Equal(t, detail, item.Schema)
			require.Equal(t, "false", string(item.OutputSchema))
			require.Contains(t, string(item.InputSchema), "9007199254740993")
			if detail == schemaapi.ToolSchemaDetailCompact {
				require.JSONEq(t, agentSearchCompactInputSchema, string(item.InputSchema))
			} else {
				require.JSONEq(t, agentSearchInputSchema, string(item.InputSchema))
			}
		}
	})

	t.Run("continues only under the original caller scope and query", func(t *testing.T) {
		params := url.Values{"query": {"calendar"}, "labelSelector": {"env=production"}, "limit": {"1"}}
		first, _ := readAgentToolSearch(t, s, params, token)
		require.Len(t, first.Items, 1)
		require.Equal(t, byName, first.Items[0].ToolID)
		require.NotEmpty(t, first.Metadata.Continue)
		// Omitting limit on continuation defaults back to the original limit=1,
		// and overriding limit succeeds without invalidating the query binding.
		noLimit := url.Values{"query": {"calendar"}, "labelSelector": {"env=production"}, "continue": {first.Metadata.Continue}}
		second, _ := readAgentToolSearch(t, s, noLimit, token)
		require.Len(t, second.Items, 1)
		require.Equal(t, byDescription, second.Items[0].ToolID)
		require.Empty(t, second.Metadata.Continue)

		overrideLimit := url.Values{"query": {"calendar"}, "labelSelector": {"env=production"}, "limit": {"2"}, "continue": {first.Metadata.Continue}}
		overridden, _ := readAgentToolSearch(t, s, overrideLimit, token)
		require.Len(t, overridden.Items, 1)
		require.Equal(t, byDescription, overridden.Items[0].ToolID)
		require.Empty(t, overridden.Metadata.Continue)

		// A narrower JWT for the same principal returns 410 Gone (stale), while
		// another principal with the same grants returns 400 Bad Request (foreign).
		params.Set("continue", first.Metadata.Continue)
		narrower := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, calendar.Id, lookup))
		otherActor, err := s.AuthUtil.GenerateScopedBearerToken(t.Context(), "different-search-agent", "root", actor, scope)
		require.NoError(t, err)
		for _, tc := range []struct {
			token      string
			wantStatus int
		}{
			{narrower, http.StatusGone},
			{otherActor, http.StatusBadRequest},
		} {
			w := agentDescribeRequest(t, s, agentSearchPath(params), tc.token)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
			require.NotContains(t, w.Body.String(), byDescription)
		}
		params.Set("query", "event")
		w := agentDescribeRequest(t, s, agentSearchPath(params), token)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))

		// A connection lifecycle change makes the continuation stale (410 Gone).
		// Restore the connection for the remaining scenarios.
		params.Set("query", "calendar")
		require.NoError(t, s.Db.SetConnectionState(t.Context(), calendar.Id, database.ConnectionStateDisabled))
		t.Cleanup(func() {
			require.NoError(t, s.Db.SetConnectionState(context.Background(), calendar.Id, database.ConnectionStateConfigured))
		})
		w = agentDescribeRequest(t, s, agentSearchPath(params), token)
		require.Equal(t, http.StatusGone, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	})

	t.Run("requires a Tool invocation alias", func(t *testing.T) {
		// Ordinary connection permissions do not confer visibility of Tool aliases.
		managementToken := agentDescribeToken(t, s, actor, agentDescribeGrant("root.acme.**", apid.Nil, "get", "proxy"))
		page, w := readAgentToolSearch(t, s, url.Values{"includeUnavailable": {"true"}}, managementToken)
		require.Empty(t, page.Items)
		require.Empty(t, page.Metadata.Continue)
		require.Contains(t, w.Body.String(), `"items":[]`)
	})

	t.Run("filters by ToolSet identity", func(t *testing.T) {
		generated := installGeneratedToolForTest(t, s, calendar)
		capture, err := s.Db.GetToolExecutionSnapshot(t.Context(), generated)
		require.NoError(t, err)
		generatedToken := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, calendar.Id, "tool:lookup"))
		page, _ := readAgentToolSearch(t, s, url.Values{"toolSetId": {capture.ToolSetId.String()}}, generatedToken)
		require.Len(t, page.Items, 1)
		require.Equal(t, generated.String(), page.Items[0].ToolID)
		require.NotNil(t, page.Items[0].ToolSet)
		require.Equal(t, capture.ToolSetId.String(), page.Items[0].ToolSet.ID)
		page, _ = readAgentToolSearch(t, s, url.Values{"toolSetId": {apid.New(apid.PrefixToolSet).String()}}, generatedToken)
		require.Empty(t, page.Items)
	})

	t.Run("rejects malformed or repeated query parameters", func(t *testing.T) {
		for _, query := range []string{
			"schema=", "schema=Compact", "limit=", "limit=0", "limit=-1", "limit=101", "limit=1.5", "includeUnavailable=", "includeUnavailable=maybe",
			"schema=compact&schema=compact", "query=calendar&query=calendar", "labelSelector=env=production&labelSelector=env=production",
			"toolSetId=&toolSetId=", "limit=1&limit=1", "includeUnavailable=true&includeUnavailable=true", "continue=&continue=",
			"orderBy=", "orderBy=id&orderBy=id", "orderBy=unsupported", "orderBy=id+sideways", "orderBy=relevance", "query=+&orderBy=relevance+asc",
			"continue=invalid-token", "toolSetId=" + calendar.Id.String(), "labelSelector=" + url.QueryEscape("provider in ("), "query=%zz",
			"query=" + strings.Repeat("a", 513),
		} {
			w := agentDescribeRequest(t, s, "/agent/tools?"+query, token)
			require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", query, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		}

		// Empty text and filter fields are equivalent to omitting them.
		page, _ := readAgentToolSearch(t, s, url.Values{"query": {""}, "labelSelector": {""}, "toolSetId": {""}, "continue": {""}}, token)
		require.Len(t, page.Items, 2)
	})
}
