package tasks

import (
	"context"

	"github.com/hibiken/asynq"
)

const taskTypeCleanupToolSetBindings = "database:cleanup_toolset_bindings"

// cleanupToolSetBindings retires assignments and generated Tools hidden by
// parent soft deletion. The hourly run also covers deletions performed outside
// the management routes.
func (th *taskHandler) cleanupToolSetBindings(ctx context.Context, _ *asynq.Task) error {
	retired, err := th.db.RetireToolSetBindingsWithDeletedParents(ctx)
	if err != nil {
		th.logger.Error("failed to clean up toolset bindings", "retired", retired, "error", err)
		return err
	}
	th.logger.Info("cleaned up toolset bindings with deleted parents", "retired", retired)
	return nil
}

// newCleanupToolSetBindingsTask creates the periodic deleted-parent sweep.
func newCleanupToolSetBindingsTask() *asynq.Task {
	return asynq.NewTask(taskTypeCleanupToolSetBindings, nil)
}
