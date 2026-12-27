package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rmorlok/authproxy/internal/test_utils/connectorfixture"

	wfcore "github.com/cschleiden/go-workflows/core"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/redis/go-redis/v9"
	asynqmock "github.com/rmorlok/authproxy/internal/apasynq/mock"
	auth2 "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/apredis/mock"
	"github.com/rmorlok/authproxy/internal/config"
	"github.com/rmorlok/authproxy/internal/core"
	connIface "github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encrypt"
	httpf2 "github.com/rmorlok/authproxy/internal/httpf"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	cschema "github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	smeta "github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/tasks"
	"github.com/rmorlok/authproxy/internal/test_utils"
	"github.com/rmorlok/authproxy/internal/util"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

func connectorCreateRequest(namespace string, definition cschema.ConnectorDefinition) cschema.Connector {
	resource := cschema.NewConnector()
	resource.Metadata.Namespace = namespace
	resource.Spec.Definition = definition
	return *resource
}

func connectorDefinitionPatch(definition *cschema.ConnectorDefinition) cschema.ConnectorPatch {
	patch := cschema.NewConnectorPatch()
	patch.Spec.Definition = definition
	return *patch
}

func connectorNamePatch(name string) cschema.ConnectorPatch {
	patch := cschema.NewConnectorPatch()
	value := common.ResourceName(name)
	patch.Metadata.Name = &value
	return *patch
}

func connectorLifecycleRequest(
	kind smeta.Kind,
	connectorID string,
	timeoutSeconds *int64,
) schemaapi.ConnectorLifecycleAction {
	return schemaapi.NewConnectorLifecycleRequest(
		kind,
		connectorActionTarget(apid.MustParse(connectorID), 0),
		schemaapi.ConnectorLifecycleSpec{TimeoutSeconds: timeoutSeconds},
	)
}

func connectorForceStateRequest(
	connectorID string,
	generation uint64,
	state cschema.ConnectorReleaseState,
) schemaapi.ConnectorForceStateAction {
	return schemaapi.NewConnectorForceStateRequest(
		connectorActionTarget(apid.MustParse(connectorID), generation),
		state,
	)
}

type fakeConnectorLifecycleCore struct {
	connIface.C
	disconnectOpts []connIface.ConnectorLifecycleOptions
	archiveOpts    []connIface.ConnectorLifecycleOptions
}

type connectorRoutesTestSetup struct {
	Gin           *gin.Engine
	Cfg           config.C
	AuthUtil      *auth2.AuthTestUtil
	Encrypt       encrypt.E
	LifecycleCore *fakeConnectorLifecycleCore
	Workflow      *fakeTaskWorkflowClient
	Routes        *ConnectorsRoutes
}

func (f *fakeConnectorLifecycleCore) DisconnectConnectorConnections(
	_ context.Context,
	_ apid.ID,
	opts connIface.ConnectorLifecycleOptions,
) (*tasks.TaskInfo, error) {
	f.disconnectOpts = append(f.disconnectOpts, opts)
	return tasks.FromWorkflowInstance(&wflib.Instance{
		InstanceID:  fmt.Sprintf("workflow-disconnect-%d", len(f.disconnectOpts)),
		ExecutionID: fmt.Sprintf("workflow-execution-%d", len(f.disconnectOpts)),
	}, core.WorkflowNameDisconnectConnectorConnectionsV1, string(apworkflows.DefaultQueue)), nil
}

func (f *fakeConnectorLifecycleCore) ArchiveConnector(
	_ context.Context,
	_ apid.ID,
	opts connIface.ConnectorLifecycleOptions,
) (*tasks.TaskInfo, error) {
	f.archiveOpts = append(f.archiveOpts, opts)
	return tasks.FromWorkflowInstance(&wflib.Instance{
		InstanceID:  fmt.Sprintf("workflow-archive-%d", len(f.archiveOpts)),
		ExecutionID: fmt.Sprintf("workflow-execution-%d", len(f.archiveOpts)),
	}, core.WorkflowNameArchiveConnectorV1, string(apworkflows.DefaultQueue)), nil
}

func assertWorkflowTaskPolls(
	t *testing.T,
	tu *connectorRoutesTestSetup,
	taskID string,
	workflowName string,
	workflowInstanceID string,
	workflowExecutionID string,
) {
	t.Helper()

	taskInfo, err := tasks.FromSecureEncryptedString(context.Background(), tu.Encrypt, taskID)
	require.NoError(t, err)
	require.Equal(t, tasks.TrackedViaWorkflow, taskInfo.TrackedVia)
	require.Equal(t, workflowName, taskInfo.WorkflowName)
	require.Equal(t, workflowInstanceID, taskInfo.WorkflowInstanceId)
	require.Equal(t, workflowExecutionID, taskInfo.WorkflowExecutionId)
	require.NotEqual(t, apid.Nil, taskInfo.ActorId)

	w := httptest.NewRecorder()
	req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
		http.MethodGet,
		"/tasks/"+taskID,
		nil,
		"root",
		"some-actor",
		aschema.NoPermissions(),
	)
	require.NoError(t, err)

	tu.Gin.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var resp schemaapi.TaskJson
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, taskID, resp.Metadata.ID)
	require.Equal(t, workflowName, resp.Spec.Type)
	require.Equal(t, schemaapi.TaskStateActive, resp.Status.State)
	require.NotNil(t, tu.Workflow.requestedInstance)
	require.Equal(t, workflowInstanceID, tu.Workflow.requestedInstance.InstanceID)
	require.Equal(t, workflowExecutionID, tu.Workflow.requestedInstance.ExecutionID)
}

func redactionTestConnector() sconfig.ConnectorDefinition {
	return redactionTestConnectorWithSecret("client-secret")
}

func redactionTestConnectorWithSecret(secret string) sconfig.ConnectorDefinition {
	return sconfig.ConnectorDefinition{
		DisplayName: "Secret Connector",
		Description: "Connector with a client secret",
		Auth: &cschema.Auth{InnerVal: &cschema.AuthOAuth2{
			Type:         cschema.AuthTypeOAuth2,
			ClientId:     common.NewStringValueDirectInline("client-id"),
			ClientSecret: common.NewStringValueDirectInline(secret),
			Scopes:       []cschema.Scope{},
			Authorization: cschema.AuthOauth2Authorization{
				Endpoint: "https://auth.example.com/authorize",
			},
			Token: cschema.AuthOauth2Token{
				Endpoint: "https://auth.example.com/token",
			},
		}},
	}
}

func TestParseConnectorID(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gctx.Params = gin.Params{{Key: "id", Value: "cxr_test0000000000001"}}

		id, httpErr := parseConnectorID(gctx)
		require.Nil(t, httpErr)
		require.Equal(t, apid.MustParse("cxr_test0000000000001"), id)
	})

	t.Run("missing", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())

		id, httpErr := parseConnectorID(gctx)
		require.Equal(t, apid.Nil, id)
		require.NotNil(t, httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
		require.Equal(t, "id is required", httpErr.Error())
	})

	t.Run("invalid", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gctx.Params = gin.Params{{Key: "id", Value: "bad-connector"}}

		id, httpErr := parseConnectorID(gctx)
		require.Equal(t, apid.Nil, id)
		require.NotNil(t, httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
		require.Equal(t, "invalid id format", httpErr.Error())
	})
}

func TestParseConnectorGenerationID(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gctx.Params = gin.Params{
			{Key: "id", Value: "cxr_test0000000000001"},
			{Key: "generation", Value: "42"},
		}

		id, httpErr := parseConnectorGenerationID(gctx)
		require.Nil(t, httpErr)
		require.Equal(t, connectorGenerationID{
			ConnectorID: apid.MustParse("cxr_test0000000000001"),
			Generation:  42,
		}, id)
	})

	t.Run("missing generation", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gctx.Params = gin.Params{{Key: "id", Value: "cxr_test0000000000001"}}

		id, httpErr := parseConnectorGenerationID(gctx)
		require.Equal(t, connectorGenerationID{}, id)
		require.NotNil(t, httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
		require.Equal(t, "generation is required", httpErr.Error())
	})

	t.Run("invalid generation", func(t *testing.T) {
		gctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		gctx.Params = gin.Params{
			{Key: "id", Value: "cxr_test0000000000001"},
			{Key: "generation", Value: "latest"},
		}

		id, httpErr := parseConnectorGenerationID(gctx)
		require.Equal(t, connectorGenerationID{}, id)
		require.NotNil(t, httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
		require.Equal(t, "failed to parse generation as an integer", httpErr.Error())
	})
}

func TestConnectors(t *testing.T) {
	setup := func(t *testing.T, cfg config.C, resources ...sconfig.Connector) *connectorRoutesTestSetup {
		if cfg == nil {
			cfg = config.FromRoot(&sconfig.Root{})
		}

		root := cfg.GetRoot()
		if root == nil {
			panic("No root in config")
		}

		if len(resources) == 0 {
			resources = []sconfig.Connector{
				configuredConnectorResource(apid.MustParse("cxr_test0000000000001"), 0, "root", map[string]string{"type": "test-connector"}, cschema.ConnectorDefinition{
					DisplayName: "Test Connector",
				}),
				configuredConnectorResource(apid.MustParse("cxr_test2000000000002"), 0, "root.child", map[string]string{"type": "test-connector-2"}, cschema.ConnectorDefinition{
					DisplayName: "Test Connector 2",
				}),
			}
		}

		ctrl := gomock.NewController(t)
		ac := asynqmock.NewMockClient(ctrl)
		cfg, db := database.MustApplyBlankTestDbConfig(t, cfg)
		cfg, e := encrypt.NewTestEncryptService(cfg, db)
		cfg, auth, authUtil := auth2.TestAuthServiceWithDb(sconfig.ServiceIdApi, cfg, db)
		rs := mock.NewMockClient(ctrl)
		// Connector label changes record outbox changes, and each commit wakes
		// the relay over Redis pub/sub. No relay runs in these tests.
		rs.EXPECT().Publish(gomock.Any(), core.ResourceChangeWakeChannel, gomock.Any()).
			Return(redis.NewIntResult(0, nil)).AnyTimes()
		h := httpf2.CreateFactory(cfg, rs, nil, aplog.NewNoopLogger())
		c := core.NewCoreService(cfg, db, e, rs, h, ac, test_utils.NewTestLogger())
		require.NoError(t, c.Migrate(context.Background()))
		connectorfixture.Seed(t, db, e, resources...)
		lifecycleCore := &fakeConnectorLifecycleCore{C: c}
		workflowClient := &fakeTaskWorkflowClient{state: wfcore.WorkflowInstanceStateActive}

		cr := NewConnectorsRoutes(cfg, auth, lifecycleCore, e)
		tr := NewTaskRoutes(cfg, auth, e, asynqmock.NewMockInspector(ctrl), workflowClient)

		r := apgin.ForTest(nil)
		cr.Register(r)
		tr.Register(r)

		return &connectorRoutesTestSetup{
			Gin:           r,
			Cfg:           cfg,
			AuthUtil:      authUtil,
			Encrypt:       e,
			LifecycleCore: lifecycleCore,
			Workflow:      workflowClient,
			Routes:        cr,
		}
	}

	t.Run("route helpers", func(t *testing.T) {
		t.Run("load connector by id", func(t *testing.T) {
			tu := setup(t, nil)

			connector, err := tu.Routes.loadConnectorByID(context.Background(), apid.MustParse("cxr_test0000000000001"))
			require.NoError(t, err)
			require.Equal(t, apid.MustParse("cxr_test0000000000001"), connector.GetId())
		})

		t.Run("load connector by id not found", func(t *testing.T) {
			tu := setup(t, nil)

			connector, err := tu.Routes.loadConnectorByID(context.Background(), apid.MustParse("cxr_nonexistent00099"))
			require.Nil(t, connector)
			require.ErrorIs(t, err, core.ErrNotFound)
		})
	})

	t.Run("connector and generation state filters", func(t *testing.T) {
		// Both listings show active connectors with primary generations.
		tu := setup(t, nil)
		const generations = "/connectors/cxr_test0000000000001/generations"
		for _, tc := range []struct {
			path, verb, state string
			code, count       int
		}{
			{"/connectors", "list", "active", http.StatusOK, 2},
			{"/connectors", "list", "destroying", http.StatusOK, 0},
			{"/connectors", "list", "primary", http.StatusBadRequest, 0},
			{generations, "list/generations", "primary", http.StatusOK, 1},
			{generations, "list/generations", "active", http.StatusOK, 0},
			{generations, "list/generations", "destroying", http.StatusBadRequest, 0},
		} {
			t.Run(tc.verb+"/"+tc.state, func(t *testing.T) {
				// Each list applies its own meaning and allowed values for state.
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet, tc.path+"?state="+tc.state, nil, "root", "some-actor",
					aschema.PermissionsSingle("root.**", "connectors", tc.verb),
				)
				require.NoError(t, err)
				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, tc.code, w.Code, w.Body.String())
				if tc.code != http.StatusOK {
					return
				}

				// Both lists still return both observed states.
				var resp schemaapi.ListConnectorsResponseJson
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				require.Len(t, resp.Items, tc.count)
				for _, item := range resp.Items {
					require.NotNil(t, item.Status)
					require.Equal(t, cschema.ConnectorStateActive, item.Status.State)
					require.Equal(t, cschema.ConnectorReleaseStatePrimary, item.Status.Release.State)
				}
			})
		}
	})

	t.Run("connector lifecycle operations", func(t *testing.T) {
		t.Run("disconnect all unauthorized", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPost, "/connectors/cxr_test0000000000001/_disconnectAll", nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("archive malformed id", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/bad-connector/_archive",
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("disconnect all forbidden without lifecycle permission", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_disconnectAll",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "get"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("disconnect all forbidden with archive-only permission", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_disconnectAll",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "archive"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Empty(t, tu.LifecycleCore.disconnectOpts)
		})

		t.Run("archive forbidden with disconnect-all-only permission", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_archive",
				nil,
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "disconnect_all"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
			require.Empty(t, tu.LifecycleCore.archiveOpts)
		})

		t.Run("archive rejects invalid timeout", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_archive",
				util.JsonToReader(connectorLifecycleRequest(
					schemaapi.ConnectorArchiveActionKind,
					"cxr_test0000000000001",
					util.ToPtr(int64(0)),
				)),
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "archive"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Empty(t, tu.LifecycleCore.archiveOpts)
		})

		t.Run("disconnect all starts workflow task", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_disconnectAll",
				util.JsonToReader(connectorLifecycleRequest(
					schemaapi.ConnectorDisconnectAllActionKind,
					"cxr_test0000000000001",
					util.ToPtr(int64(600)),
				)),
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "disconnect_all"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ConnectorLifecycleAction
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.ConnectorDisconnectAllActionKind, resp.Kind)
			require.NotNil(t, resp.Status)
			require.NotEmpty(t, resp.Status.TaskID)
			require.Equal(t, "cxr_test0000000000001", resp.Metadata.Target.ID)
			require.Len(t, tu.LifecycleCore.disconnectOpts, 1)
			require.Equal(t, 600*time.Second, tu.LifecycleCore.disconnectOpts[0].Timeout)
			assertWorkflowTaskPolls(
				t,
				tu,
				resp.Status.TaskID,
				core.WorkflowNameDisconnectConnectorConnectionsV1,
				"workflow-disconnect-1",
				"workflow-execution-1",
			)
		})

		t.Run("archive starts workflow task with default timeout", func(t *testing.T) {
			tu := setup(t, nil)

			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_test0000000000001/_archive",
				util.JsonToReader(connectorLifecycleRequest(
					schemaapi.ConnectorArchiveActionKind,
					"cxr_test0000000000001",
					nil,
				)),
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "archive"),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp schemaapi.ConnectorLifecycleAction
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, schemaapi.ConnectorArchiveActionKind, resp.Kind)
			require.NotNil(t, resp.Status)
			require.NotEmpty(t, resp.Status.TaskID)
			require.Equal(t, "cxr_test0000000000001", resp.Metadata.Target.ID)
			require.Len(t, tu.LifecycleCore.archiveOpts, 1)
			require.Equal(t, 600*time.Second, tu.LifecycleCore.archiveOpts[0].Timeout)
			assertWorkflowTaskPolls(
				t,
				tu,
				resp.Status.TaskID,
				core.WorkflowNameArchiveConnectorV1,
				"workflow-archive-1",
				"workflow-execution-1",
			)
		})
	})

	t.Run("connectors", func(t *testing.T) {
		t.Run("get", func(t *testing.T) {
			tu := setup(t, nil)

			t.Run("unauthorized", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := http.NewRequest(http.MethodGet, "/connectors/test-connector", nil)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusUnauthorized, w.Code)
			})

			t.Run("malformed id", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, "/connectors/bad-connector", nil, "root", "some-actor", aschema.AllPermissions())
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})

			t.Run("invalid id", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, "/connectors/bad_notavalidid", nil, "root", "some-actor", aschema.AllPermissions())
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})

			t.Run("forbidden", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "actors", "get"), // Wrong resource
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusForbidden, w.Code)
			})

			t.Run("allowed with matching resource id permission", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingleWithResourceIds("root.**", "connectors", "get", "cxr_test0000000000001"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp cschema.Connector
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.GetId())
			})

			t.Run("forbidden with non-matching resource id permission", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingleWithResourceIds("root.**", "connectors", "get", "cxr_test2000000000002"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusForbidden, w.Code)
			})

			t.Run("allowed with multiple resource ids including target", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingleWithResourceIds("root.**", "connectors", "get", "cxr_test2000000000002", "cxr_test0000000000001"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)
			})

			t.Run("valid", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "get"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp cschema.Connector
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.GetId())
				require.Equal(t, "Test Connector", resp.Spec.Definition.DisplayName)
			})
		})

		t.Run("list", func(t *testing.T) {
			tu := setup(t, nil)

			t.Run("unauthorized", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := http.NewRequest(http.MethodGet, "/connectors", nil)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusUnauthorized, w.Code)
			})

			t.Run("forbidden", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors?orderBy=id%20asc",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "delete"), // Wrong verb
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusForbidden, w.Code)
			})

			t.Run("valid", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors?orderBy=id%20asc",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 2)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.Items[0].GetId())
				require.Equal(t, "Test Connector", resp.Items[0].Spec.Definition.DisplayName)
				require.Equal(t, apid.MustParse("cxr_test2000000000002"), resp.Items[1].GetId())
				require.Equal(t, "Test Connector 2", resp.Items[1].Spec.Definition.DisplayName)
			})

			t.Run("namespace filter", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors?orderBy=id%20asc&namespace=root.child",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.Equal(t, apid.MustParse("cxr_test2000000000002"), resp.Items[0].GetId())
				require.Equal(t, "Test Connector 2", resp.Items[0].Spec.Definition.DisplayName)
			})

			t.Run("permission constrained namespace dropdown", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors?orderBy=id%20asc",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.child.**", "connectors", "list"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.Equal(t, apid.MustParse("cxr_test2000000000002"), resp.Items[0].GetId())
			})

			t.Run("label filter", func(t *testing.T) {
				connectorId := apid.MustParse("cxr_test0000000000001")
				resources := []sconfig.Connector{
					configuredConnectorResource(apid.MustParse("cxr_test0000000000123"), 1, "root", map[string]string{"type": "test-connector", "env": "dev"}, cschema.ConnectorDefinition{
						DisplayName: "Test Connector",
					}),
					configuredConnectorResource(connectorId, 1, "root", map[string]string{"type": "test-connector", "env": "prod"}, cschema.ConnectorDefinition{
						DisplayName: "Test Connector",
					}),
				}
				tu := setup(t, nil, resources...)

				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors?labelSelector=env%3Dprod",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.Equal(t, connectorId, resp.Items[0].GetId())
				require.Equal(t, "prod", resp.Items[0].Metadata.Labels["env"])
			})
		})
	})

	t.Run("generations", func(t *testing.T) {
		t.Run("get", func(t *testing.T) {
			tu := setup(t, nil)

			t.Run("unauthorized", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := http.NewRequest(http.MethodGet, "/connectors/test-connector/generations/1", nil)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusUnauthorized, w.Code)
			})

			t.Run("malformed id", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, "/connectors/bad-connector/generations/1", nil, "root", "some-actor", aschema.AllPermissions())
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})

			t.Run("invalid id", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, "/connectors/bad_notavalidid/generations/1", nil, "root", "some-actor", aschema.AllPermissions())
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})

			t.Run("invalid generation", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(http.MethodGet, "/connectors/bad_notavalidid/generations/999", nil, "root", "some-actor", aschema.AllPermissions())
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
			})

			t.Run("forbidden", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "get"), // Wrong verb
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusForbidden, w.Code)
			})

			t.Run("allowed with matching resource id permission", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingleWithResourceIds("root.**", "connectors", "list/generations", "cxr_test0000000000001"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp cschema.Connector
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.GetId())
			})

			t.Run("forbidden with non-matching resource id permission", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingleWithResourceIds("root.**", "connectors", "list/generations", "cxr_test2000000000002"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusForbidden, w.Code)
			})

			t.Run("valid", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list/generations"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp cschema.Connector
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.GetId())
			})

			t.Run("redacts connector secrets by default", func(t *testing.T) {
				tu := setup(t, nil, []sconfig.Connector{
					configuredConnectorResource(apid.MustParse("cxr_test0000000000001"), 1, "root", nil, redactionTestConnector()),
				}...)

				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list/generations"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)
				require.Equal(t, "true", w.Header().Get("X-AuthProxy-Data-Redacted"))

				var raw map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
				spec := raw["spec"].(map[string]any)
				definition := spec["definition"].(map[string]any)
				auth := definition["auth"].(map[string]any)
				require.Equal(t, "*************", auth["clientSecret"])
			})

			t.Run("replays connector secrets with secret replay permission", func(t *testing.T) {
				tu := setup(t, nil, []sconfig.Connector{
					configuredConnectorResource(apid.MustParse("cxr_test0000000000001"), 1, "root", nil, redactionTestConnector()),
				}...)

				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations/1",
					nil,
					"root",
					"some-actor",
					[]aschema.Permission{
						{
							Namespace: "root.**",
							Resources: []string{"connectors"},
							Verbs:     []string{"list/generations"},
						},
						{
							Namespace: "root.**",
							Resources: []string{"secrets"},
							Verbs:     []string{"replay"},
						},
					},
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)
				require.Empty(t, w.Header().Get("X-AuthProxy-Data-Redacted"))

				var raw map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
				spec := raw["spec"].(map[string]any)
				definition := spec["definition"].(map[string]any)
				auth := definition["auth"].(map[string]any)
				require.Equal(t, "client-secret", auth["clientSecret"])
			})
		})

		t.Run("list", func(t *testing.T) {
			tu := setup(t, nil)

			t.Run("unauthorized", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := http.NewRequest(http.MethodGet, "/connectors/cxr_test0000000000001/generations", nil)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusUnauthorized, w.Code)
			})

			t.Run("valid", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations?orderBy=generation%20asc",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list/generations"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorGenerationsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.Equal(t, apid.MustParse("cxr_test0000000000001"), resp.Items[0].GetId())
			})

			t.Run("rejects legacy version sort field", func(t *testing.T) {
				w := httptest.NewRecorder()
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations?orderBy=version%20asc",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list/generations"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusBadRequest, w.Code)
				require.JSONEq(t, `{"error":"invalid sort field 'version'"}`, w.Body.String())
			})

			t.Run("namespace filter", func(t *testing.T) {
				w := httptest.NewRecorder()
				// Namespace filter doesn't actually make sense here because generations can't change namespaces.
				req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
					http.MethodGet,
					"/connectors/cxr_test0000000000001/generations?orderBy=generation%20asc&namespace=root.child",
					nil,
					"root",
					"some-actor",
					aschema.PermissionsSingle("root.**", "connectors", "list/generations"),
				)
				require.NoError(t, err)

				tu.Gin.ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code)

				var resp schemaapi.ListConnectorsResponseJson
				err = json.Unmarshal(w.Body.Bytes(), &resp)
				require.NoError(t, err)
				require.Len(t, resp.Items, 0)
			})
		})
	})

	t.Run("create connector", func(t *testing.T) {
		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{DisplayName: "New Connector"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPost, "/connectors", bytes.NewReader(jsonBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("forbidden", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{DisplayName: "New Connector"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "list"), // Wrong verb
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusForbidden, w.Code)
		})

		t.Run("invalid namespace", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("!!invalid!!", cschema.ConnectorDefinition{DisplayName: "New Connector"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("rejects the legacy flat request", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				util.JsonToReader(map[string]any{
					"namespace":  "root",
					"definition": map[string]any{"displayName": "Legacy"},
				}),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "unknown field")
		})

		t.Run("invalid definition", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{
				DisplayName: "Bad Connector",
				Probes:      []cschema.Probe{{}}, // Empty probe fails validation
			})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("rejects redacted placeholders in secret fields", func(t *testing.T) {
			tu := setup(t, nil)
			def := redactionTestConnectorWithSecret("***")
			body := connectorCreateRequest("root", def)
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "redacted placeholder values")
		})

		t.Run("valid", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{
				DisplayName: "New Connector",
				Description: "A brand new connector",
			})
			body.Metadata.Labels = map[string]string{"env": "test"}
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.NotEqual(t, apid.Nil, resp.GetId())
			require.Equal(t, uint64(1), resp.Metadata.Generation)
			require.Equal(t, "root", resp.Metadata.Namespace)
			require.NotNil(t, resp.Status)
			// Unpublished connectors start in draft in both dimensions.
			require.Equal(t, cschema.ConnectorStateDraft, resp.Status.State)
			require.Equal(t, cschema.ConnectorReleaseStateDraft, resp.Status.Release.State)
			require.Equal(t, cschema.ConnectorReleaseStateDraft, resp.Spec.Release.DesiredState)
			require.Equal(t, "New Connector", resp.Spec.Definition.DisplayName)
			require.Equal(t, "A brand new connector", resp.Spec.Definition.Description)
			require.Equal(t, "test", resp.Metadata.Labels["env"])
		})

		t.Run("valid with primary release intent", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{DisplayName: "Published Connector"})
			body.Spec.Release.DesiredState = cschema.ConnectorReleaseStatePrimary
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				util.JsonToReader(body),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

			var resp cschema.Connector
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, cschema.ConnectorReleaseStatePrimary, resp.Spec.Release.DesiredState)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorReleaseStatePrimary, resp.Status.Release.State)
		})

		t.Run("rejects apxy/-prefixed labels in request body", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{
				DisplayName: "New Connector",
				Description: "A brand new connector",
			})
			body.Metadata.Labels = map[string]string{"apxy/cxr/source": "config"}
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code, "API must reject apxy/-prefixed labels at the user-input boundary")
			require.Contains(t, w.Body.String(), "reserved")
		})
	})

	t.Run("update connector", func(t *testing.T) {
		connectorId := apid.MustParse("cxr_test0000000000001")

		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPatch, fmt.Sprintf("/connectors/%s", connectorId), bytes.NewReader(jsonBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("not found", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				"/connectors/cxr_nonexistent00099",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
		})

		t.Run("invalid definition", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{
				DisplayName: "Bad",
				Probes:      []cschema.Probe{{}},
			})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("valid - creates draft and updates", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated Connector"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, connectorId, resp.GetId())
			require.Equal(t, uint64(2), resp.Metadata.Generation) // New draft generation
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorReleaseStateDraft, resp.Status.Release.State)
			require.Equal(t, "Updated Connector", resp.Spec.Definition.DisplayName)
		})

		t.Run("valid - update with labels", func(t *testing.T) {
			tu := setup(t, nil)
			newLabels := map[string]string{"env": "staging"}
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "With Labels"})
			body.Metadata.Labels = &newLabels
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, "staging", resp.Metadata.Labels["env"])
		})

		t.Run("valid - publishes the next generation declaratively", func(t *testing.T) {
			tu := setup(t, nil)
			primary := cschema.ConnectorReleaseStatePrimary
			body := cschema.NewConnectorPatch()
			body.Spec.Release = &cschema.ConnectorReleaseSpecPatch{DesiredState: &primary}
			body.Spec.Definition = &cschema.ConnectorDefinition{DisplayName: "Published Update"}
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s", connectorId),
				util.JsonToReader(body),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp cschema.Connector
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			require.Equal(t, uint64(2), resp.Metadata.Generation)
			require.Equal(t, primary, resp.Spec.Release.DesiredState)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorReleaseStatePrimary, resp.Status.Release.State)
		})
	})

	t.Run("create generation", func(t *testing.T) {
		connectorId := apid.MustParse("cxr_test0000000000001")

		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("/connectors/%s/generations", connectorId), nil)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("connector not found", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				"/connectors/cxr_nonexistent00099/generations",
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
		})

		t.Run("valid - clone from latest", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, connectorId, resp.GetId())
			require.Equal(t, uint64(2), resp.Metadata.Generation)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorReleaseStateDraft, resp.Status.Release.State)
			require.Equal(t, "Test Connector", resp.Spec.Definition.DisplayName)
		})

		t.Run("conflict - draft already exists", func(t *testing.T) {
			tu := setup(t, nil)
			// First create a draft
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			// Try again - should conflict
			w = httptest.NewRecorder()
			req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusConflict, w.Code)
		})

		t.Run("invalid definition", func(t *testing.T) {
			tu := setup(t, nil)
			def := cschema.ConnectorDefinition{
				DisplayName: "Bad",
				Probes:      []cschema.Probe{{}},
			}
			body := connectorCreateRequest("root", def)
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("valid - with custom definition", func(t *testing.T) {
			tu := setup(t, nil)
			def := cschema.ConnectorDefinition{DisplayName: "Custom Generation"}
			body := connectorCreateRequest("root", def)
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, "Custom Generation", resp.Spec.Definition.DisplayName)
		})
	})

	t.Run("update generation", func(t *testing.T) {
		connectorId := apid.MustParse("cxr_test0000000000001")

		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := http.NewRequest(http.MethodPatch, fmt.Sprintf("/connectors/%s/generations/1", connectorId), bytes.NewReader(jsonBody))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("not found", func(t *testing.T) {
			tu := setup(t, nil)
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				"/connectors/cxr_nonexistent00099/generations/1",
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
		})

		t.Run("conflict - not a draft", func(t *testing.T) {
			tu := setup(t, nil)
			// Generation 1 was migrated as primary, not draft.
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated"})
			jsonBody, _ := json.Marshal(body)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s/generations/1", connectorId),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusConflict, w.Code)
		})

		t.Run("invalid definition", func(t *testing.T) {
			tu := setup(t, nil)

			// First create a draft generation.
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			var createResp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &createResp)
			require.NoError(t, err)
			draftGeneration := createResp.Metadata.Generation

			// Try to update with invalid definition
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{
				DisplayName: "Bad",
				Probes:      []cschema.Probe{{}},
			})
			jsonBody, _ := json.Marshal(body)
			w = httptest.NewRecorder()
			req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s/generations/%d", connectorId, draftGeneration),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("valid - update draft generation", func(t *testing.T) {
			tu := setup(t, nil)

			// First create a draft generation.
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost,
				fmt.Sprintf("/connectors/%s/generations", connectorId),
				nil,
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusCreated, w.Code)

			var createResp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &createResp)
			require.NoError(t, err)
			draftGeneration := createResp.Metadata.Generation

			// Now update it
			body := connectorDefinitionPatch(&cschema.ConnectorDefinition{DisplayName: "Updated Draft"})
			jsonBody, _ := json.Marshal(body)
			w = httptest.NewRecorder()
			req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPatch,
				fmt.Sprintf("/connectors/%s/generations/%d", connectorId, draftGeneration),
				bytes.NewReader(jsonBody),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.Equal(t, connectorId, resp.GetId())
			require.Equal(t, draftGeneration, resp.Metadata.Generation)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorReleaseStateDraft, resp.Status.Release.State)
			require.Equal(t, "Updated Draft", resp.Spec.Definition.DisplayName)
		})
	})

	t.Run("force connector generation state", func(t *testing.T) {
		connectorId := "cxr_test0000000000001"

		t.Run("unauthorized", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := http.NewRequest(
				http.MethodPut,
				fmt.Sprintf("/connectors/%s/generations/1/_forceState", connectorId),
				util.JsonToReader(connectorForceStateRequest(connectorId, 1, cschema.ConnectorReleaseStateArchived)),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		})

		t.Run("invalid uuid", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPut,
				"/connectors/bad-uuid/generations/1/_forceState",
				util.JsonToReader(connectorForceStateRequest(connectorId, 1, cschema.ConnectorReleaseStateArchived)),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusBadRequest, w.Code)
		})

		t.Run("not found", func(t *testing.T) {
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPut,
				fmt.Sprintf("/connectors/%s/generations/99/_forceState", connectorId),
				util.JsonToReader(connectorForceStateRequest(connectorId, 99, cschema.ConnectorReleaseStateArchived)),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusNotFound, w.Code)
		})

		t.Run("valid state change", func(t *testing.T) {
			// Retire the only primary and check the lifecycle in the write response.
			tu := setup(t, nil)
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPut,
				fmt.Sprintf("/connectors/%s/generations/1/_forceState", connectorId),
				util.JsonToReader(connectorForceStateRequest(connectorId, 1, cschema.ConnectorReleaseStateArchived)),
				"root",
				"some-actor",
				aschema.PermissionsSingle("root.**", "connectors", "force_state"),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorStateArchived, resp.Status.State)
			require.Equal(t, cschema.ConnectorReleaseStateArchived, resp.Status.Release.State)
		})

		t.Run("already in desired state", func(t *testing.T) {
			tu := setup(t, nil)
			// The connector stays active when its primary is selected again.
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPut,
				fmt.Sprintf("/connectors/%s/generations/1/_forceState", connectorId),
				util.JsonToReader(connectorForceStateRequest(connectorId, 1, cschema.ConnectorReleaseStatePrimary)),
				"root",
				"some-actor",
				aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code)

			var resp cschema.Connector
			err = json.Unmarshal(w.Body.Bytes(), &resp)
			require.NoError(t, err)
			require.NotNil(t, resp.Status)
			require.Equal(t, cschema.ConnectorStateActive, resp.Status.State)
			require.Equal(t, cschema.ConnectorReleaseStatePrimary, resp.Status.Release.State)
		})
	})

	t.Run("resource name API", func(t *testing.T) {
		tu := setup(t, nil)

		createNamed := func(name *string, displayName string, expectedStatus int) cschema.Connector {
			body := connectorCreateRequest("root", cschema.ConnectorDefinition{DisplayName: displayName})
			if name != nil {
				body.Metadata.Name = common.ResourceName(*name)
			}
			w := httptest.NewRecorder()
			req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodPost, "/connectors", util.JsonToReader(body),
				"root", "some-actor", aschema.AllPermissions(),
			)
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, expectedStatus, w.Code, w.Body.String())
			if expectedStatus != http.StatusCreated {
				require.NotContains(t, w.Body.String(), "UNIQUE")
				return cschema.Connector{}
			}
			var connector cschema.Connector
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &connector))
			return connector
		}

		customName := "salesforce"
		custom := createNamed(&customName, "Salesforce", http.StatusCreated)
		require.Equal(t, customName, string(custom.Metadata.Name))
		require.Equal(t, customName, custom.Metadata.Labels["apxy/cxr/-/name"])
		defaulted := createNamed(nil, "Defaulted", http.StatusCreated)
		require.Equal(t, defaulted.GetId().String(), string(defaulted.Metadata.Name))
		require.Equal(t, defaulted.GetId().String(), defaulted.Metadata.Labels["apxy/cxr/-/name"])
		createNamed(&customName, "Conflicting", http.StatusConflict)

		otherName := "other-connector"
		_ = createNamed(&otherName, "Other", http.StatusCreated)
		w := httptest.NewRecorder()
		req, err := tu.AuthUtil.NewSignedRequestForActorExternalId(
			http.MethodPatch, "/connectors/"+custom.GetId().String(), util.JsonToReader(connectorNamePatch("renamed-connector")),
			"root", "some-actor", aschema.AllPermissions(),
		)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		tu.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var renamed cschema.Connector
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &renamed))
		require.Equal(t, "renamed-connector", string(renamed.Metadata.Name))
		require.Equal(t, "renamed-connector", renamed.Metadata.Labels["apxy/cxr/-/name"])

		w = httptest.NewRecorder()
		req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
			http.MethodPatch, "/connectors/"+custom.GetId().String(), util.JsonToReader(connectorNamePatch(otherName)),
			"root", "some-actor", aschema.AllPermissions(),
		)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		tu.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())

		// GET by ID still returns a draft-only connector by falling back to its
		// best-ranked generation.
		for _, path := range []string{
			"/connectors/" + custom.GetId().String(),
			fmt.Sprintf("/connectors/%s/generations/%d", custom.GetId(), custom.Metadata.Generation),
		} {
			w = httptest.NewRecorder()
			req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
				http.MethodGet, path, nil, "root", "some-actor", aschema.AllPermissions(),
			)
			require.NoError(t, err)
			tu.Gin.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"name":"renamed-connector"`)
		}

		w = httptest.NewRecorder()
		req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
			http.MethodGet, "/connectors?name=renamed-connector", nil,
			"root", "some-actor", aschema.AllPermissions(),
		)
		require.NoError(t, err)
		tu.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var listed schemaapi.ListConnectorsResponseJson
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
		require.Len(t, listed.Items, 1)
		require.Equal(t, custom.GetId(), listed.Items[0].GetId())

		w = httptest.NewRecorder()
		req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
			http.MethodPatch, fmt.Sprintf("/connectors/%s/generations/%d", custom.GetId(), custom.Metadata.Generation),
			util.JsonToReader(connectorNamePatch("divergent")),
			"root", "some-actor", aschema.AllPermissions(),
		)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		tu.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		seededID := apid.MustParse("cxr_test0000000000001")
		divergent := connectorCreateRequest("root", cschema.ConnectorDefinition{DisplayName: "Divergent"})
		divergent.Metadata.Name = "divergent"
		w = httptest.NewRecorder()
		req, err = tu.AuthUtil.NewSignedRequestForActorExternalId(
			http.MethodPost, "/connectors/"+seededID.String()+"/generations",
			util.JsonToReader(divergent),
			"root", "some-actor", aschema.AllPermissions(),
		)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		tu.Gin.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		require.Contains(t, w.Body.String(), "metadata.name must match")
	})
}
