package routes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rmorlok/authproxy/internal/apauth/jwt"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httperr"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/stretchr/testify/require"
)

// TestConnectionProxyLifecycle checks both public proxy endpoints against the
// stored connection state and the caller's effective proxy permission.
func TestConnectionProxyLifecycle(t *testing.T) {
	s, connections := newToolsTestSetup(t)
	connection := connections["calendar"]
	installToolJavascriptConnector(t, s, connection, connection.ConnectorGeneration, "", database.ConnectorGenerationStatePrimary)
	NewConnectionsProxyRoutes(s.Cfg, s.Auth, s.Db, nil, s.Core, nil, s.Encrypt, aplog.NewNoopLogger()).Register(s.Gin)
	actorGrant := agentDescribeGrant(connection.Namespace, connection.Id, "proxy", "get")
	proxyToken := agentDescribeToken(t, s, actorGrant, agentDescribeGrant(connection.Namespace, connection.Id, "proxy"))
	readToken := agentDescribeToken(t, s, actorGrant, agentDescribeGrant(connection.Namespace, connection.Id, "get"))

	var sends atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)

	for _, endpoint := range []string{"_proxy", "_proxyRaw"} {
		t.Run(endpoint, func(t *testing.T) {
			// Both requests are otherwise valid and carry the same scoped JWT.
			request := func(t *testing.T, token string) *httptest.ResponseRecorder {
				t.Helper()
				path := "/connections/" + connection.Id.String() + "/" + endpoint
				body := fmt.Sprintf(`{"url":%q,"method":"GET"}`, upstream.URL)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set(HeaderUpstreamURL, upstream.URL)
				jwt.NewSigner(token).SignAuthHeader(req)

				response := httptest.NewRecorder()
				s.Gin.ServeHTTP(response, req)
				return response
			}
			// Both error envelopes retain authoritative unsent evidence.
			requireNotSent := func(t *testing.T, response *httptest.ResponseRecorder) {
				t.Helper()
				if endpoint == "_proxyRaw" {
					require.Equal(t, string(common.SendEvidenceNotSent), response.Header().Get(HeaderSendEvidence))
					return
				}
				var body httperr.ErrorResponse
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
				require.Equal(t, common.SendEvidenceNotSent, body.SendEvidence)
			}

			// A configured connection can send through either handler.
			require.NoError(t, s.Db.SetConnectionState(t.Context(), connection.Id, database.ConnectionStateConfigured))
			before := sends.Load()
			configured := request(t, proxyToken)
			require.Equal(t, http.StatusOK, configured.Code, configured.Body.String())
			require.Equal(t, before+1, sends.Load())

			for _, state := range []database.ConnectionState{
				database.ConnectionStateSetup,
				database.ConnectionStateDisabled,
				database.ConnectionStateDisconnecting,
				database.ConnectionStateDisconnected,
			} {
				t.Run(string(state), func(t *testing.T) {
					// Authorized callers get a lifecycle conflict before any send.
					require.NoError(t, s.Db.SetConnectionState(t.Context(), connection.Id, state))
					response := request(t, proxyToken)
					require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
					require.Contains(t, response.Body.String(), "connection is unavailable")
					requireNotSent(t, response)

					// A JWT without proxy access gets a permission failure before the
					// handler can disclose the state as a lifecycle conflict.
					unauthorized := request(t, readToken)
					require.Equal(t, http.StatusForbidden, unauthorized.Code, unauthorized.Body.String())
					require.NotContains(t, unauthorized.Body.String(), "connection is unavailable")
					requireNotSent(t, unauthorized)
					require.Equal(t, before+1, sends.Load())
				})
			}
		})
	}
}
