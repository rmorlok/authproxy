package tasks

import (
	"context"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apctx"
)

const taskTypePurgeResourceEvents = "database:purge_resource_events"

// purgeResourceEvents hard-deletes resource events published longer ago than
// the configured retention. Readers positioned before what remains get told
// they missed events, so a missed run only keeps events longer. A failed run
// is retried by asynq.
func (th *taskHandler) purgeResourceEvents(ctx context.Context, _ *asynq.Task) error {
	th.logger.Info("running purge resource events task")

	retention := th.cfg.GetRoot().ResourceEvents.GetRetentionOrDefault()
	before := apctx.GetClock(ctx).Now().Add(-retention)
	deleted, err := th.db.PurgeResourceEvents(ctx, before)
	if err != nil {
		th.logger.Error("failed to purge resource events", "error", err)
		return err
	}

	th.logger.Info("purged resource events", "deleted", deleted)
	return nil
}

// newPurgeResourceEventsTask builds the periodic purge task. It has no
// payload; each run covers the whole stream.
func newPurgeResourceEventsTask() *asynq.Task {
	return asynq.NewTask(taskTypePurgeResourceEvents, nil)
}
