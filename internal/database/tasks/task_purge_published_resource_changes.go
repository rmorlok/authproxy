package tasks

import (
	"context"
	"time"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apctx"
)

const taskTypePurgePublishedResourceChanges = "database:purge_published_resource_changes"

// publishedResourceChangeRetention is how long a relayed change stays in the
// outbox before it is purged. Published rows are never read again, so this only
// leaves a short window for debugging delivery.
const publishedResourceChangeRetention = 24 * time.Hour

// purgePublishedResourceChanges hard-deletes outbox rows the relay published
// more than publishedResourceChangeRetention ago. Unpublished rows are never
// touched. A failed run is retried by asynq, and a missed one only leaves
// storage unreclaimed until the next.
func (th *taskHandler) purgePublishedResourceChanges(ctx context.Context, _ *asynq.Task) error {
	th.logger.Info("running purge published resource changes task")

	before := apctx.
		GetClock(ctx).
		Now().
		Add(-publishedResourceChangeRetention)
	deleted, err := th.db.PurgePublishedResourceChanges(ctx, before)
	if err != nil {
		th.logger.Error("failed to purge published resource changes", "error", err)
		return err
	}

	th.logger.Info("purged published resource changes", "deleted", deleted)
	return nil
}

// newPurgePublishedResourceChangesTask builds the periodic purge task. It has
// no payload; each run covers the whole outbox.
func newPurgePublishedResourceChangesTask() *asynq.Task {
	return asynq.NewTask(taskTypePurgePublishedResourceChanges, nil)
}
