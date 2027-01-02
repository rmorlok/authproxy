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
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	"github.com/stretchr/testify/require"
)

// TestDestroyConnectorHungProvider verifies that destroy can retire local data
// while another caller is still waiting on remote revocation.
func TestDestroyConnectorHungProvider(t *testing.T) {
	t.Run("joined disconnect-all", func(t *testing.T) { testDestroyHungProvider(t, false) })
	t.Run("standalone disconnect alongside healthy peer", func(t *testing.T) { testDestroyHungProvider(t, true) })
}

// testDestroyHungProvider blocks one real disconnect child or standalone
// workflow. In both cases destroy must honor the deadline and ownership.
func testDestroyHungProvider(t *testing.T, standalone bool) {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	svc, runtime := newDestroyConnectorTestService(t)
	db := svc.db

	// Use both production disconnect workflows. Only the provider call stalls,
	// ignoring cancellation until teardown explicitly unblocks it.
	opts := wfworker.DefaultOptions
	opts.WorkflowPollers, opts.ActivityPollers = 1, 1
	opts.WorkflowPollingInterval, opts.ActivityPollingInterval = 10*time.Millisecond, 10*time.Millisecond
	worker, err := apworkflows.NewWorker(runtime, &opts)
	require.NoError(t, err)
	require.NoError(t, svc.registerDestroyConnectorWorkflow(worker))
	require.NoError(t, svc.registerDisconnectConnectorConnectionsWorkflow(worker))
	require.NoError(t, worker.RegisterWorkflow(disconnectConnectionWorkflowV1, registry.WithName(WorkflowNameDisconnectConnectionV1)))
	blocked := apid.New(apid.PrefixConnection)
	revoking, release := make(chan apid.ID, 2), make(chan struct{})
	require.NoError(t, worker.RegisterActivity(func(_ context.Context, id apid.ID) error {
		revoking <- id
		if id == blocked {
			<-release
		}
		return nil
	}, registry.WithName(ActivityNameDisconnectConnectionRevokeCredentialsV1)))
	require.NoError(t, worker.RegisterActivity(svc.forceDisconnectConnectionV1,
		registry.WithName(ActivityNameDisconnectConnectionFinalizeV1)))

	// Give the original caller an hour so neither legacy timeout can force
	// deletion during this test. Wait until the child reaches the provider.
	id := apid.New(apid.PrefixConnector)
	upsertConnectorGeneration(t, db, id, 1, database.ConnectorGenerationStatePrimary)
	conn := &database.Connection{
		Id: blocked, Namespace: "root", ConnectorId: id,
		ConnectorGeneration: 1, State: database.ConnectionStateConfigured,
	}
	require.NoError(t, db.CreateConnection(ctx, conn))
	var existing *tasks.TaskInfo
	peer := apid.New(apid.PrefixConnection)
	if standalone {
		// A duplicate child must leave the existing request alone and
		// must not hold up revocation for another connection.
		require.NoError(t, db.CreateConnection(ctx, &database.Connection{
			Id: peer, Namespace: "root", ConnectorId: id,
			ConnectorGeneration: 1, State: database.ConnectionStateConfigured,
		}))
		existing, err = svc.DisconnectConnection(ctx, conn.Id, iface.ConnectionDisconnectOptions{Timeout: time.Hour})
	} else {
		existing, err = svc.DisconnectConnectorConnections(ctx, id, iface.ConnectorLifecycleOptions{Timeout: time.Hour})
	}
	require.NoError(t, err)
	require.NoError(t, worker.Start(ctx))
	defer func() {
		stop()
		close(release)
		require.NoError(t, worker.WaitForCompletion())
	}()
	select {
	case got := <-revoking:
		require.Equal(t, conn.Id, got)
	case <-ctx.Done():
		t.Fatal("disconnect child never reached revocation")
	}

	// Destroy must complete on its own deadline without cancelling the
	// execution owned by another caller.
	const budget = 2 * time.Second
	earliestForce := apctx.GetClock(ctx).Now().Add(budget)
	task, err := svc.DestroyConnector(ctx, id, iface.ConnectorLifecycleOptions{Timeout: budget})
	require.NoError(t, err)
	instance := wfcore.NewWorkflowInstance(task.WorkflowInstanceId, task.WorkflowExecutionId)
	_, err = client.GetWorkflowResult[any](ctx, client.New(runtime.Backend()), instance, 10*time.Second)
	require.NoError(t, err)
	events, err := runtime.GetWorkflowInstanceHistory(ctx, instance, nil)
	require.NoError(t, err)
	var polled destroyDisconnectV1
	for _, event := range events {
		if activity, ok := event.Attributes.(*history.ActivityScheduledAttributes); ok {
			if !standalone {
				require.NotEqual(t, ActivityNameDestroyConnectorCancelV1, activity.Name)
			}
			if activity.Name == ActivityNameDestroyConnectorVerifyV1 {
				require.Len(t, activity.Inputs, 2)
				require.NoError(t, runtime.Backend().Options().Converter.From(activity.Inputs[1], &polled))
			}
		}
	}
	if standalone {
		require.True(t, polled.Owned)
		select {
		case got := <-revoking:
			require.Equal(t, peer, got)
		default:
			t.Fatal("healthy peer never reached revocation")
		}
		_, err = db.GetConnection(ctx, peer)
		require.ErrorIs(t, err, database.ErrNotFound)
	} else {
		require.Equal(t, destroyDisconnectV1{ExecutionID: existing.WorkflowExecutionId}, polled)
	}
	state, err := runtime.GetWorkflowInstanceState(ctx, wfcore.NewWorkflowInstance(existing.WorkflowInstanceId, existing.WorkflowExecutionId))
	require.NoError(t, err)
	require.Equal(t, wfcore.WorkflowInstanceStateActive, state)

	// Both tombstones must already be durable with the provider still blocked.
	conns := db.ListConnectionsBuilder().ForConnectorId(id).IncludeDeleted().FetchPage(ctx)
	require.NoError(t, conns.Error)
	var forced *time.Time
	for _, retired := range conns.Results {
		require.Equal(t, database.ConnectionStateDisconnected, retired.State)
		require.NotNil(t, retired.DeletedAt)
		if retired.Id == blocked {
			forced = retired.DeletedAt
		}
	}
	require.NotNil(t, forced)
	require.False(t, forced.Before(earliestForce))
	generations := db.ListConnectorGenerationsBuilder().ForId(id).IncludeDeleted().FetchPage(ctx)
	require.NoError(t, generations.Error)
	require.Len(t, generations.Results, 1)
	require.Equal(t, database.ConnectorStateDestroyed, generations.Results[0].State)
	require.NotNil(t, generations.Results[0].DeletedAt)
}
