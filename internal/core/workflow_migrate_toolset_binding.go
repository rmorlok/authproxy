package core

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cschleiden/go-workflows/backend"
	"github.com/cschleiden/go-workflows/client"
	"github.com/cschleiden/go-workflows/registry"
	wflib "github.com/cschleiden/go-workflows/workflow"
	"github.com/google/uuid"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/apid"
	"github.com/rmorlok/authproxy/internal/database"
	schemaapi "github.com/rmorlok/authproxy/internal/schema/api"
	"github.com/rmorlok/authproxy/internal/tasks"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

const (
	// WorkflowNameMigrateToolSetBindingV1 identifies the persisted workflow.
	WorkflowNameMigrateToolSetBindingV1 = "core.toolset_binding.migrate.v1"

	// ActivityNameMigrateToolSetBindingApplyV1 identifies the persisted activity.
	ActivityNameMigrateToolSetBindingApplyV1 = "core.toolset_binding.migrate.apply.v1"

	// defaultToolSetBindingMigrationTimeout includes queue time and retries.
	defaultToolSetBindingMigrationTimeout = 10 * time.Minute

	// maxToolSetBindingMigrationTimeout caps the caller-supplied deadline for
	// migration work.
	maxToolSetBindingMigrationTimeout = schemaapi.ConnectionToolSetMigrationMaxTimeoutSeconds * time.Second

	// toolSetMigrationReceiptTimeout bounds the read-only check after a failed
	// attempt, including attempts that exhausted the write deadline.
	toolSetMigrationReceiptTimeout = 5 * time.Second
)

// migrateToolSetBindingWorkflowInputV1 persists the admission fence. Activities
// replay it verbatim across retries and worker restarts. The operation ID is
// unique per enqueue, while the deadline is shared across all deliveries.
type migrateToolSetBindingWorkflowInputV1 struct {
	BindingID         apid.ID   `json:"bindingId"`
	ExpectedEpoch     uint64    `json:"expectedEpoch"`
	AppliedGeneration uint64    `json:"appliedGeneration"`
	SelectorRevision  uint64    `json:"selectorRevision"`
	TargetGeneration  uint64    `json:"targetGeneration"`
	OperationID       string    `json:"operationId"`
	Deadline          time.Time `json:"deadline"`
}

// MigrateToolSetBinding admits one migration and returns a tracking reference
// once the workflow is durably accepted. Authorization belongs to the caller.
func (s *service) MigrateToolSetBinding(
	ctx context.Context,
	connectionID, toolSetID apid.ID,
	targetGeneration uint64,
	timeout time.Duration,
) (*tasks.TaskInfo, error) {
	if timeout < 0 {
		return nil, fmt.Errorf("%w: migration timeout must be positive when supplied", ErrInvalidArgument)
	}
	if timeout > maxToolSetBindingMigrationTimeout {
		return nil, fmt.Errorf("%w: migration timeout must be at most %s", ErrInvalidArgument, maxToolSetBindingMigrationTimeout)
	}
	if timeout == 0 {
		timeout = defaultToolSetBindingMigrationTimeout
	}
	if s.wc == nil {
		return nil, errors.New("workflow client is not configured")
	}

	capture, err := s.captureToolSetBindingMigration(
		ctx,
		connectionID,
		toolSetID,
		targetGeneration,
	)
	if err != nil {
		return nil, err
	}

	// The binding lifetime is the backend's duplicate check key. Starts
	// racing that check still have to pass the inventory epoch fence.
	instance, err := s.wc.CreateWorkflowInstance(
		ctx,
		client.WorkflowInstanceOptions{
			InstanceID: WorkflowNameMigrateToolSetBindingV1 + ":" + capture.bindingID.String(),
			Queue:      apworkflows.DefaultQueue,
		},
		WorkflowNameMigrateToolSetBindingV1,
		migrateToolSetBindingWorkflowInputV1{
			BindingID:         capture.bindingID,
			ExpectedEpoch:     capture.epoch,
			AppliedGeneration: capture.appliedGeneration,
			SelectorRevision:  capture.selectorRevision,
			TargetGeneration:  capture.targetGeneration,
			OperationID:       uuid.NewString(),
			Deadline:          apctx.GetClock(ctx).Now().Add(timeout),
		},
	)
	if errors.Is(err, backend.ErrInstanceAlreadyExists) {
		return nil, fmt.Errorf("%w: a migration is already running for this ToolSet binding", ErrToolSetConflict)
	}
	if err != nil {
		return nil, err
	}

	return tasks.FromWorkflowInstance(
		instance,
		WorkflowNameMigrateToolSetBindingV1,
		string(apworkflows.DefaultQueue),
	), nil
}

// registerMigrateToolSetBindingWorkflow registers the workflow and its apply
// activity under stable names so pending work can resume after a restart.
func (s *service) registerMigrateToolSetBindingWorkflow(worker workflowRegistrar) error {
	if err := worker.RegisterWorkflow(
		migrateToolSetBindingWorkflowV1,
		registry.WithName(WorkflowNameMigrateToolSetBindingV1),
	); err != nil {
		return err
	}

	return worker.RegisterActivity(
		s.applyMigrateToolSetBindingV1,
		registry.WithName(ActivityNameMigrateToolSetBindingApplyV1),
	)
}

// migrateToolSetBindingWorkflowV1 retries transient activity failures with the
// same capture. The activity owns the deadline and confirms the commit before
// reporting success, including when a previous delivery lost its result.
func migrateToolSetBindingWorkflowV1(ctx wflib.Context, input migrateToolSetBindingWorkflowInputV1) error {
	// Queue time spends the same deadline as preparation and retries. A
	// positive minimum lets the first activity check for a receipt even if
	// the deadline already elapsed, without enabling unlimited retries.
	retryWindow := max(time.Nanosecond, input.Deadline.Sub(wflib.Now(ctx)))

	opts := wflib.ActivityOptions{
		RetryOptions: wflib.RetryOptions{
			// With the capped backoff, 40 attempts cover the maximum deadline
			// even when each failure returns immediately.
			MaxAttempts:        40,
			FirstRetryInterval: 2 * time.Second,
			MaxRetryInterval:   time.Minute,
			BackoffCoefficient: 1.5,
			RetryTimeout:       retryWindow,
		},
	}

	_, err := wflib.ExecuteActivity[any](
		ctx,
		opts,
		ActivityNameMigrateToolSetBindingApplyV1,
		input,
	).Get(ctx)

	return err
}

// applyMigrateToolSetBindingV1 bounds preparation and writes by the original
// deadline. A terminal eligibility or input failure cannot be fixed by replay.
func (s *service) applyMigrateToolSetBindingV1(
	ctx context.Context,
	input migrateToolSetBindingWorkflowInputV1,
) error {
	if input.OperationID == "" || input.Deadline.IsZero() {
		return wflib.NewPermanentError(errors.New("invalid ToolSet migration workflow input"))
	}

	workCtx, cancel := context.WithDeadline(ctx, input.Deadline)
	defer cancel()

	_, err := s.applyToolSetBindingMigration(
		workCtx,
		toolSetBindingMigration{
			bindingID:         input.BindingID,
			epoch:             input.ExpectedEpoch,
			appliedGeneration: input.AppliedGeneration,
			selectorRevision:  input.SelectorRevision,
			targetGeneration:  input.TargetGeneration,
			operationID:       input.OperationID,
		},
	)
	if err == nil {
		return nil
	}

	// A failed or expired attempt may have committed before its caller lost
	// the response. Check the receipt without extending the write deadline.
	receiptCtx, cancelReceipt := context.WithTimeout(ctx, toolSetMigrationReceiptTimeout)
	defer cancelReceipt()

	current, readErr := s.db.GetToolSetBinding(receiptCtx, input.BindingID)
	if readErr == nil && current.InventoryOperationID == input.OperationID {
		return nil
	}
	if readErr != nil && !errors.Is(readErr, database.ErrNotFound) {
		// A retry can recover the receipt even after the original deadline.
		// In that case the expired work context still prevents a write.
		return fmt.Errorf("check ToolSet migration result: %w", errors.Join(err, readErr))
	}
	if errors.Is(workCtx.Err(), context.DeadlineExceeded) {
		return wflib.NewPermanentError(errors.New("ToolSet binding migration timed out"))
	}
	if errors.Is(err, ErrToolSetConflict) ||
		errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrInvalidArgument) {
		return wflib.NewPermanentError(err)
	}

	return err
}
