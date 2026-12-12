package tasks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apctx"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/config"
	dbMock "github.com/rmorlok/authproxy/internal/database/mock"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

func TestPurgePublishedResourceChangesTask(t *testing.T) {
	task := asynq.NewTask(taskTypePurgePublishedResourceChanges, nil)
	now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	ctx := apctx.WithFixedClock(context.Background(), now)

	t.Run("purges rows published more than a day ago", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDB := dbMock.NewMockDB(ctrl)
		mockDB.EXPECT().PurgePublishedResourceChanges(gomock.Any(), now.Add(-24*time.Hour)).Return(int64(3), nil)

		th := &taskHandler{db: mockDB, logger: aplog.NewNoopLogger()}
		require.NoError(t, th.purgePublishedResourceChanges(ctx, task))
	})

	t.Run("propagates DB errors so asynq retries", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDB := dbMock.NewMockDB(ctrl)
		dbErr := errors.New("transient")
		mockDB.EXPECT().PurgePublishedResourceChanges(gomock.Any(), gomock.Any()).Return(int64(0), dbErr)

		th := &taskHandler{db: mockDB, logger: aplog.NewNoopLogger()}
		require.ErrorIs(t, th.purgePublishedResourceChanges(ctx, task), dbErr)
	})
}

func TestGetCronTasksSchedulesResourceChangePurge(t *testing.T) {
	th := &taskHandler{cfg: config.FromRoot(&sconfig.Root{}), logger: aplog.NewNoopLogger()}

	// The purge runs daily, matching the retention.
	var cronspecs []string
	for _, cron := range th.GetCronTasks() {
		if cron.Task.Type() == taskTypePurgePublishedResourceChanges {
			cronspecs = append(cronspecs, cron.Cronspec)
		}
	}
	require.Equal(t, []string{"@daily"}, cronspecs)
}
