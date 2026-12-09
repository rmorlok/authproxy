package tasks

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/config"
	dbmock "github.com/rmorlok/authproxy/internal/database/mock"
	sconfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/stretchr/testify/require"
)

// TestCleanupToolSetBindingsTask exercises the scheduled task through the same
// mux the worker uses, including retrying after a partial cleanup.
func TestCleanupToolSetBindingsTask(t *testing.T) {
	db := dbmock.NewMockDB(gomock.NewController(t))
	handler := NewTaskHandler(config.FromRoot(&sconfig.Root{}), db, aplog.NewNoopLogger())
	mux := asynq.NewServeMux()
	handler.RegisterTasks(mux)

	// There is one hourly sweep for both kinds of deleted parent.
	var scheduled []*asynq.PeriodicTaskConfig
	for _, cron := range handler.GetCronTasks() {
		if cron.Task.Type() == taskTypeCleanupToolSetBindings {
			scheduled = append(scheduled, cron)
		}
	}
	require.Len(t, scheduled, 1)
	require.Equal(t, "@hourly", scheduled[0].Cronspec)

	// A failed pass reports its error to Asynq. A later delivery can finish
	// cleanup with the same payload and its own database read.
	dbErr := errors.New("temporary cleanup failure")
	gomock.InOrder(
		db.EXPECT().RetireToolSetBindingsWithDeletedParents(gomock.Any()).Return(int64(1), dbErr),
		db.EXPECT().RetireToolSetBindingsWithDeletedParents(gomock.Any()).Return(int64(2), nil),
	)
	require.ErrorIs(t, mux.ProcessTask(context.Background(), scheduled[0].Task), dbErr)
	require.NoError(t, mux.ProcessTask(context.Background(), scheduled[0].Task))
}
