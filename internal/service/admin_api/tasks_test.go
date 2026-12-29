package admin_api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/registry"
	"github.com/cschleiden/go-workflows/worker"
	"github.com/cschleiden/go-workflows/workflow"
	"github.com/golang-jwt/jwt/v5"
	apjwt "github.com/rmorlok/authproxy/internal/apauth/jwt"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/encrypt"
	"github.com/rmorlok/authproxy/internal/migration"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	aschema "github.com/rmorlok/authproxy/internal/schema/auth"
	"github.com/rmorlok/authproxy/internal/schema/common"
	"github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/schema/resources/connectors"
	"github.com/rmorlok/authproxy/internal/schema/resources/meta"
	"github.com/rmorlok/authproxy/internal/service"
	adminapi "github.com/rmorlok/authproxy/internal/service/admin_api"
	api "github.com/rmorlok/authproxy/internal/service/api"
	"github.com/rmorlok/authproxy/internal/tasks"
	"github.com/rmorlok/authproxy/internal/test_utils/connectorfixture"
	"github.com/rmorlok/authproxy/internal/util"
	"github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

// TestWorkflowTaskPolling exercises the actual HTTP registrations and encrypted
// task IDs against the configured workflow backend on both API servers.
func TestWorkflowTaskPolling(t *testing.T) {
	for _, tc := range []struct {
		id     config.ServiceId
		server func(*service.DependencyManager) (*http.Server, *http.Server, error)
	}{
		{config.ServiceIdApi, api.GetGinServer},
		{config.ServiceIdAdminApi, adminapi.GetGinServer},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			// Build the same dependency graph as the server without opening a listener.
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			cfg, db := database.MustApplyBlankTestDbConfig(t, nil)
			cfg, signer, authUtil := auth.TestAuthServiceWithDb(tc.id, cfg, db)
			root := cfg.GetRoot()
			root.Api.PortVal = common.NewIntegerValueDirectInline(8081)
			root.AdminApi.PortVal = common.NewIntegerValueDirectInline(8082)
			root.AppMetrics = &config.AppMetrics{Database: root.Database}
			dm := service.NewDependencyManager(string(tc.id), cfg)
			defer dm.ShutdownTelemetry()
			defer dm.GetRedisClient().Close()
			defer dm.ShutdownDatabase()
			defer dm.ShutdownWorkflowRuntime()
			defer dm.ShutdownAppMetrics()
			// The server waits for the worker to provision its encryption key.
			require.NoError(t, encrypt.GenerateDataEncryptionKeysToDatabase(ctx, cfg, db, dm.GetLogger(), nil))
			defer dm.GetEncryptService().Shutdown()
			require.NoError(t, workflows.RunMigrations(ctx, root, dm.GetLogger(), migration.DirectionUp, nil))
			server, _, err := tc.server(dm)
			require.NoError(t, err)

			// Submit real lifecycle requests so authorization, workflow admission
			// and token encryption all run on the service being tested.
			const name = "core.connector.disconnect_all.v1"
			connector := connectors.NewConnector()
			connector.Metadata.ID = apid.New(apid.PrefixConnector).String()
			connector.Metadata.Namespace = "root"
			connector.Spec.Definition.DisplayName = "Polling test"
			connectorfixture.Seed(t, db, dm.GetEncryptService(), *connector)
			runtime := dm.GetWorkflowRuntime()
			start := func(caller, verb string, seconds int64, want int) (*workflow.Instance, string) {
				t.Helper()
				action := schemaapi.NewConnectorLifecycleRequest(schemaapi.ConnectorDisconnectAllActionKind,
					meta.ObjectReference{APIVersion: meta.APIVersionV1Alpha1, Kind: connectors.ConnectorKind, ID: connector.Metadata.ID},
					schemaapi.ConnectorLifecycleSpec{TimeoutSeconds: &seconds})
				req, err := authUtil.NewSignedRequestForActorExternalId(http.MethodPost,
					"/api/v1/connectors/"+connector.Metadata.ID+"/_disconnectAll",
					util.JsonToReader(action), "root", caller, aschema.PermissionsSingle("root.**", "connectors", verb))
				require.NoError(t, err)
				out := httptest.NewRecorder()
				server.Handler.ServeHTTP(out, req)
				require.Equal(t, want, out.Code, out.Body.String())
				if want != http.StatusOK {
					return nil, ""
				}
				var response schemaapi.ConnectorLifecycleAction
				require.NoError(t, json.Unmarshal(out.Body.Bytes(), &response))
				require.NotNil(t, response.Status)
				token := response.Status.TaskID
				info, err := tasks.FromSecureEncryptedString(ctx, dm.GetEncryptService(), token)
				require.NoError(t, err)
				require.NotEmpty(t, info.ActorId)
				return &workflow.Instance{InstanceID: info.WorkflowInstanceId, ExecutionID: info.WorkflowExecutionId}, "/api/v1/tasks/" + token
			}
			get := func(path, caller string, want int) []byte {
				t.Helper()
				req, err := authUtil.NewSignedRequestForActorExternalId(http.MethodGet, path, nil, "root", caller, nil)
				require.NoError(t, err)
				out := httptest.NewRecorder()
				server.Handler.ServeHTTP(out, req)
				require.Equal(t, want, out.Code, out.Body.String())
				return out.Body.Bytes()
			}
			checkTask := func(path string, want schemaapi.TaskState) {
				t.Helper()
				var task schemaapi.TaskJson
				require.NoError(t, json.Unmarshal(get(path, "owner", http.StatusOK), &task))
				require.Equal(t, path, "/api/v1/tasks/"+task.Metadata.ID)
				require.Equal(t, name, task.Spec.Type)
				require.Equal(t, want, task.Status.State)
			}

			// Retries need fresh permission. Different authorized callers join the
			// same pending execution with distinct, non-transferable task tokens.
			first, firstPath := start("owner", "disconnect_all", 600, http.StatusOK)
			start("other", "get", 1, http.StatusForbidden)
			joined, joinedPath := start("other", "disconnect_all", 1, http.StatusOK)
			require.Equal(t, first, joined)
			require.NotEqual(t, firstPath, joinedPath)
			checkTask(firstPath, schemaapi.TaskStateActive)
			get(joinedPath, "other", http.StatusOK)
			get(joinedPath, "owner", http.StatusForbidden)
			get(firstPath, "other", http.StatusForbidden)
			if tc.id == config.ServiceIdAdminApi {
				get("/api/v1/task-monitoring/queues", "owner", http.StatusForbidden)
			}

			// A valid task token cannot replace a current authenticated session.
			expired, err := signer.Token(ctx, &apjwt.AuthProxyClaims{RegisteredClaims: jwt.RegisteredClaims{
				Subject: "owner", Audience: []string{string(tc.id)}, ExpiresAt: jwt.NewNumericDate(time.Unix(1, 0)),
			}, Namespace: "root"})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, firstPath, nil)
			req.Header.Set(auth.JwtHeaderKey, "Bearer "+expired)
			out := httptest.NewRecorder()
			server.Handler.ServeHTTP(out, req)
			require.Equal(t, http.StatusUnauthorized, out.Code)

			// A test worker fails only the one-second input. The retry's shorter
			// timeout must not have overwritten the pending execution's input.
			opts := worker.DefaultOptions
			opts.WorkflowPollers, opts.ActivityPollers = 1, 1
			opts.WorkflowPollingInterval = 20 * time.Millisecond
			w, err := workflows.NewWorker(runtime, &opts)
			require.NoError(t, err)
			require.NoError(t, w.RegisterWorkflow(func(_ workflow.Context, input struct{ Timeout time.Duration }) error {
				if input.Timeout == time.Second {
					return errors.New("workflow failed")
				}
				return nil
			}, registry.WithName(name)))
			workerCtx, cancel := context.WithCancel(ctx)
			defer func() {
				cancel()
				require.NoError(t, w.WaitForCompletion())
			}()
			require.NoError(t, w.Start(workerCtx))
			c := client.New(runtime.Backend())
			require.NoError(t, c.WaitForWorkflowInstance(ctx, first, 10*time.Second))
			checkTask(firstPath, schemaapi.TaskStateCompleted)

			// A later execution's failure must not change the first token's result.
			second, secondPath := start("owner", "disconnect_all", 1, http.StatusOK)
			require.NotEqual(t, first.ExecutionID, second.ExecutionID)
			require.NoError(t, c.WaitForWorkflowInstance(ctx, second, 10*time.Second))
			// Polling uses the token's execution even after the connector disappears.
			require.NoError(t, db.DeleteConnector(ctx, connector.GetId()))
			checkTask(secondPath, schemaapi.TaskStateFailed)
			checkTask(firstPath, schemaapi.TaskStateCompleted)

			// Once retention removes the history the locator becomes stale.
			cutoff := apctx.GetClock(ctx).Now().Add(time.Hour)
			require.NoError(t, runtime.RemoveWorkflowInstances(ctx, backend.RemoveFinishedBefore(cutoff)))
			get(firstPath, "owner", http.StatusNotFound)
		})
	}
}
