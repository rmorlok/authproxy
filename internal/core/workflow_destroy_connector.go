package core

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/cschleiden/go-workflows/registry"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
)

const (
	WorkflowNameDestroyConnectorV1 = "core.connector.destroy.v1"

	ActivityNameDestroyConnectorPrepareV1    = "core.connector.destroy.prepare.v1"
	ActivityNameDestroyConnectorDisconnectV1 = "core.connector.destroy.disconnect.v1"
	ActivityNameDestroyConnectorVerifyV1     = "core.connector.destroy.verify.v1"
	ActivityNameDestroyConnectorCancelV1     = "core.connector.destroy.cancel.v1"
	ActivityNameDestroyConnectorFinalizeV1   = "core.connector.destroy.finalize.v1"
)

// destroyConnectorWorkflowInputV1 records the original deadline at admission.
// A namespace parent can supply its own earlier deadline. Neither replay nor
// time spent in a worker queue grants a fresh timeout.
type destroyConnectorWorkflowInputV1 struct {
	ConnectorID apid.ID   `json:"connectorId"`
	Deadline    time.Time `json:"deadline"`
}

// destroyConnectorWorkflowV1 closes admission before any cleanup, even when
// the entire remote revocation budget was already spent in the queue. Only
// the transactional finalizer can establish success.
func destroyConnectorWorkflowV1(
	ctx wflib.Context,
	input destroyConnectorWorkflowInputV1,
) error {
	if !input.ConnectorID.HasPrefix(apid.PrefixConnector) ||
		input.Deadline.IsZero() {
		return errors.New("connector destroy requires a connector ID and deadline")
	}

	// A database outage must never bypass preparation or turn a failed local
	// write into a successful task. A fixed interval keeps retries bounded
	// even during an outage that outlives the remote deadline.
	local := wflib.ActivityOptions{
		RetryOptions: wflib.RetryOptions{
			MaxAttempts:        math.MaxInt,
			FirstRetryInterval: 15 * time.Second,
			BackoffCoefficient: 1,
		},
	}
	deleted, err := wflib.ExecuteActivity[bool](
		ctx,
		local,
		ActivityNameDestroyConnectorPrepareV1,
		input.ConnectorID,
	).Get(ctx)
	if err != nil || deleted {
		return err
	}

	if err := waitForDestroyDisconnectV1(ctx, input); err != nil {
		return err
	}

	// Each pass drains a bounded batch. A survivor or a concurrent blocker
	// needs another pass, including after an apparently successful disconnect.
	for {
		done, err := wflib.ExecuteActivity[bool](
			ctx,
			local,
			ActivityNameDestroyConnectorFinalizeV1,
			input.ConnectorID,
		).Get(ctx)
		if err != nil || done {
			return err
		}

		if err := wflib.Sleep(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

// waitForDestroyDisconnectV1 tracks one execution of disconnect-all. A native
// subworkflow future would require waiting for cancellation acknowledgement
// even after expiry. Instead, bound every check by the original deadline and
// use durable timers between checks while disconnect-all awaits its children.
func waitForDestroyDisconnectV1(
	ctx wflib.Context,
	input destroyConnectorWorkflowInputV1,
) error {
	log := wflib.
		Logger(ctx).
		With(
			"connector_id", input.ConnectorID,
			"execution_id", wflib.WorkflowInstance(ctx).ExecutionID,
		)

	var run destroyDisconnectV1
	delay := 250 * time.Millisecond

	for wflib.Now(ctx).Before(input.Deadline) {
		// Retry transient scheduling and inspection failures only while there
		// is time left. A recorded execution is never replaced on retry.
		var err error
		if run.ExecutionID == "" {
			run, err = wflib.ExecuteActivity[destroyDisconnectV1](
				ctx,
				wflib.ActivityOptions{},
				ActivityNameDestroyConnectorDisconnectV1,
				input,
			).Get(ctx)
		} else {
			var done bool
			done, err = wflib.ExecuteActivity[bool](
				ctx,
				wflib.ActivityOptions{},
				ActivityNameDestroyConnectorVerifyV1,
				input,
				run,
			).Get(ctx)
			if err == nil && done {
				return nil
			}
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if err != nil {
			log.Warn("could not start or check disconnect-all", "error", err)
		}

		remaining := input.Deadline.Sub(wflib.Now(ctx))
		if remaining <= 0 {
			break
		}
		timer := wflib.ScheduleTimer(
			ctx,
			min(delay, remaining),
			wflib.WithTimerName("connector-destroy-check"),
		)
		if _, err := timer.Get(ctx); err != nil {
			return err
		}

		delay = min(delay*2, 5*time.Second)
	}

	log.Warn(
		"connector disconnect deadline reached",
		"disconnect_execution_id", run.ExecutionID,
		"owned", run.Owned,
	)
	if run.Owned {
		// Send once to the exact execution. Neither a failed cancellation nor
		// a stalled remote provider may prevent local retirement.
		if _, err := wflib.ExecuteActivity[any](
			ctx,
			wflib.ActivityOptions{},
			ActivityNameDestroyConnectorCancelV1,
			input.ConnectorID,
			run,
		).Get(ctx); err != nil {
			log.Warn("could not request disconnect-all cancellation", "error", err)
		}
	}
	return ctx.Err()
}

// prepareDestroyConnectorV1 closes admission and retires drafts and primaries.
// If a namespace timeout already finished this connector, accept only a
// tombstone that passes the same guarded verification as normal completion.
func (s *service) prepareDestroyConnectorV1(
	ctx context.Context,
	id apid.ID,
) (bool, error) {
	err := s.db.PrepareConnectorDestroy(ctx, id)
	if errors.Is(err, database.ErrNotFound) {
		err = s.db.FinalizeConnectorDestroy(ctx, id)
		if err == nil {
			return true, nil
		}
	}
	if errors.Is(err, database.ErrNotFound) ||
		errors.Is(err, database.ErrProtected) {
		return false, wflib.NewPermanentError(err)
	}

	return false, err
}

// registerDestroyConnectorWorkflow keeps destruction separate from archive so
// replay of a previously accepted archive never schedules a soft delete.
func (s *service) registerDestroyConnectorWorkflow(worker workflowRegistrar) error {
	if err := worker.RegisterWorkflow(
		destroyConnectorWorkflowV1,
		registry.WithName(WorkflowNameDestroyConnectorV1),
	); err != nil {
		return err
	}

	for _, a := range []struct {
		name string
		fn   wflib.Activity
	}{
		{ActivityNameDestroyConnectorPrepareV1, s.prepareDestroyConnectorV1},
		{ActivityNameDestroyConnectorDisconnectV1, s.disconnectDestroyConnectorV1},
		{ActivityNameDestroyConnectorVerifyV1, s.verifyDestroyConnectorV1},
		{ActivityNameDestroyConnectorCancelV1, s.cancelDestroyConnectorV1},
		{ActivityNameDestroyConnectorFinalizeV1, s.finalizeDestroyConnectorV1},
	} {
		if err := worker.RegisterActivity(a.fn, registry.WithName(a.name)); err != nil {
			return err
		}
	}

	return nil
}
