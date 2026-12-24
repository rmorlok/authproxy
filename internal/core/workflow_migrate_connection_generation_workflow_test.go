package core

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/backend/sqlite"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/registry"
	"github.com/cschleiden/go-workflows/tester"
	wfworker "github.com/cschleiden/go-workflows/worker"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// TestMigrateConnectionGenerationWorkflowReconcilesToolSets verifies that queue
// retries cannot repeat a committed migration, including apply failures after
// the generation write but before its notification/auth follow-ups finish.
func TestMigrateConnectionGenerationWorkflowReconcilesToolSets(t *testing.T) {
	for _, tc := range []struct {
		name     string
		applyErr error
	}{
		{name: "successful migration"},
		{name: "apply reported a follow-up failure", applyErr: errors.New("notification update failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connectionID := apid.New(apid.PrefixConnection)
			var activities testifymock.Mock

			// Existing apply retries finish before the independently retried
			// enqueue activity starts. A successful apply runs exactly once.
			applyAttempts := 1
			if tc.applyErr != nil {
				applyAttempts = wflib.DefaultActivityOptions.RetryOptions.MaxAttempts
			}
			applyCall := activities.On(
				ActivityNameMigrateConnectionGenerationApplyV1, connectionID, uint64(2),
			).Return(tc.applyErr).Times(applyAttempts)
			failedEnqueue := activities.On(
				ActivityNameMigrateConnectionGenerationReconcileToolSetsV1, connectionID, uint64(2),
			).Return(errors.New("queue unavailable")).Once().NotBefore(applyCall)
			activities.On(
				ActivityNameMigrateConnectionGenerationReconcileToolSetsV1, connectionID, uint64(2),
			).Return(nil).Once().NotBefore(failedEnqueue)

			// Recovery still runs after an apply error and preserves that error.
			err := runMigrationWithMockActivities(t, &activities, migrateConnectionGenerationWorkflowInputV1{
				ConnectionID: connectionID, TargetGeneration: 2, Timeout: time.Minute,
			})
			if tc.applyErr != nil {
				require.ErrorContains(t, err, tc.applyErr.Error())
			} else {
				require.NoError(t, err)
			}
			activities.AssertExpectations(t)
		})
	}
}

// runMigrationWithMockActivities runs one migration on an isolated worker and
// returns its result. The virtual-clock tester can stall when an immediate
// retry and the migration deadline are pending together. A worker processes
// both timers from the workflow history without switching clock modes.
func runMigrationWithMockActivities(
	t *testing.T,
	activities *testifymock.Mock,
	input migrateConnectionGenerationWorkflowInputV1,
) error {
	t.Helper()
	backend := sqlite.NewInMemoryBackend()
	defer backend.Close()
	options := wfworker.DefaultOptions
	options.WorkflowPollers, options.ActivityPollers = 1, 1
	options.WorkflowPollingInterval, options.ActivityPollingInterval = 10*time.Millisecond, 10*time.Millisecond
	worker := wfworker.New(backend, &options)
	require.NoError(t, worker.RegisterWorkflow(migrateConnectionGenerationWorkflowV1))

	// Route both durable activity names through the same ordered expectations.
	for _, name := range []string{
		ActivityNameMigrateConnectionGenerationApplyV1,
		ActivityNameMigrateConnectionGenerationReconcileToolSetsV1,
	} {
		activity := func(_ context.Context, id apid.ID, generation uint64) error {
			return activities.MethodCalled(name, id, generation).Error(0)
		}
		require.NoError(t, worker.RegisterActivity(activity, registry.WithName(name)))
	}

	// Stop and drain the worker before closing its in-memory workflow store.
	ctx, cancel := context.WithCancel(t.Context())
	defer func() {
		cancel()
		require.NoError(t, worker.WaitForCompletion())
	}()
	require.NoError(t, worker.Start(ctx))
	c := client.New(backend)
	instance, err := c.CreateWorkflowInstance(ctx, client.WorkflowInstanceOptions{
		InstanceID: migrateConnectionGenerationWorkflowInstanceID(input.ConnectionID),
	}, migrateConnectionGenerationWorkflowV1, input)
	require.NoError(t, err)
	_, err = client.GetWorkflowResult[any](ctx, c, instance, 10*time.Second)
	return err
}

// TestMigrateConnectionGenerationWorkflowToolSetReconciliationTimeout checks that
// the original migration timeout still bounds the added recovery activity.
func TestMigrateConnectionGenerationWorkflowToolSetReconciliationTimeout(t *testing.T) {
	connectionID := apid.New(apid.PrefixConnection)
	workflowTester := tester.NewWorkflowTester[any](migrateConnectionGenerationWorkflowV1, tester.WithTestTimeout(10*time.Second))
	activity := func(context.Context, apid.ID, uint64) error { return nil }
	workflowTester.OnActivityByName(
		ActivityNameMigrateConnectionGenerationApplyV1, activity,
		testifymock.Anything, connectionID, uint64(2),
	).Return(nil).Once()

	// The tester uses wall-clock time while an activity runs and waits for its
	// cancellation to finish. Release it through the tester's ordered timer
	// queue after the workflow deadline, allowing ample time for apply on CI.
	releaseActivity := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseActivity) }) }
	defer release()
	workflowTester.ScheduleCallback(2*time.Second, release)
	workflowTester.OnActivityByName(
		ActivityNameMigrateConnectionGenerationReconcileToolSetsV1, activity,
		testifymock.Anything, connectionID, uint64(2),
	).Run(func(testifymock.Arguments) {
		<-releaseActivity
	}).Return(context.Canceled).Once()
	workflowTester.Execute(context.Background(), migrateConnectionGenerationWorkflowInputV1{
		ConnectionID: connectionID, TargetGeneration: 2, Timeout: time.Second,
	})

	// Enqueue work cannot silently extend a completed migration's total budget.
	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.ErrorContains(t, err, "connection generation migration timed out")
	workflowTester.AssertExpectations(t)
}

// TestRegisterMigrateConnectionGenerationWorkflowDurableNames verifies both
// activities can be resolved by the names persisted in workflow history.
func TestRegisterMigrateConnectionGenerationWorkflowDurableNames(t *testing.T) {
	reg := registry.New()
	svc := &service{}
	require.NoError(t, svc.registerMigrateConnectionGenerationWorkflow(reg))
	_, err := reg.GetWorkflow(WorkflowNameMigrateConnectionGenerationV1)
	require.NoError(t, err)
	for _, name := range []string{
		ActivityNameMigrateConnectionGenerationApplyV1,
		ActivityNameMigrateConnectionGenerationReconcileToolSetsV1,
	} {
		_, err := reg.GetActivity(name)
		require.NoError(t, err)
	}
}

func TestMigrateConnectionGenerationWorkflowInstanceID(t *testing.T) {
	connectionID := apid.New(apid.PrefixConnection)

	require.Equal(
		t,
		WorkflowNameMigrateConnectionGenerationV1+":"+connectionID.String(),
		migrateConnectionGenerationWorkflowInstanceID(connectionID),
	)
}

func TestStartMigrateConnectionGenerationWorkflowRequiresClient(t *testing.T) {
	s := &service{}

	instance, err := s.startMigrateConnectionGenerationWorkflow(context.Background(), apid.New(apid.PrefixConnection), iface.ConnectionMigrationOptions{
		TargetGeneration: 2,
		Timeout:          time.Minute,
	})
	require.Nil(t, instance)
	require.ErrorContains(t, err, "workflow client is not configured")
}
