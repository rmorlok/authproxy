package core

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/cschleiden/go-workflows/registry"
	"github.com/cschleiden/go-workflows/tester"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/httperr"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestDisconnectConnectorConnectionsWorkflowV1ExecutesChildWorkflows(t *testing.T) {
	connectorID := apid.New(apid.PrefixConnector)
	connectionIDs := []apid.ID{
		apid.New(apid.PrefixConnection),
		apid.New(apid.PrefixConnection),
	}
	workflowTester := tester.NewWorkflowTester[any](disconnectConnectorConnectionsWorkflowV1)

	listActivity := func(context.Context, apid.ID) ([]apid.ID, error) {
		return connectionIDs, nil
	}
	forceActivity := func(context.Context, []apid.ID) error {
		return nil
	}
	childWorkflow := func(wflib.Context, disconnectConnectionWorkflowInputV1) error {
		return nil
	}

	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsListConnectionsV1,
			listActivity,
			testifymock.Anything,
			connectorID,
		).
		Return(connectionIDs, nil).
		Once()
	for _, connectionID := range connectionIDs {
		workflowTester.
			OnSubWorkflowByName(
				WorkflowNameDisconnectConnectionV1,
				childWorkflow,
				testifymock.Anything,
				disconnectConnectionWorkflowInputV1{
					ConnectionID: connectionID,
					Timeout:      time.Minute - disconnectConnectorConnectionsParentReserve,
				},
			).
			Return(nil).
			Once()
	}
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsForceRemainingV1,
			forceActivity,
			testifymock.Anything,
			testifymock.Anything,
		).
		Return(nil).
		Maybe()

	workflowTester.Execute(context.Background(), disconnectConnectorConnectionsWorkflowInputV1{
		ConnectorID: connectorID,
		Timeout:     time.Minute,
	})

	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.NoError(t, err)
	workflowTester.AssertExpectations(t)
}

func TestDisconnectConnectorConnectionsWorkflowV1ForcesFailedChildren(t *testing.T) {
	connectorID := apid.New(apid.PrefixConnector)
	connectionID := apid.New(apid.PrefixConnection)
	workflowTester := tester.NewWorkflowTester[any](disconnectConnectorConnectionsWorkflowV1)

	listActivity := func(context.Context, apid.ID) ([]apid.ID, error) {
		return []apid.ID{connectionID}, nil
	}
	forceActivity := func(context.Context, []apid.ID) error {
		return nil
	}
	childWorkflow := func(wflib.Context, disconnectConnectionWorkflowInputV1) error {
		return errors.New("child failed")
	}

	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsListConnectionsV1,
			listActivity,
			testifymock.Anything,
			connectorID,
		).
		Return([]apid.ID{connectionID}, nil).
		Once()
	workflowTester.
		OnSubWorkflowByName(
			WorkflowNameDisconnectConnectionV1,
			childWorkflow,
			testifymock.Anything,
			disconnectConnectionWorkflowInputV1{
				ConnectionID: connectionID,
				Timeout:      time.Minute - disconnectConnectorConnectionsParentReserve,
			},
		).
		Return(nil, errors.New("child failed")).
		Once()
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsForceRemainingV1,
			forceActivity,
			testifymock.Anything,
			[]apid.ID{connectionID},
		).
		Return(nil).
		Once()

	workflowTester.Execute(context.Background(), disconnectConnectorConnectionsWorkflowInputV1{
		ConnectorID: connectorID,
		Timeout:     time.Minute,
	})

	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.NoError(t, err)
	workflowTester.AssertExpectations(t)
}

func TestDisconnectConnectorConnectionsWorkflowV1ForcesRemainingOnTimeout(t *testing.T) {
	connectorID := apid.New(apid.PrefixConnector)
	connectionID := apid.New(apid.PrefixConnection)
	workflowTester := tester.NewWorkflowTester[any](disconnectConnectorConnectionsWorkflowV1)

	listActivity := func(context.Context, apid.ID) ([]apid.ID, error) {
		return []apid.ID{connectionID}, nil
	}
	forceActivity := func(context.Context, []apid.ID) error {
		return nil
	}
	childWorkflow := func(ctx wflib.Context, _ disconnectConnectionWorkflowInputV1) error {
		return wflib.Sleep(ctx, time.Hour)
	}

	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsListConnectionsV1,
			listActivity,
			testifymock.Anything,
			connectorID,
		).
		Return([]apid.ID{connectionID}, nil).
		Once()
	require.NoError(t, workflowTester.Registry().RegisterWorkflow(childWorkflow, registry.WithName(WorkflowNameDisconnectConnectionV1)))
	workflowTester.
		OnActivityByName(
			ActivityNameDisconnectConnectorConnectionsForceRemainingV1,
			forceActivity,
			testifymock.Anything,
			[]apid.ID{connectionID},
		).
		Return(nil).
		Once()

	workflowTester.Execute(context.Background(), disconnectConnectorConnectionsWorkflowInputV1{
		ConnectorID: connectorID,
		Timeout:     time.Millisecond,
	})

	require.True(t, workflowTester.WorkflowFinished())
	_, err := workflowTester.WorkflowResult()
	require.NoError(t, err)
	workflowTester.AssertExpectations(t)
}

func TestDisconnectConnectorConnectionChildWorkflowInstanceIDUsesConnectionWorkflowID(t *testing.T) {
	connectionID := apid.New(apid.PrefixConnection)
	require.Equal(
		t,
		WorkflowNameDisconnectConnectionV1+":"+connectionID.String(),
		disconnectConnectionWorkflowInstanceID(connectionID),
	)
}

func TestDisconnectConnectorConnectionChildTimeout(t *testing.T) {
	require.Equal(t, 55*time.Second, disconnectConnectorConnectionChildTimeout(time.Minute))
	require.Equal(t, 5*time.Second, disconnectConnectorConnectionChildTimeout(5*time.Second))
	require.Equal(t, time.Second, disconnectConnectorConnectionChildTimeout(time.Second))
}

func TestDisconnectConnectorConnectionsWorkflowInstanceID(t *testing.T) {
	connectorID := apid.New(apid.PrefixConnector)
	require.Equal(
		t,
		WorkflowNameDisconnectConnectorConnectionsV1+":"+connectorID.String(),
		disconnectConnectorConnectionsWorkflowInstanceID(connectorID),
	)
}

func TestRegisterDisconnectConnectorConnectionsWorkflowV1DurableNames(t *testing.T) {
	reg := registry.New()
	svc := &service{}

	require.NoError(t, svc.registerDisconnectConnectorConnectionsWorkflow(reg))

	_, err := reg.GetWorkflow(WorkflowNameDisconnectConnectorConnectionsV1)
	require.NoError(t, err)

	_, err = reg.GetActivity(ActivityNameDisconnectConnectorConnectionsListConnectionsV1)
	require.NoError(t, err)

	_, err = reg.GetActivity(ActivityNameDisconnectConnectorConnectionsForceRemainingV1)
	require.NoError(t, err)
}

// TestDisconnectConnectorConnectionsStartFailure checks that a missing client
// or failed admission cannot produce a task token for an unconfirmed execution.
func TestDisconnectConnectorConnectionsStartFailure(t *testing.T) {
	ctx := t.Context()
	id := apid.New(apid.PrefixConnector)
	opts := iface.ConnectorLifecycleOptions{Timeout: time.Minute}

	// An unavailable backend cannot issue a new task or authorize a join.
	svc := &service{}
	task, err := svc.DisconnectConnectorConnections(ctx, id, opts)
	require.ErrorContains(t, err, "workflow client is not configured")
	require.Nil(t, task)

	unavailable := errors.New("unavailable")
	starter := &fakeDisconnectWorkflowClient{err: unavailable}
	svc.wc = starter
	task, err = svc.DisconnectConnectorConnections(ctx, id, opts)
	require.ErrorIs(t, err, unavailable)
	require.Nil(t, task)

	// A colliding ID must not expose a different target's execution.
	starter.err = apworkflows.ErrWorkflowTargetMismatch
	task, err = svc.DisconnectConnectorConnections(ctx, id, opts)
	var conflict *httperr.Error
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, http.StatusConflict, conflict.Status)
	require.Nil(t, task)
}

// TestDisconnectConnectorConnectionsStartsWorkflow checks the stable ID
// and the proposed input sent to the shared workflow starter.
func TestDisconnectConnectorConnectionsStartsWorkflow(t *testing.T) {
	ctx := context.Background()
	connectorID := apid.New(apid.PrefixConnector)
	workflowClient := &fakeDisconnectWorkflowClient{
		instance: &wflib.Instance{
			InstanceID:  "workflow-instance",
			ExecutionID: "workflow-execution",
		},
	}
	svc := &service{wc: workflowClient}

	taskInfo, err := svc.DisconnectConnectorConnections(ctx, connectorID, iface.ConnectorLifecycleOptions{
		Timeout: 5 * time.Minute,
	})
	require.NoError(t, err)
	require.NotNil(t, taskInfo)
	require.Equal(t, WorkflowNameDisconnectConnectorConnectionsV1, taskInfo.WorkflowName)
	require.Equal(t, apworkflows.DefaultQueue, workflowClient.options.Queue)
	require.Equal(t, WorkflowNameDisconnectConnectorConnectionsV1, workflowClient.workflow)
	require.Len(t, workflowClient.args, 1)
	require.Equal(t, disconnectConnectorConnectionsWorkflowInstanceID(connectorID), workflowClient.options.InstanceID)

	input, ok := workflowClient.args[0].(disconnectConnectorConnectionsWorkflowInputV1)
	require.True(t, ok)
	require.Equal(t, connectorID, input.ConnectorID)
	require.Equal(t, 5*time.Minute, input.Timeout)
}
