package routes

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/rmorlok/authproxy/internal/apauth/core"
	auth2 "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/app_metrics"
	"github.com/rmorlok/authproxy/internal/app_metrics/mock"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httpf"
	sapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// TestMetricsQueryWithoutPermittedNamespace verifies that a metrics query whose
// permitted namespaces are empty returns no series. The storage layer treats an
// empty matcher list as unfiltered, so the route must never pass one on.
//
// Signed tokens cannot restrict an actor to a namespace outside its grants, but a
// session can end up that way: it keeps the restrictions it was opened with while
// the actor's grants are reloaded on every request. The test follows that path.
func TestMetricsQueryWithoutPermittedNamespace(t *testing.T) {
	// Sessions need the admin API with its UI enabled.
	cfg, db := database.MustApplyBlankTestDbConfig(t, config.FromRoot(&sconfig.Root{
		AdminApi: sconfig.ServiceAdminApi{Ui: &sconfig.ServiceAdminUi{Enabled: true}},
	}))
	cfg, authService, authUtil := auth2.TestAuthServiceWithDb(sconfig.ServiceIdAdminApi, cfg, db)

	// Answer from a real store so an unfiltered query would expose the private rows.
	store, retriever, _ := app_metrics.MustNewBlankRequestEventsStore(t)
	logs := mock.NewMockLogRetriever(gomock.NewController(t))
	logs.EXPECT().QueryRequestEventMetrics(gomock.Any(), gomock.Any()).
		DoAndReturn(retriever.QueryRequestEventMetrics).AnyTimes()
	logs.EXPECT().QueryResourceMetrics(gomock.Any(), gomock.Any()).
		DoAndReturn(retriever.QueryResourceMetrics).AnyTimes()

	router := gin.New()
	NewRequestEventsRoutes(cfg, authService, logs).Register(router)
	router.POST("/login", authService.Required(), func(c *gin.Context) {
		require.NoError(t, authService.EstablishGinSession(c, auth2.MustGetAuthFromGinContext(c)))
		c.Status(http.StatusNoContent)
	})

	// Store one request event and one actor sample in the private namespace.
	start := time.Date(2026, 5, 25, 12, 0, 0, 0, time.UTC)
	require.NoError(t, store.StoreRecord(t.Context(), &app_metrics.LogRecord{
		RequestId: apid.New(apid.PrefixRequestEvents),
		Namespace: "root.private",
		Type:      httpf.RequestTypeProxy,
		Timestamp: start,
	}))
	require.NoError(t, store.(app_metrics.ResourceSampleStore).StoreActorResourceSamples(t.Context(), []*app_metrics.ActorResourceSample{{
		SampledAt:         start,
		ResourceID:        apid.New(apid.PrefixActor),
		Namespace:         "root.private",
		ExternalID:        "private-actor",
		ResourceCreatedAt: start,
		ResourceUpdatedAt: start,
	}}))

	grant := func(ns string) []aschema.Permission {
		return aschema.PermissionsSingle(ns, "app-metrics", "query")
	}

	// login opens a session restricted to ns for an actor granted exactly ns.
	login := func(externalID, ns string) *httptest.ResponseRecorder {
		t.Helper()
		token, err := authUtil.GenerateScopedBearerToken(t.Context(), externalID, "root", grant(ns), grant(ns))
		require.NoError(t, err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/login", nil)
		req.Header.Set(auth2.JwtHeaderKey, auth2.JwtBearerHeaderVal(token))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
		return w
	}

	// query sends a request-event and a resource query using the session that
	// login opened. An empty ns leaves the namespace filter out, and each edit
	// adjusts the otherwise valid body before it is sent.
	query := func(session *httptest.ResponseRecorder, ns string, edits ...func(body map[string]any)) *httptest.ResponseRecorder {
		t.Helper()
		body := map[string]any{
			"range": map[string]any{
				"start": start.Format(time.RFC3339),
				"end":   start.Add(time.Hour).Format(time.RFC3339),
				"step":  "15m",
			},
			"queries": []map[string]any{
				{"refId": "requests", "metric": "request_events", "aggregation": "count"},
				{"refId": "actors", "metric": "resources.actors", "aggregation": "count"},
			},
		}
		if ns != "" {
			body["namespace"] = ns
		}
		for _, edit := range edits {
			edit(body)
		}
		data, err := json.Marshal(body)
		require.NoError(t, err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/metrics/query", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-XSRF-TOKEN", session.Header().Get("X-XSRF-TOKEN"))
		for _, cookie := range session.Result().Cookies() {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// series decodes a successful metrics response.
	series := func(w *httptest.ResponseRecorder) []sapi.MetricsSeriesJson {
		t.Helper()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var response sapi.MetricsQueryResponseJson
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		return response.Series
	}

	// A caller allowed to read the namespace sees both series, so the data is there.
	require.Len(t, series(query(login("reader", "root.private"), "")), 2)

	// Asking for a namespace outside the caller's scope yields the no-match sentinel.
	session := login("moved", "root.old.**")
	require.Empty(t, series(query(session, "root.private")))

	// Move the actor's grant elsewhere. The open session is still restricted to
	// root.old, so nothing is permitted, with or without a requested namespace.
	_, err := db.UpsertActor(t.Context(), &core.Actor{
		ExternalId:  "moved",
		Namespace:   "root",
		Permissions: grant("root.new.**"),
	})
	require.NoError(t, err)
	require.Empty(t, series(query(session, "")))
	require.Empty(t, series(query(session, "root.private")))

	// Malformed queries get the same 400 whether or not a namespace is permitted,
	// both for an empty scope and for the no-match sentinel. Each query kind has
	// its own validation, so an empty refId is checked for both.
	setQuery := func(index int, field, value string) func(map[string]any) {
		return func(body map[string]any) {
			body["queries"].([]map[string]any)[index][field] = value
		}
	}
	reader := login("reader", "root.private")
	for name, edit := range map[string]func(map[string]any){
		"unknown metric":            setQuery(0, "metric", "nope"),
		"empty request event refId": setQuery(0, "refId", ""),
		"empty resource refId":      setQuery(1, "refId", ""),
		"sub-millisecond step": func(body map[string]any) {
			body["range"].(map[string]any)["step"] = "1.5ms"
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, http.StatusBadRequest, query(reader, "", edit).Code)
			require.Equal(t, http.StatusBadRequest, query(session, "", edit).Code)
			require.Equal(t, http.StatusBadRequest, query(reader, "root.other", edit).Code)
		})
	}
}
