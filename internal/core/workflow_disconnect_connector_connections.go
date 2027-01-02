package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cschleiden/go-workflows/registry"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

const (
	WorkflowNameDisconnectConnectorConnectionsV1 = "core.connector.disconnect_all.v1"

	ActivityNameDisconnectConnectorConnectionsListConnectionsV1 = "core.connector.disconnect_all.list_connections.v1"
	ActivityNameDisconnectConnectorConnectionsForceRemainingV1  = "core.connector.disconnect_all.force_remaining.v1"

	disconnectConnectorConnectionsParentReserve = 5 * time.Second
)

// disconnectConnectorConnectionsWorkflowInputV1 records the target and the
// allocation of responsibility for failed child workflows at submission.
type disconnectConnectorConnectionsWorkflowInputV1 struct {
	ConnectorID apid.ID       `json:"connectorId"` // The connector id for which all connections will be disconnected
	Timeout     time.Duration `json:"timeout"`     // Maximum time before remaining child disconnects are forced terminal.
	// Only destroy sets this. Existing histories and standalone requests
	// keep the original force-remaining command on child failure.
	DeferForceToDestroy bool `json:"deferForceToDestroy,omitempty"`
}

// disconnectConnectorConnectionsStart identifies a single connector across
// retries. The first caller's timeout remains part of the persisted input.
func disconnectConnectorConnectionsStart(
	connectorID apid.ID,
	opts iface.ConnectorLifecycleOptions,
) apworkflows.WorkflowStart {
	return apworkflows.NewWorkflowStart(
		disconnectConnectorConnectionsWorkflowInstanceID(connectorID),
		WorkflowNameDisconnectConnectorConnectionsV1,
		disconnectConnectorConnectionsWorkflowInputV1{
			ConnectorID: connectorID,
			Timeout:     opts.Timeout,
		},
		func(original, requested disconnectConnectorConnectionsWorkflowInputV1) bool {
			return original.ConnectorID == requested.ConnectorID
		},
	)
}

// disconnectConnectorConnectionsWorkflowInstanceID is stable across requests
// and child workflow starts. Each new run gets a distinct execution ID.
func disconnectConnectorConnectionsWorkflowInstanceID(connectorID apid.ID) string {
	return fmt.Sprintf("%s:%s", WorkflowNameDisconnectConnectorConnectionsV1, connectorID)
}

func disconnectConnectorConnectionsWorkflowV1(
	ctx wflib.Context,
	input disconnectConnectorConnectionsWorkflowInputV1,
) error {
	connectionIDs, err := wflib.ExecuteActivity[[]apid.ID](
		ctx,
		wflib.DefaultActivityOptions,
		ActivityNameDisconnectConnectorConnectionsListConnectionsV1,
		input.ConnectorID,
	).Get(ctx)
	if err != nil {
		return err
	}
	if len(connectionIDs) == 0 {
		return nil
	}

	childCtx, cancelChildren := wflib.WithCancel(ctx)
	defer cancelChildren()

	pending := make(map[apid.ID]wflib.Future[any], len(connectionIDs))
	childTimeout := disconnectConnectorConnectionChildTimeout(input.Timeout)
	for _, connectionID := range connectionIDs {
		pending[connectionID] = wflib.CreateSubWorkflowInstance[any](
			childCtx,
			wflib.SubWorkflowOptions{
				InstanceID: disconnectConnectionWorkflowInstanceID(connectionID),
				Queue:      apworkflows.DefaultQueue,
			},
			WorkflowNameDisconnectConnectionV1,
			disconnectConnectionWorkflowInputV1{
				ConnectionID: connectionID,
				Timeout:      childTimeout,
			},
		)
	}

	timerCtx, cancelTimer := wflib.WithCancel(ctx)
	timer := wflib.ScheduleTimer(
		timerCtx,
		input.Timeout,
		wflib.WithTimerName("disconnect-all-timeout"),
	)
	defer cancelTimer()

	connectionsToForce := make([]apid.ID, 0)
	timedOut := false

	// Loop until all workflows resolve, the timer expires, or a child workflow errors.
	for len(pending) > 0 && !timedOut {
		// Add a select case for the time for this iteration
		cases := make([]wflib.SelectCase, 0, len(pending)+1)
		cases = append(cases, wflib.Await(timer, func(_ wflib.Context, _ wflib.Future[any]) {
			timedOut = true
			cancelChildren()
		}))

		// Add a select case for each pending workflow
		for connectionID, future := range pending {
			id := connectionID
			f := future
			cases = append(cases, wflib.Await(f, func(ctx wflib.Context, future wflib.Future[any]) {
				if _, err := future.Get(ctx); err != nil {
					connectionsToForce = append(connectionsToForce, id)
				}
				delete(pending, id)
			}))
		}
		wflib.Select(ctx, cases...)
	}

	// Did everything finish without needing forced finalization?
	if len(pending) == 0 && len(connectionsToForce) == 0 {
		cancelTimer()
		return nil
	}

	// Not everything finished, force the remaining connections to the disconnected state
	for connectionID, future := range pending {
		_, _ = future.Get(ctx)
		connectionsToForce = append(connectionsToForce, connectionID)
	}

	if len(connectionsToForce) == 0 {
		return nil
	}

	// A duplicate child start can mean an independent disconnect is still
	// revoking credentials. Report the incomplete batch to destroy, which
	// waits for those executions before forcing any survivors locally.
	if input.DeferForceToDestroy {
		return fmt.Errorf("%d connection disconnects need verification by connector destroy", len(connectionsToForce))
	}

	_, err = wflib.ExecuteActivity[any](
		ctx,
		wflib.DefaultActivityOptions,
		ActivityNameDisconnectConnectorConnectionsForceRemainingV1,
		connectionsToForce,
	).Get(ctx)
	return err
}

func disconnectConnectorConnectionChildTimeout(parentTimeout time.Duration) time.Duration {
	if parentTimeout <= disconnectConnectorConnectionsParentReserve {
		return parentTimeout
	}
	return parentTimeout - disconnectConnectorConnectionsParentReserve
}

// listDisconnectConnectorConnectionsV1 is the activity to list all connections that are relevant to
// disconnecting a connector
func (s *service) listDisconnectConnectorConnectionsV1(
	ctx context.Context,
	connectorID apid.ID,
) ([]apid.ID, error) {
	log := s.logger.With(
		"workflow", WorkflowNameDisconnectConnectorConnectionsV1,
		"activity", ActivityNameDisconnectConnectorConnectionsListConnectionsV1,
	)
	log.Info("starting list connections to disconnect")
	defer log.Info("finished list connections to disconnect")

	if connectorID == apid.Nil {
		return nil, fmt.Errorf("connector id not specified")
	}
	if err := connectorID.ValidatePrefix(apid.PrefixConnector); err != nil {
		return nil, err
	}

	var connectionIDs []apid.ID
	err := s.db.ListConnectionsBuilder().
		WithDeletedHandling(database.DeletedHandlingExclude).
		ForConnectorId(connectorID).
		ForStates(disconnectConnectorConnectionsRelevantStates()).
		Enumerate(ctx, func(page pagination.PageResult[database.Connection]) (pagination.KeepGoing, error) {
			for _, conn := range page.Results {
				log.Info("enqueueing connection for disconnect then removal", "connectionID", conn.Id)
				if conn.State != database.ConnectionStateDisconnecting {
					if err := s.db.SetConnectionState(ctx, conn.Id, database.ConnectionStateDisconnecting); err != nil {
						log.Error("failed to set connection state", "connectionID", conn.Id, "error", err)
						return pagination.Stop, err
					}
				}
				connectionIDs = append(connectionIDs, conn.Id)
			}
			return pagination.Continue, nil
		})

	if err != nil {
		return nil, err
	}

	return connectionIDs, nil
}

// forceRemainingDisconnectConnectorConnectionsV1 is the activity to force connections to the disconnected state
// if they failed to disconnect within the time allowed.
func (s *service) forceRemainingDisconnectConnectorConnectionsV1(
	ctx context.Context,
	connectionIDs []apid.ID,
) error {
	log := s.logger.With(
		"workflow", WorkflowNameDisconnectConnectorConnectionsV1,
		"activity", ActivityNameDisconnectConnectorConnectionsForceRemainingV1,
	)
	log.Info("starting force connection disconnect")
	defer log.Info("finished force connection disconnect")

	for _, id := range connectionIDs {
		log.Warn("forcing connection to disconnected state then deleting", "connectionID", id)

		if id == apid.Nil {
			return fmt.Errorf("connection id not specified")
		}
		if err := id.ValidatePrefix(apid.PrefixConnection); err != nil {
			return err
		}

		if err := s.db.SetConnectionState(
			ctx,
			id,
			database.ConnectionStateDisconnected,
		); err != nil && !errors.Is(err, database.ErrNotFound) {
			log.Error("failed to set connection state to disconnected", "connectionID", id, "error", err)
			return err
		}
		if err := s.db.DeleteConnection(ctx, id); err != nil &&
			!errors.Is(err, database.ErrNotFound) {
			log.Error("failed to delete connection", "connectionID", id, "error", err)
			return err
		}
	}

	return nil
}

// disconnectConnectorConnectionsRelevantStates returns the states that are relevant to disconnecting a connector.
// This includes connections that are in process of disconnecting. These can either finish during the workflow
// or they will be forced state and deleted.
func disconnectConnectorConnectionsRelevantStates() []database.ConnectionState {
	return []database.ConnectionState{
		database.ConnectionStateSetup,
		database.ConnectionStateConfigured,
		database.ConnectionStateDisabled,
		database.ConnectionStateDisconnecting,
	}
}

func (s *service) registerDisconnectConnectorConnectionsWorkflow(worker workflowRegistrar) error {
	if err := worker.RegisterWorkflow(
		disconnectConnectorConnectionsWorkflowV1,
		registry.WithName(WorkflowNameDisconnectConnectorConnectionsV1),
	); err != nil {
		return err
	}
	if err := worker.RegisterActivity(
		s.listDisconnectConnectorConnectionsV1,
		registry.WithName(ActivityNameDisconnectConnectorConnectionsListConnectionsV1),
	); err != nil {
		return err
	}
	return worker.RegisterActivity(
		s.forceRemainingDisconnectConnectorConnectionsV1,
		registry.WithName(ActivityNameDisconnectConnectorConnectionsForceRemainingV1),
	)
}
