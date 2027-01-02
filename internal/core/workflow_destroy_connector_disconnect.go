package core

import (
	"context"
	"errors"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	wfcore "github.com/cschleiden/go-workflows/core"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/core/iface"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/util/pagination"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

// destroyDisconnectV1 is the durable reference returned by discovery. Only a
// confirmed create grants cancellation authority. After a lost start response
// the retry conservatively treats the recovered run as someone else's.
type destroyDisconnectV1 struct {
	ExecutionID string `json:"executionId"`
	Owned       bool   `json:"owned"`
}

// disconnectDestroyConnectorV1 joins existing work or starts disconnect-all
// with the remaining budget. No provider call runs inside the parent activity.
func (s *service) disconnectDestroyConnectorV1(
	ctx context.Context, input destroyConnectorWorkflowInputV1,
) (destroyDisconnectV1, error) {
	remaining := input.Deadline.Sub(apctx.GetClock(ctx).Now())
	ctx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return destroyDisconnectV1{}, err
	}

	start := disconnectConnectorConnectionsStart(
		input.ConnectorID,
		iface.ConnectorLifecycleOptions{},
	)
	instance, err := s.wc.CreateWorkflowInstance(
		ctx,
		client.WorkflowInstanceOptions{
			InstanceID: start.InstanceID,
			Queue:      apworkflows.DefaultQueue,
		},
		start.Name,
		disconnectConnectorConnectionsWorkflowInputV1{
			ConnectorID:         input.ConnectorID,
			Timeout:             disconnectConnectorConnectionChildTimeout(remaining),
			DeferForceToDestroy: true,
		},
	)
	if errors.Is(err, backend.ErrInstanceAlreadyExists) {
		// The existing disconnect-all may finish before this lookup.
		// ObserveOnly prevents starting a replacement in that race. Leave
		// Owned false so destroy won't cancel a run it only observed.
		start.ObserveOnly = true
		instance, err = s.wc.StartOrObserveWorkflowInstance(ctx, start)
		if err == nil {
			return destroyDisconnectV1{ExecutionID: instance.ExecutionID}, nil
		}
	}
	if err != nil {
		return destroyDisconnectV1{}, err
	}

	return destroyDisconnectV1{
		ExecutionID: instance.ExecutionID,
		Owned:       true,
	}, nil
}

// hasActiveDisconnectV1 distinguishes a running disconnect from a connection
// left in disconnecting by a failed submission. Only the former needs a wait.
func (s *service) hasActiveDisconnectV1(
	ctx context.Context,
	connectorID apid.ID,
) (bool, error) {
	active := false
	err := s.db.
		ListConnectionsBuilder().
		ForConnectorId(connectorID).
		ForState(database.ConnectionStateDisconnecting).
		Enumerate(ctx, func(page pagination.PageResult[database.Connection]) (pagination.KeepGoing, error) {
			for _, c := range page.Results {
				start := apworkflows.NewWorkflowStart(
					disconnectConnectionWorkflowInstanceID(c.Id),
					WorkflowNameDisconnectConnectionV1,
					disconnectConnectionWorkflowInputV1{
						ConnectionID: c.Id,
					},
					func(a, b disconnectConnectionWorkflowInputV1) bool {
						return a.ConnectionID == b.ConnectionID
					},
				)
				// A failed submission can leave a connection in disconnecting.
				// Check for work to wait on without launching a new disconnect
				// for a row that only needs local cleanup.
				start.ObserveOnly = true

				_, err := s.wc.StartOrObserveWorkflowInstance(ctx, start)
				if errors.Is(err, backend.ErrInstanceNotFound) {
					continue
				}

				active = err == nil

				return pagination.Stop, err
			}

			return pagination.Continue, nil
		})

	return active, err
}

// verifyDestroyConnectorV1 polls exactly the execution recorded in history.
// Success, failure and retention all lead to a fresh local scan. None of
// these outcomes alone establishes that the connector has been destroyed.
func (s *service) verifyDestroyConnectorV1(
	ctx context.Context, input destroyConnectorWorkflowInputV1, run destroyDisconnectV1,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, input.Deadline.Sub(apctx.GetClock(ctx).Now()))
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	instance := wfcore.NewWorkflowInstance(disconnectConnectorConnectionsWorkflowInstanceID(input.ConnectorID), run.ExecutionID)
	state, err := s.wc.GetWorkflowInstanceState(ctx, instance)
	if !errors.Is(err, backend.ErrInstanceNotFound) && (err != nil || state == wfcore.WorkflowInstanceStateActive) {
		return false, err
	}

	// An independent disconnect may have won admission for any one of
	// the children. Wait for it here so other children can run in parallel.
	active, err := s.hasActiveDisconnectV1(ctx, input.ConnectorID)
	return !active, err
}

// cancelDestroyConnectorV1 makes one bounded request for an owned execution.
// Acknowledgement and provider cancellation are outside the local delete path.
func (s *service) cancelDestroyConnectorV1(ctx context.Context, id apid.ID, run destroyDisconnectV1) error {
	if !run.Owned || run.ExecutionID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	instance := wfcore.NewWorkflowInstance(disconnectConnectorConnectionsWorkflowInstanceID(id), run.ExecutionID)
	state, err := s.wc.GetWorkflowInstanceState(ctx, instance)
	if err != nil || state != wfcore.WorkflowInstanceStateActive {
		return err
	}
	return s.wc.CancelWorkflowInstance(ctx, instance)
}
