package routes

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/apauth/jwt"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/cli/rawproxy"
	"github.com/rmorlok/authproxy/internal/database"
	authschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const agentProxyPayload = `{"calendar":"engineering"}`

// agentProxyRequest forwards a real HTTP request through the shared CLI relay
// and the registered raw proxy route. The CLI's authorizer must replace any
// authorization header supplied by the local HTTP caller. It returns the
// response metadata and buffered content, with the response body closed.
func agentProxyRequest(t *testing.T, apiURL string, upstream *url.URL, connectionID apid.ID, token, destination string) (*http.Response, string) {
	t.Helper()
	options := rawproxy.Options{
		APIURL:       apiURL,
		ConnectionID: connectionID.String(),
		UpstreamBase: upstream,
		Authorize: func(req *http.Request) error {
			jwt.NewSigner(token).SignAuthHeader(req)
			return nil
		},
	}
	relay := httptest.NewServer(options.Handler())
	t.Cleanup(relay.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, relay.URL+"/items?filter=active", strings.NewReader(agentProxyPayload))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Customer-Trace", "trace-42")
	request.Header.Set("Authorization", "Bearer forged-caller-token")
	if destination != "" {
		request.Header.Set(HeaderUpstreamURL, destination)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, string(body)
}

// TestAgentRawProxyPermissions exercises the CLI relay against real scoped
// authentication, persisted connections, and the existing server proxy route.
// A Tool-only JWT cannot send an arbitrary upstream request; a proxy grant
// independently authorizes a connection even when it has no published Tools.
func TestAgentRawProxyPermissions(t *testing.T) {
	const lookup = "tool:calendar.list"
	s, connections := newToolsTestSetup(t)
	calendar, crm := connections["calendar"], connections["crm"]
	for _, connection := range connections {
		installToolJavascriptConnector(t, s, connection, connection.ConnectorGeneration, "", database.ConnectorGenerationStatePrimary)
	}

	// Publish a usable Tool tied to the calendar connection. The CRM
	// connection remains without Tools, but can have its own raw proxy grant.
	body := javascriptToolBody(calendar, "calendar-list", `async function execute() { return true; }`)
	body["spec"].(map[string]any)["verbs"] = []string{lookup}
	created := s.do(t, http.MethodPost, "/tools", body, authschema.AllPermissions())
	require.Equal(t, http.StatusOK, created.Code, created.Body.String())
	toolID := decodeTool(t, created).Metadata.ID
	actor := agentDescribeGrant("root.**", apid.Nil, lookup, "proxy")
	toolToken := agentDescribeToken(t, s, actor, agentDescribeGrant(calendar.Namespace, calendar.Id, lookup))
	proxyToken := agentDescribeToken(t, s, actor, agentDescribeGrant(crm.Namespace, crm.Id, "proxy"))
	visible := agentDescribeRequest(t, s, "/agent/tools/"+toolID, toolToken)
	require.Equal(t, http.StatusOK, visible.Code, visible.Body.String())

	// The actual core service owns the configured transport and auth method.
	// Mount the production proxy routes under the API prefix expected by the CLI.
	NewConnectionsProxyRoutes(s.Cfg, s.Auth, s.Db, nil, s.Core, nil, s.Encrypt, aplog.NewNoopLogger()).Register(s.Gin.Group("/api/v1"))
	api := httptest.NewServer(s.Gin)
	t.Cleanup(api.Close)
	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/v1/items?filter=active", r.URL.RequestURI())
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "trace-42", r.Header.Get("X-Customer-Trace"))
		// No-auth upstream requests must not receive the CLI bearer token or
		// AuthProxy's request envelope.
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get(HeaderUpstreamURL))
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, agentProxyPayload, string(data))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Trace", "upstream-42")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"event-42"}`)
	}))
	t.Cleanup(upstream.Close)
	base, err := url.Parse(upstream.URL + "/v1")
	require.NoError(t, err)

	t.Run("Tool-only and out-of-scope proxy grants are denied", func(t *testing.T) {
		for _, test := range []struct {
			name       string
			connection *database.Connection
			token      string
		}{
			{"Tool-only JWT", calendar, toolToken},
			{"wrong connection ID", calendar, proxyToken},
			{"wrong namespace", crm, agentDescribeToken(t, s, actor, agentDescribeGrant(connections["other"].Namespace, apid.Nil, "proxy"))},
		} {
			t.Run(test.name, func(t *testing.T) {
				before := sends.Load()
				response, content := agentProxyRequest(t, api.URL, base, test.connection.Id, test.token, "")
				require.Equal(t, http.StatusForbidden, response.StatusCode, content)
				require.Equal(t, string(common.SendEvidenceNotSent), response.Header.Get(HeaderSendEvidence))
				require.Equal(t, before, sends.Load())
			})
		}
	})
	// Destination validation is enforced by the raw API even when the grant
	// permits this connection and the local caller overrides its upstream base.
	t.Run("invalid destination is rejected before sending", func(t *testing.T) {
		for _, destination := range []string{"file:///private/example", "https:///items"} {
			before := sends.Load()
			response, content := agentProxyRequest(t, api.URL, base, crm.Id, proxyToken, destination)
			require.Equal(t, http.StatusBadRequest, response.StatusCode, content)
			require.Equal(t, string(common.SendEvidenceNotSent), response.Header.Get(HeaderSendEvidence))
			require.Equal(t, before, sends.Load())
		}
	})
	t.Run("proxy-only JWT forwards the configured connection", func(t *testing.T) {
		for _, test := range []struct {
			name        string
			base        *url.URL
			destination string
		}{
			{"derived destination", base, ""},
			{"caller-supplied destination without base", nil, upstream.URL + "/v1/items?filter=active"},
		} {
			t.Run(test.name, func(t *testing.T) {
				// Both modes preserve raw proxy behavior under the same exact
				// connection grant and report trusted target send evidence.
				before := sends.Load()
				response, content := agentProxyRequest(t, api.URL, test.base, crm.Id, proxyToken, test.destination)
				require.Equal(t, http.StatusCreated, response.StatusCode, content)
				require.Equal(t, "application/json", response.Header.Get("Content-Type"))
				require.Equal(t, "upstream-42", response.Header.Get("X-Upstream-Trace"))
				require.Equal(t, string(common.SendEvidenceSent), response.Header.Get(HeaderSendEvidence))
				require.Equal(t, `{"id":"event-42"}`, content)
				require.Equal(t, before+1, sends.Load())
			})
		}
	})
}
