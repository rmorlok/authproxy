package core

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cschleiden/go-workflows/backend/history"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/tester"
	wfworker "github.com/cschleiden/go-workflows/worker"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/migration"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	toolsetschema "github.com/rmorlok/authproxy/internal/schema/resources/toolsets"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// workflowToolSetBindingFixture installs generation 1 on a configured
// connection, then publishes an eligible replacement with a different tool.
func workflowToolSetBindingFixture(t *testing.T) (*toolSetReconcileTest, apid.ID, *database.ToolSetBinding, uint64) {
	t.Helper()
	r := newToolSetReconcileTest(t)
	connection := r.connection(t, "root.team_a", "calendar", database.ConnectionStateConfigured, map[string]string{"provider": "calendar"})
	id := r.toolSet(t, "calendar-tools", toolsetschema.ToolSetReleaseStatePrimary, toolTemplate("list"))
	require.NoError(t, r.service.reconcileToolSet(r.ctx, id))
	generation := publishedToolSetGenerationForMigration(t, r, id, toolTemplate("search"))
	return r, id, installedToolSetBindingForMigration(t, r, id, connection.Id), generation
}

// TestMigrateToolSetBindingWorkflow runs a real registered workflow. The
// workflow store is isolated, while the core fixture uses the configured
// application database provider for the inventory and receipt.
func TestMigrateToolSetBindingWorkflow(t *testing.T) {
	r, id, before, target := workflowToolSetBindingFixture(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	ctx, cancel := context.WithTimeout(apctx.WithFixedClock(r.ctx, now), 30*time.Second)
	defer cancel()
	logical, err := r.db.GetToolSet(ctx, id)
	require.NoError(t, err)
	root := &sconfig.Root{Database: &sconfig.Database{InnerVal: &sconfig.DatabaseSqlite{
		Path: filepath.Join(t.TempDir(), "workflows.db"),
	}}}
	logger := slog.New(slog.DiscardHandler)
	require.NoError(t, apworkflows.RunMigrations(ctx, root, logger, migration.DirectionUp, nil))
	runtime, err := apworkflows.NewRuntime(root, nil, logger)
	require.NoError(t, err)
	defer runtime.Close()
	r.service.wc = runtime

	// Admission rejects invalid attempts and pins one workflow while the
	// worker is stopped. Enqueue alone leaves the active inventory intact.
	_, err = r.service.MigrateToolSetBinding(ctx, before.ConnectionId, id, target, -time.Second)
	require.ErrorIs(t, err, ErrInvalidArgument)
	info, err := r.service.MigrateToolSetBinding(ctx, before.ConnectionId, id, target, 0)
	require.NoError(t, err)
	require.NotNil(t, info)
	require.Equal(t, tasks.TrackedViaWorkflow, info.TrackedVia)
	require.Equal(t, WorkflowNameMigrateToolSetBindingV1, info.WorkflowName)
	require.Equal(t, string(apworkflows.DefaultQueue), info.WorkflowQueue)
	require.Equal(t, WorkflowNameMigrateToolSetBindingV1+":"+before.Id.String(), info.WorkflowInstanceId)
	require.NotEmpty(t, info.WorkflowExecutionId)
	pending, err := r.service.MigrateToolSetBinding(ctx, before.ConnectionId, id, target, time.Minute)
	require.ErrorIs(t, err, ErrToolSetConflict)
	require.Nil(t, pending)
	_, err = r.service.MigrateToolSetBinding(ctx, before.ConnectionId, id, target+1, time.Minute)
	require.ErrorIs(t, err, ErrNotFound, "target validation precedes enqueue conflict checks")
	stillInstalled := installedToolSetBindingForMigration(t, r, id, before.ConnectionId)
	require.Equal(t, before.Epoch, stillInstalled.Epoch)
	require.Equal(t, uint64(1), *stillInstalled.AppliedGeneration)

	// Run through the production registration path, then inspect exactly
	// what was persisted as the workflow's admission and retry input.
	options := wfworker.DefaultOptions
	options.WorkflowPollers, options.ActivityPollers = 1, 1
	options.WorkflowPollingInterval, options.ActivityPollingInterval = 20*time.Millisecond, 20*time.Millisecond
	worker, err := apworkflows.NewWorker(runtime, &options)
	require.NoError(t, err)
	require.NoError(t, r.service.RegisterWorkflows(worker))
	workerCtx, stopWorker := context.WithCancel(ctx)
	defer func() {
		stopWorker()
		require.NoError(t, worker.WaitForCompletion())
	}()
	require.NoError(t, worker.Start(workerCtx))
	instance := &wflib.Instance{InstanceID: info.WorkflowInstanceId, ExecutionID: info.WorkflowExecutionId}
	_, err = client.GetWorkflowResult[any](ctx, client.New(runtime.Backend()), instance, 10*time.Second)
	require.NoError(t, err)
	events, err := runtime.GetWorkflowInstanceHistory(ctx, instance, nil)
	require.NoError(t, err)
	var started *history.ExecutionStartedAttributes
	var activityName string
	for _, event := range events {
		switch attr := event.Attributes.(type) {
		case *history.ExecutionStartedAttributes:
			started = attr
		case *history.ActivityScheduledAttributes:
			activityName = attr.Name
		}
	}
	require.NotNil(t, started)
	require.Equal(t, WorkflowNameMigrateToolSetBindingV1, started.Name)
	require.Equal(t, apworkflows.DefaultQueue, started.Queue)
	require.Equal(t, ActivityNameMigrateToolSetBindingApplyV1, activityName)
	require.Len(t, started.Inputs, 1)
	var input migrateToolSetBindingWorkflowInputV1
	require.NoError(t, json.Unmarshal(started.Inputs[0], &input))
	require.NotEmpty(t, input.OperationID)
	expected, err := json.Marshal(map[string]any{
		"bindingId": before.Id, "expectedEpoch": before.Epoch, "appliedGeneration": *before.AppliedGeneration,
		"selectorRevision": logical.SelectorRevision, "targetGeneration": target,
		"operationId": input.OperationID, "deadline": now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(started.Inputs[0]))

	// Redelivery of the persisted input recognizes the commit receipt
	// without writing another inventory. A different operation with the same
	// stale snapshot and target cannot claim this receipt as its own.
	committed := installedToolSetBindingForMigration(t, r, id, before.ConnectionId)
	require.Equal(t, input.OperationID, committed.InventoryOperationID)
	require.Equal(t, target, *committed.AppliedGeneration)
	require.Equal(t, before.InventoryRevision+1, committed.InventoryRevision)
	require.NoError(t, r.service.applyMigrateToolSetBindingV1(ctx, input))
	// Simulate delivery after the deadline without waiting for the real timer.
	expiredDelivery := input
	expiredDelivery.Deadline = now.Add(-time.Second)
	require.NoError(t, r.service.applyMigrateToolSetBindingV1(ctx, expiredDelivery))
	input.OperationID = "another-operation"
	err = r.service.applyMigrateToolSetBindingV1(ctx, input)
	require.ErrorContains(t, err, ErrToolSetConflict.Error())
	require.False(t, wflib.CanRetry(err))
	after := installedToolSetBindingForMigration(t, r, id, before.ConnectionId)
	require.Equal(t, committed.Epoch, after.Epoch)
	require.Equal(t, committed.InventoryRevision, after.InventoryRevision)
	require.Equal(t, committed.InventoryOperationID, after.InventoryOperationID)
}

// TestMigrateToolSetBindingTimeoutLimit checks the admission timeout boundary and
// the deadline passed to the workflow when the maximum is requested.
func TestMigrateToolSetBindingTimeoutLimit(t *testing.T) {
	r, id, binding, target := workflowToolSetBindingFixture(t)
	now := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
	ctx := apctx.WithFixedClock(r.ctx, now)
	queue := &fakeDisconnectWorkflowClient{instance: &wflib.Instance{InstanceID: "migration"}}
	r.service.wc = queue
	const maximum = 30 * time.Minute

	// An oversized timeout fails locally, leaving the queue untouched.
	_, err := r.service.MigrateToolSetBinding(ctx, binding.ConnectionId, id, target, maximum+time.Nanosecond)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.Empty(t, queue.args)

	// The exact maximum is allowed and becomes part of the queued capture.
	_, err = r.service.MigrateToolSetBinding(ctx, binding.ConnectionId, id, target, maximum)
	require.NoError(t, err)
	require.Len(t, queue.args, 1)
	input, ok := queue.args[0].(migrateToolSetBindingWorkflowInputV1)
	require.True(t, ok)
	require.True(t, now.Add(maximum).Equal(input.Deadline))
}

// TestMigrateToolSetBindingWorkflowRetries checks when each retry is delivered.
//
// The workflow tester normally jumps its virtual clock to the next timer. An
// activity goroutine publishes its result before it stops counting as running,
// though, so the tester can still see it as running when the backoff timer is
// scheduled. The tester then waits out that backoff on the wall clock and leaves
// its virtual clock unchanged. A synctest bubble makes that wait instantaneous
// and exact, so the test can read each backoff from whichever clock carried it.
func TestMigrateToolSetBindingWorkflowRetries(t *testing.T) {
	transient := errors.New("temporary database failure")
	terminal := wflib.NewPermanentError(errors.New("stale capture"))
	for _, tc := range []struct {
		name       string
		deadline   time.Duration
		responses  []error
		deliveries []time.Duration
		wantErr    error
	}{
		{"transient failures recover with backoff", time.Minute, []error{transient, transient, transient, nil}, []time.Duration{0, 3 * time.Second, 7500 * time.Millisecond, 14250 * time.Millisecond}, nil},
		{"next backoff would exceed the deadline", 4 * time.Second, []error{transient, transient}, []time.Duration{0, 3 * time.Second}, transient},
		{"expired input permits only the receipt attempt", -time.Second, []error{transient}, []time.Duration{0}, transient},
		{"permanent failure stops immediately", time.Minute, []error{terminal}, []time.Duration{0}, terminal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Date(2026, 11, 28, 17, 0, 0, 0, time.UTC)
				wf := tester.NewWorkflowTester[any](migrateToolSetBindingWorkflowV1,
					tester.WithInitialTime(start), tester.WithLogger(slog.New(slog.DiscardHandler)))
				input := migrateToolSetBindingWorkflowInputV1{
					BindingID: apid.New(apid.PrefixToolSetBinding), OperationID: "retry-operation",
					ExpectedEpoch: 2, AppliedGeneration: 1, SelectorRevision: 1, TargetGeneration: 2,
					Deadline: start.Add(tc.deadline),
				}

				// Only one clock carries a given backoff, so the larger gap
				// since the previous delivery is that backoff. Do not add the
				// gaps: moving the virtual clock also sleeps for 1ms.
				var deliveries []time.Duration
				var elapsed time.Duration
				lastVirtual, lastBubble := wf.Now(), time.Now()
				recordDelivery := func(testifymock.Arguments) {
					virtual, bubble := wf.Now(), time.Now()
					elapsed += max(virtual.Sub(lastVirtual), bubble.Sub(lastBubble))
					lastVirtual, lastBubble = virtual, bubble
					deliveries = append(deliveries, elapsed)
				}
				for _, response := range tc.responses {
					wf.OnActivityByName(ActivityNameMigrateToolSetBindingApplyV1,
						func(context.Context, migrateToolSetBindingWorkflowInputV1) error { return nil },
						testifymock.Anything, input).
						Return(response).Once().Run(recordDelivery)
				}

				// All retries use the exact persisted capture and the recovery
				// case succeeds after three increasingly spaced failures.
				wf.Execute(context.Background(), input)
				_, err := wf.WorkflowResult()
				if tc.wantErr == nil {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.wantErr.Error())
				}
				wf.AssertExpectations(t)
				require.Equal(t, tc.deliveries, deliveries)
			})
		})
	}
}

// failingToolSetMigrationDB injects a transient write failure after real
// admission and preparation, leaving the real DB available for receipt reads.
type failingToolSetMigrationDB struct {
	database.DB
	err error
}

// ReplaceExplicitToolSetInventory returns the injected error before writing.
func (db failingToolSetMigrationDB) ReplaceExplicitToolSetInventory(
	context.Context,
	database.ToolSetInventoryInstall,
	uint64,
) (*database.ToolSetBinding, error) {
	return nil, db.err
}

// TestMigrateToolSetBindingActivityFailures checks both an exhausted deadline
// and a transient write error before the replacement can commit.
func TestMigrateToolSetBindingActivityFailures(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "transient write failure"
		if expired {
			name = "expired while queued"
		}
		t.Run(name, func(t *testing.T) {
			r, id, before, target := workflowToolSetBindingFixture(t)
			toolsBefore := r.generatedTools(t, before)
			logical, err := r.db.GetToolSet(r.ctx, id)
			require.NoError(t, err)
			input := migrateToolSetBindingWorkflowInputV1{
				BindingID: before.Id, ExpectedEpoch: before.Epoch, AppliedGeneration: *before.AppliedGeneration,
				SelectorRevision: logical.SelectorRevision, TargetGeneration: target,
				OperationID: "failed-migration", Deadline: time.Now().Add(time.Minute),
			}

			failure := errors.New("database write unavailable")
			if expired {
				input.Deadline = time.Now().Add(-time.Second)
			} else {
				r.service.db = failingToolSetMigrationDB{DB: r.db, err: failure}
			}
			err = r.service.applyMigrateToolSetBindingV1(r.ctx, input)
			if expired {
				require.ErrorContains(t, err, "migration timed out")
				require.False(t, wflib.CanRetry(err))
			} else {
				require.ErrorIs(t, err, failure)
				require.True(t, wflib.CanRetry(err))
			}

			// A failed attempt cannot advance its pin or replace any tools.
			after := installedToolSetBindingForMigration(t, r, id, before.ConnectionId)
			require.Equal(t, *before.AppliedGeneration, *after.AppliedGeneration)
			require.Equal(t, before.Epoch, after.Epoch)
			require.Equal(t, before.InventoryRevision, after.InventoryRevision)
			require.Equal(t, before.InventoryOperationID, after.InventoryOperationID)
			require.Equal(t, toolsBefore, r.generatedTools(t, after))
		})
	}
}
