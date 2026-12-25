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
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/schema/api/v1alpha1"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	rlschema "github.com/rmorlok/authproxy/internal/schema/resources/rate_limit"
	"github.com/stretchr/testify/require"
)

// getListWithScope signs a new JWT for each GET, keeping the actor and its base
// grants constant while varying only request-level permission restrictions.
func getListWithScope(
	t *testing.T,
	handler http.Handler,
	authUtil *authservice.AuthTestUtil,
	path string,
	scope []aschema.Permission,
) *httptest.ResponseRecorder {
	t.Helper()
	token, err := authUtil.GenerateScopedBearerToken(t.Context(), "list-reader", "root", aschema.AllPermissions(), scope)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Header.Set(authservice.JwtHeaderKey, authservice.JwtBearerHeaderVal(token))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// TestListCursorJWTRestrictions exercises the management lists with the same
// actor on every page. Only the signed request-level permissions change.
func TestListCursorJWTRestrictions(t *testing.T) {
	s, connections := newToolsTestSetup(t)
	NewActorsRoutes(s.Auth, s.Core, aplog.NewNoopLogger()).Register(s.Gin)
	NewConnectorsRoutes(s.Cfg, s.Auth, s.Core, s.Encrypt).Register(s.Gin)
	NewNamespacesRoutes(s.Cfg, s.Auth, s.Core).Register(s.Gin)
	NewKeysRoutes(s.Cfg, s.Auth, s.Core).Register(s.Gin)
	NewRateLimitsRoutes(s.Cfg, s.Auth, s.Core).Register(s.Gin)

	// The fixture already has three connections in two namespaces. Add a fourth
	// connection, namespace, and actor so every list has at least four rows for
	// multi-page limit override and default-back testing.
	require.NoError(t, s.Db.CreateNamespace(t.Context(), &database.Namespace{
		Path:  "root.extra",
		State: database.NamespaceStateActive,
	}))
	fourthConn := &database.Connection{
		Id:                  apid.New(apid.PrefixConnection),
		Namespace:           "root.extra",
		State:               database.ConnectionStateConfigured,
		ConnectorId:         apid.New(apid.PrefixConnector),
		ConnectorGeneration: 1,
	}
	require.NoError(t, s.Db.CreateConnection(t.Context(), fourthConn))
	connections["extra"] = fourthConn
	for _, connection := range connections {
		installToolJavascriptConnector(t, s, connection, 1, "", database.ConnectorGenerationStatePrimary)
	}
	calendar := connections["calendar"]
	installToolJavascriptConnector(t, s, calendar, 2, "", database.ConnectorGenerationStatePrimary)
	installToolJavascriptConnector(t, s, calendar, 3, "", database.ConnectorGenerationStatePrimary)
	installToolJavascriptConnector(t, s, calendar, 4, "", database.ConnectorGenerationStateDraft)

	// Seed at least four rows per list.
	all := aschema.AllPermissions()
	for _, name := range []string{"first", "second", "third", "fourth"} {
		key := managedKeyCreateBody(calendar.Namespace, name, map[string]any{"value": "test-key-data-value"}, nil)
		w := s.do(t, http.MethodPost, "/keys", key, all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = s.do(t, http.MethodPost, "/tools", toolBody(calendar.Namespace, name, calendar.Id, nil), all)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, s.Db.CreateRateLimit(t.Context(), &database.RateLimit{
			Id:        apid.New(apid.PrefixRateLimit),
			Namespace: calendar.Namespace,
			Definition: rlschema.RateLimitSpec{
				Algorithm: rlschema.Algorithm{TokenBucket: &rlschema.TokenBucket{Capacity: 1, RefillRate: 1}},
			},
		}))
	}
	for _, extID := range []string{"extra-actor-1", "extra-actor-2"} {
		require.NoError(t, s.Db.CreateActor(t.Context(), &database.Actor{
			Id:         apid.New(apid.PrefixActor),
			Namespace:  calendar.Namespace,
			ExternalId: extID,
		}))
	}
	toolSet := bindToolSet(t, s, calendar.Namespace, "calendar-tools", calendar.Id)
	bindToolSet(t, s, calendar.Namespace, "more-tools", calendar.Id)
	bindToolSet(t, s, calendar.Namespace, "third-tools", calendar.Id)
	bindToolSet(t, s, calendar.Namespace, "fourth-tools", calendar.Id)
	generations := "/toolsets/" + toolSet + "/generations"
	for range 2 {
		w := s.do(t, http.MethodPost, generations, toolSetPatchBody(nil, map[string]any{
			"definition": toolSetDefinition(),
			"release":    map[string]any{"desiredState": "primary"},
		}), all)
		require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	}
	w := s.do(t, http.MethodPost, generations, nil, all)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	// All management lists share the same envelope, regardless of item type.
	list := func(t *testing.T, path string, scope []aschema.Permission) v1alpha1.ResourceList[json.RawMessage] {
		t.Helper()
		w := getListWithScope(t, s.Gin, s.AuthUtil, path, scope)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var page v1alpha1.ResourceList[json.RawMessage]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		return page
	}

	t.Run("a cursor cannot cross lists", func(t *testing.T) {
		// Actor and key filters have overlapping fields and share an encryptor.
		// An intact actor cursor must still be invalid for a key listing.
		page := list(t, "/actors?limit=1", all)
		require.NotEmpty(t, page.Metadata.Continue)
		replay := getListWithScope(t, s.Gin, s.AuthUtil, "/keys?continue="+url.QueryEscape(page.Metadata.Continue), all)
		require.Equal(t, http.StatusBadRequest, replay.Code, replay.Body.String())
	})

	t.Run("actor and base grants", func(t *testing.T) {
		// Leave JWT restrictions unset on both pages to isolate actor changes.
		page := list(t, "/keys?limit=1", nil)
		require.NotEmpty(t, page.Metadata.Continue)
		next := "/keys?continue=" + url.QueryEscape(page.Metadata.Continue)
		for _, tc := range []struct {
			actor      string
			grants     []aschema.Permission
			wantStatus int
		}{
			// A different actor presenting another caller's token gets 400 Bad Request.
			{"other-reader", all, http.StatusBadRequest},
			// The same actor with changed base grants gets 410 Gone (stale token).
			{"list-reader", aschema.PermissionsSingle("root.**", "keys", "list"), http.StatusGone},
		} {
			req, err := s.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, next, nil, "root", tc.actor, tc.grants)
			require.NoError(t, err)
			w := httptest.NewRecorder()
			s.Gin.ServeHTTP(w, req)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
		}
	})

	// Change only the resource IDs for one case so namespace matching alone
	// cannot distinguish the two tokens. Nested lists retain parent access.
	other := aschema.AllPermissionsForNamespace("root.other")
	acme := aschema.AllPermissionsForNamespace(calendar.Namespace)
	idOnly := aschema.AllPermissions()
	idOnly[0].ResourceIds = []string{calendar.Id.String()}
	for _, tc := range []struct {
		name   string
		path   string
		narrow []aschema.Permission
	}{
		{"actors", "/actors", other},
		{"connections", "/connections", other},
		{"connections by ID", "/connections", idOnly},
		{"connectors", "/connectors", other},
		{"connector generations", "/connectors/" + calendar.ConnectorId.String() + "/generations", acme},
		{"keys", "/keys", other},
		{"namespaces", "/namespaces", other},
		{"rate limits", "/rate-limits", other},
		{"tools", "/tools", other},
		{"toolsets", "/toolsets", other},
		{"toolset generations", generations, acme},
		{"connection bindings", "/connections/" + calendar.Id.String() + "/toolsets", connectionGet(calendar.Namespace)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Walk the entire list one item at a time using continue and verify it
			// matches an unpaginated fetch with no skipped or repeated items.
			full := list(t, tc.path, all)
			require.GreaterOrEqual(t, len(full.Items), 4)

			var walked []json.RawMessage
			first := list(t, tc.path+"?limit=1", all)
			require.Len(t, first.Items, 1)
			require.NotEmpty(t, first.Metadata.Continue)
			walked = append(walked, first.Items...)

			// A newly signed JWT with unchanged grants can retrieve the next page via continue.
			next := tc.path + "?continue=" + url.QueryEscape(first.Metadata.Continue)
			page := list(t, next, all)
			require.Len(t, page.Items, 1)
			require.NotEqual(t, first.Items[0], page.Items[0])
			walked = append(walked, page.Items...)

			for page.Metadata.Continue != "" {
				page = list(t, tc.path+"?continue="+url.QueryEscape(page.Metadata.Continue), all)
				require.Len(t, page.Items, 1)
				walked = append(walked, page.Items...)
			}
			require.Empty(t, page.Metadata.Continue)
			require.Equal(t, full.Items, walked)

			// Overriding limit on a continuation returns the overridden page size,
			// and omitting limit on the following page defaults back to the original limit=1.
			var overriddenWalk []json.RawMessage
			overriddenWalk = append(overriddenWalk, first.Items...)
			page2 := list(t, next+"&limit=2", all)
			require.Len(t, page2.Items, 2)
			require.NotEmpty(t, page2.Metadata.Continue)
			overriddenWalk = append(overriddenWalk, page2.Items...)

			page3 := list(t, tc.path+"?continue="+url.QueryEscape(page2.Metadata.Continue), all)
			require.Len(t, page3.Items, 1)
			overriddenWalk = append(overriddenWalk, page3.Items...)
			for page3.Metadata.Continue != "" {
				page3 = list(t, tc.path+"?continue="+url.QueryEscape(page3.Metadata.Continue), all)
				require.Len(t, page3.Items, 1)
				overriddenWalk = append(overriddenWalk, page3.Items...)
			}
			require.Equal(t, full.Items, overriddenWalk)

			// Non-positive limit override on continuation returns 400 Bad Request.
			badLimit := getListWithScope(t, s.Gin, s.AuthUtil, next+"&limit=0", all)
			require.Equal(t, http.StatusBadRequest, badLimit.Code, badLimit.Body.String())

			// Legacy cursor parameter is not a functioning alias and returns page 1.
			ignoredCursor := list(t, tc.path+"?limit=1&cursor="+url.QueryEscape(first.Metadata.Continue), all)
			require.Len(t, ignoredCursor.Items, 1)
			require.Equal(t, first.Items[0], ignoredCursor.Items[0])

			// Invalid continue tokens are rejected with 400 Bad Request naming continue.
			invalid := getListWithScope(t, s.Gin, s.AuthUtil, tc.path+"?continue=invalid-token", all)
			require.Equal(t, http.StatusBadRequest, invalid.Code, invalid.Body.String())
			require.Contains(t, invalid.Body.String(), "invalid continue token")
			require.NotContains(t, strings.ToLower(invalid.Body.String()), "cursor")

			// The narrower JWT for the same actor may start a fresh list, but
			// reusing the broader query's continuation returns 410 Gone without
			// exposing rows or pagination metadata.
			list(t, tc.path+"?limit=1", tc.narrow)
			stale := getListWithScope(t, s.Gin, s.AuthUtil, next, tc.narrow)
			require.Equal(t, http.StatusGone, stale.Code, stale.Body.String())
			require.NotContains(t, stale.Body.String(), `"items"`)
			require.NotContains(t, stale.Body.String(), `"continue"`)
		})
	}
}
