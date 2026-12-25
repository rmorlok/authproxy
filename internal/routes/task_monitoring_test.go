package routes

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq/mock"
	auth2 "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	"github.com/stretchr/testify/require"
)

func TestTaskMonitoringRoutes(t *testing.T) {
	type TestSetup struct {
		Gin           *gin.Engine
		AuthUtil      *auth2.AuthTestUtil
		MockInspector *mock.MockInspector
	}

	setup := func(t *testing.T, cfg config.C) *TestSetup {
		ctrl := gomock.NewController(t)
		cfg, db := database.MustApplyBlankTestDbConfig(t, cfg)
		cfg, auth, authUtil := auth2.TestAuthServiceWithDb(sconfig.ServiceIdApi, cfg, db)

		inspector := mock.NewMockInspector(ctrl)
		routes := NewTaskMonitoringRoutes(cfg, auth, inspector, pagination.NewRandomCursorEncryptor())

		r := apgin.ForTest(nil)
		routes.Register(r)

		return &TestSetup{
			Gin:           r,
			AuthUtil:      authUtil,
			MockInspector: inspector,
		}
	}

	t.Run("listQueues", func(t *testing.T) {
		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodGet, "/task-monitoring/queues", nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "list"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				Queues().
				Return([]string{"default"}, nil)

			tu.MockInspector.EXPECT().
				GetQueueInfo("default").
				Return(&asynq.QueueInfo{
					Queue:     "default",
					Pending:   5,
					Active:    2,
					Scheduled: 1,
					Retry:     0,
					Archived:  3,
					Completed: 10,
					Paused:    false,
					Timestamp: time.Now().UTC(),
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ListTaskQueuesResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, "default", resp.Items[0].Metadata.ID)
			require.Equal(t, 5, resp.Items[0].Status.Pending)
			require.Equal(t, 2, resp.Items[0].Status.Active)
		})

		t.Run("inspector error", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				Queues().
				Return(nil, errors.New("redis error"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusInternalServerError, w.Code)
		})
	})

	t.Run("getQueueInfo", func(t *testing.T) {
		t.Run("success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "get"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				GetQueueInfo("default").
				Return(&asynq.QueueInfo{
					Queue:     "default",
					Pending:   3,
					Paused:    true,
					Timestamp: time.Now().UTC(),
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, "default", resp.Metadata.ID)
			require.Equal(t, 3, resp.Status.Pending)
			require.True(t, resp.Status.Paused)
		})
	})

	t.Run("getQueueHistory", func(t *testing.T) {
		t.Run("success default days", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/history",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "get"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				History("default", 30).
				Return([]*asynq.DailyStats{
					{Queue: "default", Processed: 100, Failed: 5, Date: time.Now().UTC()},
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueHistoryJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, "default", resp.Metadata.ID)
			require.Equal(t, 30, resp.Spec.Days)
			require.Len(t, resp.Status.Items, 1)
			require.Equal(t, 100, resp.Status.Items[0].Processed)
			require.Equal(t, 5, resp.Status.Items[0].Failed)
		})

		t.Run("custom days", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/history?days=7",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "get"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				History("default", 7).
				Return([]*asynq.DailyStats{}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)
		})

		t.Run("invalid days", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/history?days=abc",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "get"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})
	})

	t.Run("listTasksByState", func(t *testing.T) {
		t.Run("pending tasks", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/tasks/pending",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{
					{
						ID:       "task-1",
						Queue:    "default",
						Type:     "email:send",
						Payload:  []byte(`{"to":"user@example.com"}`),
						State:    asynq.TaskStatePending,
						MaxRetry: 3,
						Retried:  0,
					},
				}, nil)

			tu.MockInspector.EXPECT().
				GetQueueInfo("default").
				Return(&asynq.QueueInfo{
					Queue:     "default",
					Pending:   1,
					Timestamp: time.Now().UTC(),
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ListTaskExecutionsResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, "task-1", resp.Items[0].Metadata.ID)
			require.Equal(t, "email:send", resp.Items[0].Spec.Type)
			require.Equal(t, "pending", resp.Items[0].Status.State)
			require.Equal(t, `{"to":"user@example.com"}`, resp.Items[0].Spec.Payload)
			require.Empty(t, resp.Metadata.Continue, "cursor should be empty when no more pages")
		})

		t.Run("pending tasks with more pages", func(t *testing.T) {
			tu := setup(t, nil)
			const path = "/task-monitoring/queues/default/tasks/pending"

			// Only the initial request and the matching continuation may reach the inspector.
			tu.MockInspector.EXPECT().
				ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{
					{
						ID:       "task-1",
						Queue:    "default",
						Type:     "email:send",
						Payload:  []byte(`{}`),
						State:    asynq.TaskStatePending,
						MaxRetry: 3,
					},
				}, nil)

			tu.MockInspector.EXPECT().
				GetQueueInfo("default").
				Return(&asynq.QueueInfo{
					Queue:     "default",
					Pending:   2,
					Timestamp: time.Now().UTC(),
				}, nil).Times(2)

			// Get a real cursor under the original grant.
			all := aschema.AllPermissions()
			w := getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?limit=1", all)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Len(t, resp.Items, 1)
			require.NotEmpty(t, resp.Metadata.Continue, "cursor should be present when more pages exist")

			// Legacy cursor parameter is ignored and fetches page 1 instead of advancing.
			tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{{ID: "task-1", Queue: "default", State: asynq.TaskStatePending}}, nil)
			tu.MockInspector.EXPECT().GetQueueInfo("default").
				Return(&asynq.QueueInfo{Queue: "default", Pending: 2, Timestamp: time.Now().UTC()}, nil)
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?limit=1&cursor="+url.QueryEscape(resp.Metadata.Continue), all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var ignoredCursor schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &ignoredCursor))
			require.Len(t, ignoredCursor.Items, 1)
			require.Equal(t, "task-1", ignoredCursor.Items[0].Metadata.ID)

			// An invalid continue token is rejected before hitting the inspector.
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?continue=invalid-token", all)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), "invalid continue token")

			// The new token with narrower permissions gets 410 Gone (stale token).
			next := path + "?continue=" + url.QueryEscape(resp.Metadata.Continue)
			narrow := aschema.PermissionsSingle("root.**", "task_monitoring", "list")
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, next, narrow)
			require.Equal(t, http.StatusGone, w.Code, w.Body.String())

			// A renewed token with unchanged permissions can fetch the last task.
			tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{{ID: "task-2", Queue: "default", State: asynq.TaskStatePending}}, nil)
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, next, all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var last schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &last))
			require.Len(t, last.Items, 1)
			require.Equal(t, "task-2", last.Items[0].Metadata.ID)
			require.Empty(t, last.Metadata.Continue)
		})

		t.Run("pending tasks limit override and default back", func(t *testing.T) {
			tu := setup(t, nil)
			const path = "/task-monitoring/queues/default/tasks/pending"
			all := aschema.AllPermissions()

			// Four tasks total: page 1 (limit=1) -> task-1; page 2 (limit=2) ->
			// stitches page 1 (skip 1) + page 2 (take 1) -> task-2, task-3;
			// page 3 (no limit) -> defaults back to original limit=1 -> task-4.
			tu.MockInspector.EXPECT().GetQueueInfo("default").
				Return(&asynq.QueueInfo{Queue: "default", Pending: 4, Timestamp: time.Now().UTC()}, nil).Times(3)

			tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{{ID: "task-1", Queue: "default", State: asynq.TaskStatePending}}, nil)
			w := getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?limit=1", all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var p1 schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p1))
			require.Len(t, p1.Items, 1)
			require.Equal(t, "task-1", p1.Items[0].Metadata.ID)
			require.NotEmpty(t, p1.Metadata.Continue)

			// Offset=1, limit=2 stitches Asynq page 1 ([task-1, task-2]) and page 2 ([task-3, task-4]).
			gomock.InOrder(
				tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
					Return([]*asynq.TaskInfo{
						{ID: "task-1", Queue: "default", State: asynq.TaskStatePending},
						{ID: "task-2", Queue: "default", State: asynq.TaskStatePending},
					}, nil),
				tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
					Return([]*asynq.TaskInfo{
						{ID: "task-3", Queue: "default", State: asynq.TaskStatePending},
						{ID: "task-4", Queue: "default", State: asynq.TaskStatePending},
					}, nil),
			)
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?continue="+url.QueryEscape(p1.Metadata.Continue)+"&limit=2", all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var p2 schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p2))
			require.Len(t, p2.Items, 2)
			require.Equal(t, "task-2", p2.Items[0].Metadata.ID)
			require.Equal(t, "task-3", p2.Items[1].Metadata.ID)
			require.NotEmpty(t, p2.Metadata.Continue)

			// Omitting limit on page 3 defaults back to original limit=1 (offset=3 -> page 4, size 1).
			tu.MockInspector.EXPECT().ListPendingTasks("default", gomock.Any(), gomock.Any()).
				Return([]*asynq.TaskInfo{{ID: "task-4", Queue: "default", State: asynq.TaskStatePending}}, nil)
			w = getListWithScope(t, tu.Gin, tu.AuthUtil, path+"?continue="+url.QueryEscape(p2.Metadata.Continue), all)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var p3 schemaapi.ListTaskExecutionsResponseJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &p3))
			require.Len(t, p3.Items, 1)
			require.Equal(t, "task-4", p3.Items[0].Metadata.ID)
			require.Empty(t, p3.Metadata.Continue)
		})

		t.Run("invalid state", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/tasks/invalid",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("inspector error", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/tasks/active",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				ListActiveTasks("default", gomock.Any(), gomock.Any()).
				Return(nil, errors.New("redis error"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusInternalServerError, w.Code)
		})
	})

	t.Run("getTask", func(t *testing.T) {
		t.Run("success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/queues/default/tasks/pending/task-123",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "get"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				GetTaskInfo("default", "task-123").
				Return(&asynq.TaskInfo{
					ID:       "task-123",
					Queue:    "default",
					Type:     "email:send",
					Payload:  []byte(`{"to":"test@example.com"}`),
					State:    asynq.TaskStatePending,
					MaxRetry: 5,
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskExecutionJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, "task-123", resp.Metadata.ID)
			require.Equal(t, "email:send", resp.Spec.Type)
		})
	})

	t.Run("listServers", func(t *testing.T) {
		t.Run("success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/servers",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				Servers().
				Return([]*asynq.ServerInfo{
					{
						ID:          "server-1",
						Host:        "localhost",
						PID:         1234,
						Concurrency: 10,
						Queues:      map[string]int{"default": 1},
						Status:      "active",
						Started:     time.Now().UTC(),
						ActiveWorkers: []*asynq.WorkerInfo{
							{
								TaskID:   "task-1",
								TaskType: "email:send",
								Queue:    "default",
								Started:  time.Now().UTC(),
								Deadline: time.Now().Add(time.Hour).UTC(),
							},
						},
					},
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ListTaskServersResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, "server-1", resp.Items[0].Metadata.ID)
			require.Equal(t, 10, resp.Items[0].Spec.Concurrency)
			require.Len(t, resp.Items[0].Status.ActiveWorkers, 1)
		})
	})

	t.Run("listSchedulerEntries", func(t *testing.T) {
		t.Run("success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet,
				"/task-monitoring/scheduler-entries",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				SchedulerEntries().
				Return([]*asynq.SchedulerEntry{
					{
						ID:   "entry-1",
						Spec: "*/5 * * * *",
						Task: asynq.NewTask("probe:check", nil),
						Next: time.Now().Add(5 * time.Minute).UTC(),
						Prev: time.Now().Add(-5 * time.Minute).UTC(),
					},
				}, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ListTaskSchedulesResponseJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Len(t, resp.Items, 1)
			require.Equal(t, "entry-1", resp.Items[0].Metadata.ID)
			require.Equal(t, "*/5 * * * *", resp.Items[0].Spec.Schedule)
			require.Equal(t, "probe:check", resp.Items[0].Spec.TaskType)
		})
	})

	t.Run("manage endpoints", func(t *testing.T) {
		t.Run("runTask success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/tasks/task-1/_run",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				RunTask("default", "task-1").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskExecutionActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskExecutionRunActionKind, resp.Kind)
			require.Equal(t, "task-1", resp.Metadata.Target.ID)
			require.Equal(t, "default", resp.Spec.Queue)
			require.True(t, resp.Status.Succeeded)
		})

		t.Run("runTask error", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/tasks/task-1/_run",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				RunTask("default", "task-1").
				Return(errors.New("task not found"))

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusInternalServerError, w.Code)
		})

		t.Run("runTask forbidden with list verb", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/tasks/task-1/_run",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "list"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("archiveTask success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/tasks/task-1/_archive",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				ArchiveTask("default", "task-1").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskExecutionActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskExecutionArchiveActionKind, resp.Kind)
		})

		t.Run("cancelTask success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/tasks/task-1/_cancel",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				CancelProcessing("task-1").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskExecutionActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskExecutionCancelActionKind, resp.Kind)
		})

		t.Run("deleteTask success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodDelete,
				"/task-monitoring/queues/default/tasks/task-1",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				DeleteTask("default", "task-1").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskExecutionActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskExecutionDeleteActionKind, resp.Kind)
		})

		t.Run("pauseQueue success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/_pause",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				PauseQueue("default").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskQueuePauseActionKind, resp.Kind)
		})

		t.Run("unpauseQueue success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/_unpause",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				UnpauseQueue("default").
				Return(nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.TaskQueueUnpauseActionKind, resp.Kind)
		})

		t.Run("runAllArchivedTasks success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/archived/_runAll",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				RunAllArchivedTasks("default").
				Return(5, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, schemaapi.TaskQueueRunAllActionKind, resp.Kind)
			require.Equal(t, "archived", resp.Spec.State)
			require.Equal(t, 5, resp.Status.AffectedCount)
		})

		t.Run("runAllRetryTasks success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/task-monitoring/queues/default/retry/_runAll",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				RunAllRetryTasks("default").
				Return(3, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, schemaapi.TaskQueueRunAllActionKind, resp.Kind)
			require.Equal(t, "retry", resp.Spec.State)
			require.Equal(t, 3, resp.Status.AffectedCount)
		})

		t.Run("deleteAllArchivedTasks success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodDelete,
				"/task-monitoring/queues/default/archived",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				DeleteAllArchivedTasks("default").
				Return(7, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, schemaapi.TaskQueueDeleteAllActionKind, resp.Kind)
			require.Equal(t, "archived", resp.Spec.State)
			require.Equal(t, 7, resp.Status.AffectedCount)
		})

		t.Run("deleteAllCompletedTasks success", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodDelete,
				"/task-monitoring/queues/default/completed",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "task_monitoring", "manage"),
			)
			require.NoError(t, err)

			tu.MockInspector.EXPECT().
				DeleteAllCompletedTasks("default").
				Return(12, nil)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.TaskQueueActionJson
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, schemaapi.TaskQueueDeleteAllActionKind, resp.Kind)
			require.Equal(t, "completed", resp.Spec.State)
			require.Equal(t, 12, resp.Status.AffectedCount)
		})
	})
}
