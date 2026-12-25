package routes

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// connectionSummaryTestPath encodes pagination options for the agent connection endpoint.
func connectionSummaryTestPath(params url.Values) string {
	path := "/agent/connections"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path
}

// readConnectionSummary verifies the summary envelope and private cache policy.
func readConnectionSummary(t *testing.T, s *toolsTestSetup, params url.Values, token string) (schemaapi.AgentConnectionList, *httptest.ResponseRecorder) {
	t.Helper()
	w := agentDescribeRequest(t, s, connectionSummaryTestPath(params), token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	var result schemaapi.AgentConnectionList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.NoError(t, result.Validate())
	return result, w
}

// TestAgentConnections exercises connection discovery through real
// authentication, Tool publication, and both database scans.
func TestAgentConnections(t *testing.T) {
	const lookup = "tool:calendar.list"
	s, connections := newToolsTestSetup(t)
	calendar, crm, other := connections["calendar"], connections["crm"], connections["other"]
	for _, connection := range connections {
		installToolJavascriptConnector(t, s, connection, connection.ConnectorGeneration, "", database.ConnectorGenerationStatePrimary)
	}

	// The calendar has two Tools sharing one invocation grant. The other
	// tenant has the same verb, but its identity must remain hidden. CRM has no Tool.
	for _, tool := range []struct {
		name       string
		connection *database.Connection
	}{
		{"calendar-list", calendar},
		{"calendar-find", calendar},
		{"other-calendar", other},
	} {
		body := javascriptToolBody(tool.connection, tool.name, `async function execute() { return "private executable source"; }`)
		body["spec"].(map[string]any)["verbs"] = []string{lookup}
		w := s.do(t, http.MethodPost, "/tools", body, authschema.AllPermissions())
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	// A Tool remains discoverable on the disabled calendar. Spare connections
	// with the same CRM connector allow exercising the default five-item page.
	require.NoError(t, s.Db.SetConnectionState(t.Context(), calendar.Id, database.ConnectionStateDisabled))
	_, err := s.Db.UpdateConnectionLabels(t.Context(), calendar.Id, map[string]string{"private": "private-connection-label"})
	require.NoError(t, err)
	_, err = s.Db.UpdateConnectionAnnotations(t.Context(), calendar.Id, map[string]string{"private-note": "private connection annotation"})
	require.NoError(t, err)
	for i := range 4 {
		connection := &database.Connection{
			Id: apid.New(apid.PrefixConnection), Namespace: crm.Namespace,
			Name: common.ResourceName(fmt.Sprintf("spare-account-%d", i)), State: database.ConnectionStateConfigured,
			ConnectorId: crm.ConnectorId, ConnectorGeneration: crm.ConnectorGeneration,
		}
		require.NoError(t, s.Db.CreateConnection(t.Context(), connection))
	}

	// Actor grants alone are broad; the JWT permits only calendar's Tool and
	// CRM's proxy verb. It grants no arbitrary proxy or management list access.
	actor := agentDescribeGrant("root.**", apid.Nil, lookup, "proxy", "list", "get")
	scope := append(agentDescribeGrant(calendar.Namespace, calendar.Id, lookup), agentDescribeGrant(crm.Namespace, crm.Id, "proxy")...)
	token := agentDescribeToken(t, s, actor, scope)
	expected := []schemaapi.AgentConnectionSummary{
		schemaapi.NewAgentConnectionSummary(schemaapi.ToolConnectionIdentity{ID: calendar.Id.String(), Name: string(calendar.Name)}, false),
		schemaapi.NewAgentConnectionSummary(schemaapi.ToolConnectionIdentity{ID: crm.Id.String(), Name: string(crm.Name)}, true),
	}
	slices.SortFunc(expected, func(a, b schemaapi.AgentConnectionSummary) int { return cmp.Compare(a.ID, b.ID) })

	t.Run("requires authentication", func(t *testing.T) {
		for _, bearer := range []string{"", "invalid-token"} {
			w := agentDescribeRequest(t, s, connectionSummaryTestPath(nil), bearer)
			require.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		}
	})

	t.Run("deduplicates authorized connections without exposing management data", func(t *testing.T) {
		page, w := readConnectionSummary(t, s, nil, token)
		require.Equal(t, expected, page.Items)
		require.Empty(t, page.Metadata.Continue)
		require.Nil(t, page.Metadata.RemainingItemCount)
		// Minimal identity and independently evaluated canProxy are the only
		// fields apart from the standard envelope. Neither private metadata nor
		// the other tenant or unrelated same-namespace connections are visible.
		for _, private := range []string{
			other.Id.String(), string(other.Name), "spare-account-", calendar.Namespace,
			calendar.ConnectorId.String(), crm.ConnectorId.String(), "private-connection-label", "private connection annotation",
			"private executable source", lookup, `"configuration"`, `"annotations"`, `"labels"`, `"spec"`, `"status"`,
		} {
			require.NotContains(t, w.Body.String(), private)
		}
	})

	t.Run("uses the effective Tool and proxy grants independently", func(t *testing.T) {
		// A proxy-only JWT sees CRM even without Tools. A tool-only JWT still
		// sees calendar with canProxy false, and management-only scope sees none.
		for _, tc := range []struct {
			name       string
			connection *database.Connection
			verb       string
			visible    bool
			canProxy   bool
		}{
			{"proxy-only", crm, "proxy", true, true},
			{"tool-only", calendar, lookup, true, false},
			{"management-only", calendar, "get", false, false},
			{"no-matching-tool", crm, lookup, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bearer := agentDescribeToken(t, s, actor, agentDescribeGrant(tc.connection.Namespace, tc.connection.Id, tc.verb))
				page, w := readConnectionSummary(t, s, nil, bearer)
				if !tc.visible {
					require.Empty(t, page.Items)
					require.Contains(t, w.Body.String(), `"items":[]`)
					return
				}
				require.Equal(t, []schemaapi.AgentConnectionSummary{
					schemaapi.NewAgentConnectionSummary(schemaapi.ToolConnectionIdentity{ID: tc.connection.Id.String(), Name: string(tc.connection.Name)}, tc.canProxy),
				}, page.Items)
			})
		}
		// The same connection may qualify through both sources. It appears once,
		// with its effective proxy grant reflected in canProxy.
		bearer := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, calendar.Id, lookup, "proxy"))
		page, _ := readConnectionSummary(t, s, nil, bearer)
		require.Equal(t, []schemaapi.AgentConnectionSummary{
			schemaapi.NewAgentConnectionSummary(schemaapi.ToolConnectionIdentity{ID: calendar.Id.String(), Name: string(calendar.Name)}, true),
		}, page.Items)
	})

	t.Run("defaults to five and resumes with a continuation", func(t *testing.T) {
		// A proxy grant for the whole permitted namespace includes six unique
		// connections, independently of how many Tools they have.
		bearer := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, apid.Nil, "proxy"))
		first, _ := readConnectionSummary(t, s, nil, bearer)
		require.Len(t, first.Items, 5)
		require.NotEmpty(t, first.Metadata.Continue)
		for _, item := range first.Items {
			require.True(t, item.CanProxy)
		}
		last, _ := readConnectionSummary(t, s, url.Values{"continue": {first.Metadata.Continue}}, bearer)
		require.Len(t, last.Items, 1)
		require.Empty(t, last.Metadata.Continue)
		require.True(t, last.Items[0].CanProxy)
		require.Greater(t, last.Items[0].ID, first.Items[4].ID)
	})

	t.Run("returns 410 for stale scope or catalog and supports limit override", func(t *testing.T) {
		params := url.Values{"limit": {"1"}}
		first, _ := readConnectionSummary(t, s, params, token)
		require.Equal(t, expected[:1], first.Items)
		require.NotEmpty(t, first.Metadata.Continue)

		// Omitting limit on continuation defaults back to the original limit=1.
		last, _ := readConnectionSummary(t, s, url.Values{"continue": {first.Metadata.Continue}}, token)
		require.Equal(t, expected[1:], last.Items)
		require.Empty(t, last.Metadata.Continue)

		// Overriding limit on continuation succeeds with the requested page size.
		overridden, _ := readConnectionSummary(t, s, url.Values{"continue": {first.Metadata.Continue}, "limit": {"2"}}, token)
		require.Equal(t, expected[1:], overridden.Items)
		require.Empty(t, overridden.Metadata.Continue)

		// Changing the JWT restrictions returns 410 Gone (stale continuation).
		params.Set("continue", first.Metadata.Continue)
		narrower := agentDescribeToken(t, s, actor, agentDescribeGrant(crm.Namespace, crm.Id, "proxy"))
		w := agentDescribeRequest(t, s, connectionSummaryTestPath(params), narrower)
		require.Equal(t, http.StatusGone, w.Code, w.Body.String())
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))

		// A newly renamed permitted connection changes the catalog fingerprint -> 410 Gone.
		_, err := s.Db.UpdateConnectionName(t.Context(), crm.Id, "renamed-crm")
		require.NoError(t, err)
		defer func() {
			_, err := s.Db.UpdateConnectionName(t.Context(), crm.Id, crm.Name)
			require.NoError(t, err)
		}()
		w = agentDescribeRequest(t, s, connectionSummaryTestPath(params), token)
		require.Equal(t, http.StatusGone, w.Code, w.Body.String())
	})

	t.Run("keeps full resource list authorization and cursors distinct", func(t *testing.T) {
		w := agentDescribeRequest(t, s, "/connections", token)
		require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
		// A JWT explicitly granting management list permission can use the
		// management endpoint and retains access to the summary on the same scope.
		combinedScope := append(slices.Clone(scope), agentDescribeGrant(calendar.Namespace, apid.Nil, "list")...)
		bearer := agentDescribeToken(t, s, actor, combinedScope)
		w = agentDescribeRequest(t, s, "/connections?limit=1", bearer)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var full schemaapi.ListConnectionResponseJson
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &full))
		require.EqualValues(t, "ConnectionList", full.Kind)
		require.Len(t, full.Items, 1)
		require.NotEmpty(t, full.Metadata.Continue)
		require.NotEmpty(t, full.Items[0].Spec.ConnectorRef.ID)
		w = agentDescribeRequest(t, s, connectionSummaryTestPath(url.Values{"continue": {full.Metadata.Continue}}), bearer)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		summary, _ := readConnectionSummary(t, s, nil, bearer)
		require.Equal(t, expected, summary.Items)
	})

	t.Run("rejects malformed or repeated pagination parameters", func(t *testing.T) {
		for _, query := range []string{
			"limit=", "limit=0", "limit=-1", "limit=101", "limit=1.5", "limit=1&limit=1", "limit=%zz",
			"continue=invalid-token", "continue=one&continue=two", "continue=&continue=",
		} {
			w := agentDescribeRequest(t, s, connectionSummaryTestPath(nil)+"?"+query, token)
			require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", query, w.Body.String())
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		}
		// Empty continuation means the first page, as in other agent listings.
		page, _ := readConnectionSummary(t, s, url.Values{"continue": {""}}, token)
		require.Equal(t, expected, page.Items)
	})
}
