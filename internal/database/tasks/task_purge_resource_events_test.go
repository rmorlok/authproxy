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

func TestPurgeResourceEventsTask(t *testing.T) {
	task := asynq.NewTask(taskTypePurgeResourceEvents, nil)
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	ctx := apctx.WithFixedClock(context.Background(), now)

	t.Run("purges events older than the default retention", func(t *testing.T) {
		// Without a resourceEvents block, events are kept for 7 days.
		ctrl := gomock.NewController(t)
		mockDB := dbMock.NewMockDB(ctrl)
		mockDB.EXPECT().PurgeResourceEvents(gomock.Any(), now.Add(-7*24*time.Hour)).Return(int64(3), nil)

		th := &taskHandler{cfg: config.FromRoot(&sconfig.Root{}), db: mockDB, logger: aplog.NewNoopLogger()}
		require.NoError(t, th.purgeResourceEvents(ctx, task))
	})

	t.Run("uses the configured retention", func(t *testing.T) {
		// A configured retention replaces the default.
		ctrl := gomock.NewController(t)
		mockDB := dbMock.NewMockDB(ctrl)
		mockDB.EXPECT().PurgeResourceEvents(gomock.Any(), now.Add(-48*time.Hour)).Return(int64(0), nil)

		root := &sconfig.Root{ResourceEvents: &sconfig.ResourceEvents{
			Retention: &sconfig.HumanDuration{Duration: 48 * time.Hour},
		}}
		th := &taskHandler{cfg: config.FromRoot(root), db: mockDB, logger: aplog.NewNoopLogger()}
		require.NoError(t, th.purgeResourceEvents(ctx, task))
	})

	t.Run("propagates DB errors so asynq retries", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockDB := dbMock.NewMockDB(ctrl)
		dbErr := errors.New("transient")
		mockDB.EXPECT().PurgeResourceEvents(gomock.Any(), gomock.Any()).Return(int64(0), dbErr)

		th := &taskHandler{cfg: config.FromRoot(&sconfig.Root{}), db: mockDB, logger: aplog.NewNoopLogger()}
		require.ErrorIs(t, th.purgeResourceEvents(ctx, task), dbErr)
	})
}

func TestGetCronTasksSchedulesResourceEventPurge(t *testing.T) {
	th := &taskHandler{cfg: config.FromRoot(&sconfig.Root{}), logger: aplog.NewNoopLogger()}

	// The event purge runs once a day.
	var cronspecs []string
	for _, cron := range th.GetCronTasks() {
		if cron.Task.Type() == taskTypePurgeResourceEvents {
			cronspecs = append(cronspecs, cron.Cronspec)
		}
	}
	require.Equal(t, []string{"@daily"}, cronspecs)
}
