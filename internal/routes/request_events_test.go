package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	auth2 "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/app_metrics"
	"github.com/rmorlok/authproxy/internal/app_metrics/mock"
	"github.com/rmorlok/authproxy/internal/apserde"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/httpf"
	sapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

func TestRequestEventsRoutes(t *testing.T) {
	type TestSetup struct {
		Gin           *gin.Engine
		AuthUtil      *auth2.AuthTestUtil
		MockRetriever *mock.MockLogRetriever
	}

	setup := func(t *testing.T, cfg config.C) *TestSetup {
		ctrl := gomock.NewController(t)
		cfg, db := database.MustApplyBlankTestDbConfig(t, cfg)
		cfg, auth, authUtil := auth2.TestAuthServiceWithDb(sconfig.ServiceIdApi, cfg, db)

		rlr := mock.NewMockLogRetriever(ctrl)
		rl := NewRequestEventsRoutes(cfg, auth, rlr)

		r := gin.New()
		rl.Register(r)

		return &TestSetup{
			Gin:           r,
			MockRetriever: rlr,
			AuthUtil:      authUtil,
		}
	}

	t.Run("list", func(t *testing.T) {
		tu := setup(t, nil)

		t.Run("unauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/metrics/request-events", nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "list"), // Wrong resource
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("no results", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.ListRequestEventsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 0)
		})

		t.Run("status code range shorthand", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events?statusCodeRange=5xx",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, []int{500, 599}, b.StatusCodeRangeInclusive)
		})

		t.Run("bad status code range", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events?statusCodeRange=$status",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			b := mock.MockListRequestBuilderExecutor{}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("results", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
						},
					},
				},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.ListRequestEventsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, id.String(), resp.Items[0].Metadata.ID)
		})

		t.Run("multiple pages of results", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
						},
					},
					Cursor: "next-cursor",
				},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.ListRequestEventsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, "next-cursor", resp.Metadata.Continue)
		})

		t.Run("from cursor", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events?continue=some-cursor",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
						},
					},
				},
			}

			tu.MockRetriever.EXPECT().
				ListRequestsFromCursor(gomock.Any(), "some-cursor").
				Return(&b, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.ListRequestEventsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
		})

		t.Run("cursor follows JWT permissions", func(t *testing.T) {
			// Put three private events after the allowed one so we can verify
			// limit override (1 -> 2 -> default back to 1) as well as 410 Gone.
			store, retriever, _ := app_metrics.MustNewBlankRequestEventsStore(t)
			tu.MockRetriever.EXPECT().NewListRequestsBuilder().DoAndReturn(retriever.NewListRequestsBuilder).Times(3)
			tu.MockRetriever.EXPECT().ListRequestsFromCursor(gomock.Any(), gomock.Any()).
				DoAndReturn(retriever.ListRequestsFromCursor).Times(5)
			now := time.Date(2026, 5, 25, 12, 0, 0, 0, time.UTC)
			events := []*app_metrics.LogRecord{
				{RequestId: apid.New(apid.PrefixRequestEvents), Namespace: "root.allowed", Type: httpf.RequestTypeProxy, Timestamp: now},
				{RequestId: apid.New(apid.PrefixRequestEvents), Namespace: "root.private", Type: httpf.RequestTypeProxy, Timestamp: now.Add(-time.Minute)},
				{RequestId: apid.New(apid.PrefixRequestEvents), Namespace: "root.private", Type: httpf.RequestTypeProxy, Timestamp: now.Add(-2 * time.Minute)},
				{RequestId: apid.New(apid.PrefixRequestEvents), Namespace: "root.private", Type: httpf.RequestTypeProxy, Timestamp: now.Add(-3 * time.Minute)},
			}
			require.NoError(t, store.StoreRecords(t.Context(), events))

			// Fetch each successful page with a newly issued JWT for the same actor.
			const path = "/metrics/request-events?"
			broad := aschema.PermissionsSingle("root.**", "request-events", "list")
			narrow := aschema.PermissionsSingle("root.allowed", "request-events", "list")
			list := func(query string, scope []aschema.Permission) sapi.ListRequestEventsResponseJson {
				t.Helper()
				w := getListWithScope(t, tu.Gin, tu.AuthUtil, path+query, scope)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var page sapi.ListRequestEventsResponseJson
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
				return page
			}

			// A new token with the same restrictions can continue the original query.
			first := list("limit=1", broad)
			require.Len(t, first.Items, 1)
			require.Equal(t, events[0].RequestId.String(), first.Items[0].Metadata.ID)
			require.NotEmpty(t, first.Metadata.Continue)
			next := "continue=" + url.QueryEscape(first.Metadata.Continue)
			second := list(next, broad)
			require.Len(t, second.Items, 1)
			require.Equal(t, events[1].RequestId.String(), second.Items[0].Metadata.ID)
			require.NotEmpty(t, second.Metadata.Continue)

			// Overriding limit=2 on page 2 returns events[1] and events[2], and
			// omitting limit on page 3 defaults back to original limit=1 (events[3]).
			overridden := list(next+"&limit=2", broad)
			require.Len(t, overridden.Items, 2)
			require.Equal(t, events[1].RequestId.String(), overridden.Items[0].Metadata.ID)
			require.Equal(t, events[2].RequestId.String(), overridden.Items[1].Metadata.ID)
			require.NotEmpty(t, overridden.Metadata.Continue)

			finalPage := list("continue="+url.QueryEscape(overridden.Metadata.Continue), broad)
			require.Len(t, finalPage.Items, 1)
			require.Equal(t, events[3].RequestId.String(), finalPage.Items[0].Metadata.ID)
			require.Empty(t, finalPage.Metadata.Continue)

			// Continuing from second with limit=2 also exhausts events[2..3].
			rest := list("continue="+url.QueryEscape(second.Metadata.Continue)+"&limit=2", broad)
			require.Len(t, rest.Items, 2)
			require.Equal(t, events[2].RequestId.String(), rest.Items[0].Metadata.ID)
			require.Equal(t, events[3].RequestId.String(), rest.Items[1].Metadata.ID)
			require.Empty(t, rest.Metadata.Continue)

			// Legacy cursor parameter is not a functioning alias and starts from page 1.
			ignoredCursor := list("limit=1&cursor="+url.QueryEscape(first.Metadata.Continue), broad)
			require.Len(t, ignoredCursor.Items, 1)
			require.Equal(t, first.Items[0].Metadata.ID, ignoredCursor.Items[0].Metadata.ID)

			// A fresh query must intersect the requested namespace with the narrower JWT.
			fresh := list("limit=1&namespace=root.**", narrow)
			require.Len(t, fresh.Items, 1)
			require.Equal(t, events[0].RequestId.String(), fresh.Items[0].Metadata.ID)
			require.Empty(t, fresh.Metadata.Continue)

			// A disjoint namespace returns an empty page without building another query.
			disjoint := list("limit=1&namespace=root.private", narrow)
			require.Empty(t, disjoint.Items)
			require.Empty(t, disjoint.Metadata.Continue)
			require.Nil(t, disjoint.Metadata.Total)

			// A two-letter child has the same suffix length as ".**". Its exact
			// grant must never select the events in the parent namespace.
			child := aschema.PermissionsSingle("root.private.ab", "request-events", "list")
			parent := list("limit=1&namespace=root.private", child)
			require.Empty(t, parent.Items)
			require.Empty(t, parent.Metadata.Continue)

			// Reject malformed matchers before treating them as a disjoint query.
			invalid := getListWithScope(t, tu.Gin, tu.AuthUtil, path+"namespace=invalid", narrow)
			require.Equal(t, http.StatusBadRequest, invalid.Code)

			// The stale token must return 410 Gone before exposing any items or metadata.
			w := getListWithScope(t, tu.Gin, tu.AuthUtil, path+next, narrow)
			require.Equal(t, http.StatusGone, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), `"items"`)
			require.NotContains(t, w.Body.String(), `"continue"`)
			require.NotContains(t, w.Body.String(), `"total"`)
		})

		t.Run("bad cursor", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events?continue=some-cursor",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			cursorError := errors.New("bad cursor")
			b := mock.MockListRequestBuilderExecutor{
				FromCursorError: cursorError, // This is duplicative as it's not actually using the internal from cursor method.
			}

			tu.MockRetriever.EXPECT().
				ListRequestsFromCursor(gomock.Any(), "some-cursor").
				Return(&b, cursorError)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "invalid continue token")
		})
	})

	t.Run("get", func(t *testing.T) {
		tu := setup(t, nil)
		testId := apid.MustParse("req_test550e8400abcde")
		otherId := apid.MustParse("req_test660e8400abcde")

		t.Run("unauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/metrics/request-events/"+testId.String(), nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "get"), // Wrong resource
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("allowed with matching resource id permission", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingleWithResourceIds("root.**", "request-events", "get", testId.String()),
			)
			require.NoError(t, err)

			entry := &app_metrics.FullLog{
				Id:        testId,
				Namespace: "root",
				Timestamp: time.Now().UTC(),
			}

			tu.MockRetriever.EXPECT().
				GetFullLog(gomock.Any(), testId).
				Return(entry, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
		})

		t.Run("forbidden with non-matching resource id permission", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingleWithResourceIds("root.**", "request-events", "get", otherId.String()),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("not found", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "get"),
			)
			require.NoError(t, err)

			tu.MockRetriever.EXPECT().
				GetFullLog(gomock.Any(), testId).
				Return(nil, app_metrics.ErrNotFound)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
		})

		t.Run("valid", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "get"),
			)
			require.NoError(t, err)

			entry := &app_metrics.FullLog{
				Id:        testId,
				Namespace: "root",
				Timestamp: time.Now().UTC(),
				Full:      true,
				Request: app_metrics.FullLogRequest{
					URL:     "https://api.example.com/items?api_key=secret",
					Headers: map[string][]string{"Authorization": {"Bearer secret"}},
					Body:    []byte("secret request body"),
				},
				Response: app_metrics.FullLogResponse{
					Headers: map[string][]string{"Set-Cookie": {"session=secret"}},
					Body:    []byte("secret response body"),
				},
			}

			tu.MockRetriever.EXPECT().
				GetFullLog(gomock.Any(), testId).
				Return(entry, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "true", w.Header().Get(apserde.RedactedHeader))
			require.NotContains(t, w.Body.String(), "Bearer secret")

			var response sapi.RequestEventJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, testId.String(), response.Metadata.ID)
			require.NotNil(t, response.Spec.Capture)
			// A fully loaded read reports the loaded capture state.
			require.NotNil(t, response.Status)
			require.Equal(t, sapi.RequestEventCaptureStateLoaded, response.Status.CaptureState)
			require.Empty(t, response.Status.Message)
		})

		t.Run("valid with secret replay", func(t *testing.T) {
			w := httptest.NewRecorder()
			permissions := append(
				aschema.PermissionsSingle("root.**", "request-events", "get"),
				aschema.PermissionsSingle("root.**", apserde.SecretResource, apserde.SecretReplayVerb)...,
			)
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events/"+testId.String(),
				nil,
				"root",
				"some-actor",
				permissions,
			)
			require.NoError(t, err)

			entry := &app_metrics.FullLog{
				Id:        testId,
				Namespace: "root",
				Timestamp: time.Now().UTC(),
				Full:      true,
				Request: app_metrics.FullLogRequest{
					URL:     "https://api.example.com/items?api_key=secret",
					Headers: map[string][]string{"Authorization": {"Bearer secret"}},
				},
			}

			tu.MockRetriever.EXPECT().
				GetFullLog(gomock.Any(), testId).
				Return(entry, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			require.Empty(t, w.Header().Get(apserde.RedactedHeader))
			require.Contains(t, w.Body.String(), "Bearer secret")
			require.Contains(t, w.Body.String(), "api_key=secret")
		})

		// degradedEntry mimics StorageService.GetFullLog when the record loads
		// but the blob does not: summary fields only, no captured details.
		degradedEntry := func(state app_metrics.CaptureLoadState) *app_metrics.FullLog {
			record := &app_metrics.LogRecord{
				RequestId:           testId,
				Namespace:           "root",
				Timestamp:           time.Now().UTC(),
				Method:              "GET",
				Scheme:              "https",
				Host:                "api.example.com",
				Path:                "/items",
				ResponseStatusCode:  http.StatusOK,
				FullRequestRecorded: true,
			}
			entry := app_metrics.NewFullLogFromRecord(record)
			entry.Record = record
			entry.CaptureLoadState = state
			return entry
		}

		for _, tc := range []struct {
			name      string
			state     app_metrics.CaptureLoadState
			wantState sapi.RequestEventCaptureState
		}{
			{"blob unavailable returns summary", app_metrics.CaptureLoadStateUnavailable, sapi.RequestEventCaptureStateUnavailable},
			{"blob missing returns summary", app_metrics.CaptureLoadStateMissing, sapi.RequestEventCaptureStateMissing},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/metrics/request-events/"+testId.String(),
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "request-events", "get"),
				)
				require.NoError(t, err)

				// Storage returns the record summary with a degraded capture state.
				tu.MockRetriever.EXPECT().
					GetFullLog(gomock.Any(), testId).
					Return(degradedEntry(tc.state), nil)

				tu.Gin.ServeHTTP(w, req)

				// The read succeeds rather than failing the whole request.
				require.Equal(t, http.StatusOK, w.Code)

				var response sapi.RequestEventJson
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))

				// Summary metadata from the record is present; captured details are not.
				require.Equal(t, testId.String(), response.Metadata.ID)
				require.Equal(t, "GET", response.Spec.Request.Method)
				require.Equal(t, "/items", response.Spec.Request.Path)
				require.Equal(t, http.StatusOK, response.Spec.Response.StatusCode)
				require.Nil(t, response.Spec.Capture)

				// Status explains the degradation without leaking storage internals.
				require.NotNil(t, response.Status)
				require.Equal(t, tc.wantState, response.Status.CaptureState)
				require.NotEmpty(t, response.Status.Message)
			})
		}
	})

	t.Run("list with label_selector", func(t *testing.T) {
		tu := setup(t, nil)

		t.Run("passes label_selector to builder", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events?labelSelector=env%3Dprod%2Cteam%3Dapi",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
							Labels:             database.Labels{"env": "prod", "team": "api"},
						},
					},
				},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.ListRequestEventsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, id.String(), resp.Items[0].Metadata.ID)

			// Verify the label_selector was passed to the builder
			require.NotNil(t, b.LabelSelector)
			require.Equal(t, "env=prod,team=api", *b.LabelSelector)
		})

		t.Run("results include labels in JSON response", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
							Labels:             database.Labels{"env": "prod", "region": "us-east"},
						},
					},
				},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			// Verify labels are present in the JSON response
			var raw map[string]interface{}
			err = json.Unmarshal(w.Body.Bytes(), &raw)
			require.NoError(t, err)

			items := raw["items"].([]interface{})
			require.Len(t, items, 1)

			item := items[0].(map[string]interface{})
			metadata := item["metadata"].(map[string]interface{})
			labels := metadata["labels"].(map[string]interface{})
			require.Equal(t, "prod", labels["env"])
			require.Equal(t, "us-east", labels["region"])
		})

		t.Run("results without labels omit labels from JSON", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "request-events", "list"),
			)
			require.NoError(t, err)

			id := apid.MustParse("req_test550e8400abcde")
			b := mock.MockListRequestBuilderExecutor{
				ReturnResults: pagination.PageResult[*app_metrics.LogRecord]{
					Results: []*app_metrics.LogRecord{
						{
							Namespace:          "root",
							Type:               httpf.RequestTypeProxy,
							RequestId:          id,
							Method:             "GET",
							Path:               "/api/test",
							ResponseStatusCode: 200,
						},
					},
				},
			}

			tu.MockRetriever.EXPECT().
				NewListRequestsBuilder().
				Return(&b)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			// Verify labels key is omitted when nil
			var raw map[string]interface{}
			err = json.Unmarshal(w.Body.Bytes(), &raw)
			require.NoError(t, err)

			items := raw["items"].([]interface{})
			require.Len(t, items, 1)

			item := items[0].(map[string]interface{})
			metadata := item["metadata"].(map[string]interface{})
			_, hasLabels := metadata["labels"]
			require.False(t, hasLabels, "labels should be omitted from JSON when nil")
		})
	})

	t.Run("query metrics", func(t *testing.T) {
		tu := setup(t, nil)
		start := time.Date(2026, 5, 25, 12, 0, 0, 0, time.UTC)
		end := start.Add(time.Hour)

		newMetricsRequest := func(t *testing.T, body string, permissions []aschema.Permission) *http.Request {
			t.Helper()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/metrics/query",
				bytes.NewBufferString(body),
				"root",
				"some-actor",
				permissions,
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			return req
		}

		validBody := func(overrides map[string]any) string {
			body := map[string]any{
				"range": map[string]any{
					"start": start.Format(time.RFC3339),
					"end":   end.Format(time.RFC3339),
					"step":  "15m",
				},
				"namespace":     "root.tenant.**",
				"labelSelector": "env=prod",
				"queries": []map[string]any{
					{
						"refId":       "requests",
						"metric":      "request_events",
						"aggregation": "count",
						"groupBy":     []string{"method"},
					},
				},
			}
			for k, v := range overrides {
				body[k] = v
			}
			data, err := json.Marshal(body)
			require.NoError(t, err)
			return string(data)
		}

		t.Run("unauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPost, "/metrics/query", bytes.NewBufferString("{}"))
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newMetricsRequest(t, validBody(nil), aschema.PermissionsSingle("root.**", "connectors", "list"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("request event list permission cannot query metrics", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newMetricsRequest(t, validBody(nil), aschema.PermissionsSingle("root.**", "request-events", "list"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("executes request event query", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newMetricsRequest(t, validBody(nil), aschema.PermissionsSingle("root.**", "app-metrics", "query"))

			tu.MockRetriever.EXPECT().
				QueryRequestEventMetrics(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ interface{}, queries []app_metrics.RequestEventMetricsQuery) ([]app_metrics.RequestEventMetricSeries, error) {
					require.Len(t, queries, 1)
					require.Equal(t, "requests", queries[0].RefID)
					require.Equal(t, app_metrics.RequestEventMetricCount, queries[0].Metric)
					require.Equal(t, start, queries[0].Start)
					require.Equal(t, end, queries[0].End)
					require.Equal(t, 15*time.Minute, queries[0].Step)
					require.Equal(t, []string{"root.tenant.**"}, queries[0].NamespaceMatchers)
					require.Equal(t, "env=prod", queries[0].LabelSelector)
					require.Equal(t, []app_metrics.RequestEventGroupBy{app_metrics.RequestEventGroupByMethod}, queries[0].GroupBy)
					return []app_metrics.RequestEventMetricSeries{
						{
							RefID:  "requests",
							Labels: map[string]string{"method": "GET"},
							Points: []app_metrics.RequestEventMetricPoint{{Timestamp: start, Value: 3}},
						},
					}, nil
				})

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.MetricsQueryResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Series, 1)
			require.Equal(t, "requests", resp.Series[0].RefID)
			require.Equal(t, "request_events", resp.Series[0].Metric)
			require.Equal(t, "count", resp.Series[0].Aggregation)
			require.Equal(t, map[string]string{"method": "GET"}, resp.Series[0].Labels)
			require.Equal(t, 3.0, resp.Series[0].Points[0].Value)
		})

		t.Run("executes resource query", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newMetricsRequest(t, validBody(map[string]any{"queries": []map[string]any{
				{
					"refId":       "connections",
					"metric":      "resources.connections",
					"aggregation": "count",
					"groupBy":     []string{"state", "health_state"},
				},
			}}), aschema.PermissionsSingle("root.**", "app-metrics", "query"))

			tu.MockRetriever.EXPECT().
				QueryResourceMetrics(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ interface{}, queries []app_metrics.ResourceMetricsQuery) ([]app_metrics.ResourceMetricSeries, error) {
					require.Len(t, queries, 1)
					require.Equal(t, "connections", queries[0].RefID)
					require.Equal(t, app_metrics.ResourceMetricConnectionsCount, queries[0].Metric)
					require.Equal(t, start, queries[0].Start)
					require.Equal(t, end, queries[0].End)
					require.Equal(t, 15*time.Minute, queries[0].Step)
					require.Equal(t, []string{"root.tenant.**"}, queries[0].NamespaceMatchers)
					require.Equal(t, "env=prod", queries[0].LabelSelector)
					require.Equal(t, []app_metrics.ResourceGroupBy{app_metrics.ResourceGroupByState, app_metrics.ResourceGroupByHealthState}, queries[0].GroupBy)
					return []app_metrics.ResourceMetricSeries{
						{
							RefID:  "connections",
							Labels: map[string]string{"state": "configured", "health_state": "healthy"},
							Points: []app_metrics.ResourceMetricPoint{{Timestamp: start, Value: 2}},
						},
					}, nil
				})

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.MetricsQueryResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Series, 1)
			require.Equal(t, "connections", resp.Series[0].RefID)
			require.Equal(t, "resources.connections", resp.Series[0].Metric)
			require.Equal(t, "count", resp.Series[0].Aggregation)
			require.Equal(t, map[string]string{"state": "configured", "health_state": "healthy"}, resp.Series[0].Labels)
			require.Equal(t, 2.0, resp.Series[0].Points[0].Value)
		})

		t.Run("namespace is constrained by actor permissions", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newMetricsRequest(t, validBody(map[string]any{"namespace": "root.**"}), aschema.PermissionsSingle("root.tenant.**", "app-metrics", "query"))

			tu.MockRetriever.EXPECT().
				QueryRequestEventMetrics(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ interface{}, queries []app_metrics.RequestEventMetricsQuery) ([]app_metrics.RequestEventMetricSeries, error) {
					require.Equal(t, []string{"root.tenant.**"}, queries[0].NamespaceMatchers)
					return nil, nil
				})

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
		})

		invalidCases := []struct {
			name string
			body string
		}{
			{
				name: "invalid range",
				body: validBody(map[string]any{"range": map[string]any{
					"start": end.Format(time.RFC3339),
					"end":   start.Format(time.RFC3339),
					"step":  "15m",
				}}),
			},
			{
				name: "invalid step",
				body: validBody(map[string]any{"range": map[string]any{
					"start": start.Format(time.RFC3339),
					"end":   end.Format(time.RFC3339),
					"step":  "0m",
				}}),
			},
			{name: "invalid namespace", body: validBody(map[string]any{"namespace": "bad"})},
			{name: "invalid label selector", body: validBody(map[string]any{"labelSelector": "bad key=value"})},
			{name: "invalid metric", body: validBody(map[string]any{"queries": []map[string]any{{"refId": "x", "metric": "nope", "aggregation": "count"}}})},
			{name: "invalid aggregation", body: validBody(map[string]any{"queries": []map[string]any{{"refId": "x", "metric": "request_events", "aggregation": "avg"}}})},
			{name: "invalid groupBy", body: validBody(map[string]any{"queries": []map[string]any{{"refId": "x", "metric": "request_events", "aggregation": "count", "groupBy": []string{"path"}}}})},
			{name: "invalid resource groupBy", body: validBody(map[string]any{"queries": []map[string]any{{"refId": "x", "metric": "resources.actors", "aggregation": "count", "groupBy": []string{"state"}}}})},
			{name: "empty queries", body: validBody(map[string]any{"queries": []map[string]any{}})},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				w := httptest.NewRecorder()
				req := newMetricsRequest(t, tc.body, aschema.PermissionsSingle("root.**", "app-metrics", "query"))

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})
		}
	})

	t.Run("metrics schema", func(t *testing.T) {
		tu := setup(t, nil)

		newSchemaRequest := func(t *testing.T, permissions []aschema.Permission) *http.Request {
			t.Helper()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/schema",
				nil,
				"root",
				"some-actor",
				permissions,
			)
			require.NoError(t, err)
			return req
		}

		t.Run("unauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/metrics/schema", nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden without schema permission", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newSchemaRequest(t, aschema.PermissionsSingle("root.**", "app-metrics", "query"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("returns supported metrics", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newSchemaRequest(t, aschema.PermissionsSingle("root.**", "app-metrics", "schema"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp sapi.MetricsSchemaResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Contains(t, resp.Metrics, sapi.MetricsSchemaMetricJson{
				Metric:       "request_events.duration_ms",
				Kind:         "gauge",
				Aggregations: []string{"avg", "p95"},
				GroupBy:      []string{"type", "method", "response_status_code", "response_source", "connector_id"},
			})
			require.Contains(t, resp.Metrics, sapi.MetricsSchemaMetricJson{
				Metric:       "resources.connections",
				Kind:         "gauge",
				Aggregations: []string{"count"},
				GroupBy:      []string{"state", "health_state", "connector_id", "connector_generation"},
			})
		})

		t.Run("aggregate-only permissions cannot list request events", func(t *testing.T) {
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/metrics/request-events",
				nil,
				"root",
				"some-actor",
				[]aschema.Permission{
					{Namespace: "root.**", Resources: []string{"app-metrics"}, Verbs: []string{"schema", "query"}},
				},
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})
	})
}
