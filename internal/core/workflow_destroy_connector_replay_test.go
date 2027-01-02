package core

import (
	"context"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend/history"
	"github.com/cschleiden/go-workflows/client"
	wfcore "github.com/cschleiden/go-workflows/core"
	"github.com/cschleiden/go-workflows/registry"
	wfworker "github.com/cschleiden/go-workflows/worker"
	"github.com/cschleiden/go-workflows/workflow/executor"
	"github.com/cschleiden/go-workflows/workflow/executor/cache"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

// connectorReplayCache forces every worker pickup to replay the persisted
// history, just as it would on a different worker after a restart.
type connectorReplayCache struct{ executor.Cache }

// Get evicts the previous executor so the cache still closes its goroutines.
func (c connectorReplayCache) Get(ctx context.Context, instance *wfcore.WorkflowInstance) (executor.WorkflowExecutor, bool, error) {
	return nil, false, c.Evict(ctx, instance)
}

// TestDestroyConnectorWorkflowReplay checks that replay preserves both the
// original archive contract and the new destroy workflow's execution identity.
func TestDestroyConnectorWorkflowReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive bool
		join    bool
	}{
		{name: "legacy archive", archive: true},
		{name: "destroy"},
		{name: "destroy joins running disconnect-all", join: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			svc, runtime := newDestroyConnectorTestService(t)
			db := svc.db
			wc := client.New(runtime.Backend())

			// Both workflows must leave the original primary readable during
			// disconnect. Only destroy retires an already-disconnected survivor.
			id := apid.New(apid.PrefixConnector)
			upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStatePrimary)
			upsertConnectorGeneration(t, db, id, 2, database.ConnectorGenerationStateDraft)
			survivor := &database.Connection{
				Id: apid.New(apid.PrefixConnection), Namespace: "root", ConnectorId: id,
				ConnectorGeneration: 1, State: database.ConnectionStateDisconnected,
			}
			require.NoError(t, db.CreateConnection(ctx, survivor))

			// Queue the work before starting the worker. In the join case a
			// separate caller already owns the stable disconnect-all execution.
			opts := iface.ConnectorLifecycleOptions{Timeout: time.Minute}
			var existing string
			if tc.join {
				task, err := svc.DisconnectConnectorConnections(ctx, id, opts)
				require.NoError(t, err)
				existing = task.WorkflowExecutionId
			}
			start := svc.DestroyConnector
			if tc.archive {
				start = svc.ArchiveConnector
			}
			task, err := start(ctx, id, opts)
			require.NoError(t, err)
			instance := wfcore.NewWorkflowInstance(task.WorkflowInstanceId, task.WorkflowExecutionId)
			release := startConnectorReplayWorker(t, ctx, svc, runtime)

			// Legacy archive awaits its native child directly. Hold discovery
			// through destroy's first poll so replay sees the child still active.
			require.Eventually(t, func() bool {
				if tc.archive {
					_, err := wc.GetActiveWorkflowInstance(ctx, disconnectConnectorConnectionsWorkflowInstanceID(id))
					return err == nil
				}
				events, err := runtime.GetWorkflowInstanceHistory(ctx, instance, nil)
				if err != nil {
					return false
				}
				polls := 0
				for _, event := range events {
					if event.Type == history.EventType_TimerScheduled {
						polls++
					}
				}
				return polls >= 2
			}, 10*time.Second, 20*time.Millisecond)
			child, err := wc.GetActiveWorkflowInstance(ctx, disconnectConnectorConnectionsWorkflowInstanceID(id))
			require.NoError(t, err)
			if tc.join {
				require.Equal(t, existing, child.Instance.ExecutionID)
			}
			state, err := runtime.GetWorkflowInstanceState(ctx, instance)
			require.NoError(t, err)
			require.Equal(t, wfcore.WorkflowInstanceStateActive, state)
			primary, err := db.GetConnectorGeneration(ctx, id, 1)
			require.NoError(t, err)
			require.Equal(t, database.ConnectorGenerationStateActive, primary.GenerationState)
			if tc.archive {
				require.Equal(t, "core.connector.archive.v1", task.WorkflowName)
			} else {
				// Retrying the request after preparation must return the same
				// pollable execution, even if the caller asks for more time.
				require.Equal(t, WorkflowNameDestroyConnectorV1, task.WorkflowName)
				require.Equal(t, database.ConnectorStateDestroying, primary.State)
				again, err := svc.DestroyConnector(ctx, id, iface.ConnectorLifecycleOptions{Timeout: time.Hour})
				require.NoError(t, err)
				require.Equal(t, task, again)
			}

			// Release the list activity. Neither retries nor replay may create a
			// second disconnect-all or report completion before finalization.
			release()
			_, err = client.GetWorkflowResult[any](ctx, wc, instance, 15*time.Second)
			require.NoError(t, err)
			diag, err := runtime.DiagnosticBackend()
			require.NoError(t, err)
			runs, err := diag.GetWorkflowInstances(ctx, "", "", 3)
			require.NoError(t, err)
			require.Len(t, runs, 2)
			for _, run := range runs {
				require.NotNil(t, run.CompletedAt)
			}
			events, err := runtime.GetWorkflowInstanceHistory(ctx, instance, nil)
			require.NoError(t, err)
			var commands []string
			for _, event := range events {
				switch attr := event.Attributes.(type) {
				case *history.ActivityScheduledAttributes:
					commands = append(commands, attr.Name)
				case *history.SubWorkflowScheduledAttributes:
					commands = append(commands, attr.Name)
				case *history.TimerScheduledAttributes:
					require.False(t, tc.archive, "legacy archive cannot schedule new timers")
				}
			}

			// The original history must replay exactly, including its child
			// command, without gaining a delete step under the old names.
			if tc.archive {
				require.Equal(t, []string{
					"core.connector.archive.prepare_generations.v1",
					"core.connector.disconnect_all.v1",
					"core.connector.archive.finalize_generations.v1",
				}, commands)
				requireConnectorGenerationState(t, db, id, 1, database.ConnectorGenerationStateArchived)
				requireConnectorGenerationState(t, db, id, 2, database.ConnectorGenerationStateArchived)
				_, err = db.GetConnection(ctx, survivor.Id)
				require.NoError(t, err)
				return
			}

			// Destroy verifies completion and drains survivors before deletion.
			require.GreaterOrEqual(t, len(commands), 5)
			require.Equal(t, ActivityNameDestroyConnectorPrepareV1, commands[0])
			require.Contains(t, commands, ActivityNameDestroyConnectorDisconnectV1)
			require.Contains(t, commands, ActivityNameDestroyConnectorVerifyV1)
			// The first cleanup pass removes the survivor. A fresh pass must
			// verify the empty connection set before deleting the connector.
			require.Equal(t, []string{ActivityNameDestroyConnectorFinalizeV1, ActivityNameDestroyConnectorFinalizeV1}, commands[len(commands)-2:])
			_, err = db.GetConnection(ctx, survivor.Id)
			require.ErrorIs(t, err, database.ErrNotFound)
			for _, generation := range []uint64{1, 2} {
				_, err := db.GetConnectorGeneration(ctx, id, generation)
				require.ErrorIs(t, err, database.ErrNotFound)
			}
		})
	}
}

// startConnectorReplayWorker runs the registered lifecycles and a real
// disconnect-all workflow. The returned function releases its discovery
// activity so the test can check the parent while the child is active.
func startConnectorReplayWorker(t *testing.T, ctx context.Context, svc *service, runtime *apworkflows.Runtime) context.CancelFunc {
	t.Helper()
	opts := wfworker.DefaultOptions
	opts.WorkflowPollers, opts.ActivityPollers = 1, 1
	opts.WorkflowPollingInterval, opts.ActivityPollingInterval = 10*time.Millisecond, 10*time.Millisecond
	opts.WorkflowExecutorCache = connectorReplayCache{cache.NewWorkflowExecutorLRUCache(runtime.Backend().Metrics(), 8, time.Minute)}
	worker, err := apworkflows.NewWorker(runtime, &opts)
	require.NoError(t, err)
	require.NoError(t, svc.registerArchiveConnectorWorkflow(worker))
	require.NoError(t, svc.registerDestroyConnectorWorkflow(worker))
	require.NoError(t, worker.RegisterWorkflow(disconnectConnectorConnectionsWorkflowV1, registry.WithName(WorkflowNameDisconnectConnectorConnectionsV1)))

	// Delay only the beginning of discovery. The production list activity
	// still chooses which connections need disconnecting.
	gate, release := context.WithCancel(ctx)
	require.NoError(t, worker.RegisterActivity(func(ctx context.Context, id apid.ID) ([]apid.ID, error) {
		<-gate.Done()
		return svc.listDisconnectConnectorConnectionsV1(ctx, id)
	}, registry.WithName(ActivityNameDisconnectConnectorConnectionsListConnectionsV1)))
	workerCtx, stop := context.WithCancel(ctx)
	t.Cleanup(func() {
		release()
		stop()
		require.NoError(t, worker.WaitForCompletion())
	})
	require.NoError(t, worker.Start(workerCtx))
	return release
}
