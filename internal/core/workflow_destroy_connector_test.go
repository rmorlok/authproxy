package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/registry"
	"github.com/cschleiden/go-workflows/tester"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/stretchr/testify/require"
)

// TestRegisterDestroyConnectorWorkflowV1DurableNames pins the names persisted
// in existing histories independently of the constants used to register them.
func TestRegisterDestroyConnectorWorkflowV1DurableNames(t *testing.T) {
	reg := registry.New()
	svc := &service{}
	require.NoError(t, svc.registerDestroyConnectorWorkflow(reg))
	_, err := reg.GetWorkflow("core.connector.destroy.v1")
	require.NoError(t, err)
	for _, step := range []string{"prepare", "disconnect", "verify", "cancel", "finalize"} {
		_, err := reg.GetActivity("core.connector.destroy." + step + ".v1")
		require.NoError(t, err)
	}
}

// TestDestroyConnectorWorkflowV1Deadline exercises the same absolute budget
// across discovery, observation and backoff without waiting for a real timeout.
func TestDestroyConnectorWorkflowV1Deadline(t *testing.T) {
	for _, tc := range []struct {
		name         string
		run          destroyDisconnectV1
		discoveryErr error
	}{
		{name: "discovery unavailable", discoveryErr: errors.New("unavailable")},
		{name: "observed disconnect-all", run: destroyDisconnectV1{ExecutionID: "joined"}},
		{name: "owned disconnect-all", run: destroyDisconnectV1{ExecutionID: "created", Owned: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
			input := destroyConnectorWorkflowInputV1{ConnectorID: apid.New(apid.PrefixConnector), Deadline: start.Add(11 * time.Second)}
			wt := tester.NewWorkflowTester[any](destroyConnectorWorkflowV1, tester.WithInitialTime(start))
			register := func(name string, activity wflib.Activity) {
				require.NoError(t, wt.Registry().RegisterActivity(activity, registry.WithName(name)))
			}
			// An owned execution can refuse cancellation. Even then, force
			// cleanup at the deadline without waiting for acknowledgement.
			var canceled []destroyDisconnectV1
			var discoveries, checks, finalized int
			register(ActivityNameDestroyConnectorPrepareV1, func(context.Context, apid.ID) (bool, error) {
				return false, nil
			})
			register(ActivityNameDestroyConnectorDisconnectV1, func(context.Context, destroyConnectorWorkflowInputV1) (destroyDisconnectV1, error) {
				discoveries++
				return tc.run, tc.discoveryErr
			})
			register(ActivityNameDestroyConnectorVerifyV1, func(context.Context, destroyConnectorWorkflowInputV1, destroyDisconnectV1) (bool, error) {
				checks++
				return false, nil
			})
			register(ActivityNameDestroyConnectorCancelV1, func(_ context.Context, _ apid.ID, run destroyDisconnectV1) error {
				canceled = append(canceled, run)
				return errors.New("unavailable")
			})
			register(ActivityNameDestroyConnectorFinalizeV1, func(context.Context, apid.ID) (bool, error) {
				finalized++
				return true, nil
			})

			wt.Execute(t.Context(), input)
			_, err := wt.WorkflowResult()
			require.NoError(t, err)
			require.Equal(t, input.Deadline, wt.Now())
			require.Equal(t, 1, finalized)
			if tc.run.Owned {
				require.Equal(t, []destroyDisconnectV1{tc.run}, canceled)
			} else {
				require.Empty(t, canceled)
			}
			// Once an execution has been recorded, only that run is checked.
			if tc.run.ExecutionID != "" {
				require.Equal(t, 1, discoveries)
				require.Greater(t, checks, 1)
			} else {
				require.Greater(t, discoveries, 1)
				require.Zero(t, checks)
			}
		})
	}
}

// TestDestroyConnectorWorkflowV1Expired checks that queue delay never skips
// admission closure and the remote deadline never bounds local write retries.
func TestDestroyConnectorWorkflowV1Expired(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	wt := tester.NewWorkflowTester[any](destroyConnectorWorkflowV1, tester.WithInitialTime(now))
	var calls []string
	// Simulate a lost prepare result, a local failure, and one remaining
	// page. No disconnect work may start with an exhausted budget.
	require.NoError(t, wt.Registry().RegisterActivity(func(context.Context, apid.ID) (bool, error) {
		calls = append(calls, "prepare")
		if len(calls) == 1 {
			return false, errors.New("response lost")
		}
		return false, nil
	}, registry.WithName(ActivityNameDestroyConnectorPrepareV1)))
	require.NoError(t, wt.Registry().RegisterActivity(func(context.Context, apid.ID) (bool, error) {
		calls = append(calls, "finalize")
		if len(calls) == 3 {
			return false, errors.New("database unavailable")
		}
		return len(calls) >= 5, nil
	}, registry.WithName(ActivityNameDestroyConnectorFinalizeV1)))

	wt.Execute(t.Context(), destroyConnectorWorkflowInputV1{ConnectorID: apid.New(apid.PrefixConnector), Deadline: now.Add(-time.Minute)})
	_, err := wt.WorkflowResult()
	require.NoError(t, err)
	require.Equal(t, []string{"prepare", "prepare", "finalize", "finalize", "finalize"}, calls)
}

// TestDestroyConnectorDisconnectAdmission confirms budget and ownership
// after a child start is committed but its activity result is lost.
func TestDestroyConnectorDisconnectAdmission(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	ctx := apctx.WithFixedClock(t.Context(), now)
	svc, runtime := newDestroyConnectorTestService(t)
	wc := client.New(runtime.Backend())
	id := apid.New(apid.PrefixConnector)
	upsertConnectorGeneration(t, svc.db, id, 1, database.ConnectorGenerationStatePrimary)
	require.NoError(t, svc.db.PrepareConnectorDestroy(ctx, id))
	input := destroyConnectorWorkflowInputV1{ConnectorID: id, Deadline: now.Add(time.Minute)}

	// The child only gets the remaining time less the parent's reserve.
	later := apctx.WithFixedClock(ctx, now.Add(40*time.Second))
	run, err := svc.disconnectDestroyConnectorV1(later, input)
	require.NoError(t, err)
	require.True(t, run.Owned)
	active, err := wc.GetActiveWorkflowInstance(ctx, disconnectConnectorConnectionsWorkflowInstanceID(id))
	require.NoError(t, err)
	var child disconnectConnectorConnectionsWorkflowInputV1
	require.NoError(t, runtime.Backend().Options().Converter.From(active.Inputs[0], &child))
	require.Equal(t, 20*time.Second-disconnectConnectorConnectionsParentReserve, child.Timeout)
	require.True(t, child.DeferForceToDestroy)

	// Redelivery after an ambiguous start must join without taking ownership.
	joined, err := svc.disconnectDestroyConnectorV1(later, input)
	require.NoError(t, err)
	require.Equal(t, destroyDisconnectV1{ExecutionID: run.ExecutionID}, joined)
	_, err = svc.disconnectDestroyConnectorV1(apctx.WithFixedClock(ctx, input.Deadline), input)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
