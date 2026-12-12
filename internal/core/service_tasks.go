package core

import (
	"context"
	"time"

	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/database"
	"github.com/rmorlok/authproxy/internal/util/pagination"
)

func (s *service) RegisterTasks(mux *asynq.ServeMux) {
	mux.HandleFunc(taskTypeMigrateConnectionsBetweenConnectorGenerations, s.migrateConnectionsBetweenConnectorGenerations)
	mux.HandleFunc(taskTypeProbe, s.runProbeForConnection)
	mux.HandleFunc(taskTypeVerifyConnection, s.verifyConnection)
	mux.HandleFunc(taskTypeProbeOutcomeCleanup, s.runProbeOutcomeCleanup)
	mux.HandleFunc(taskTypeReconcileToolSet, s.reconcileToolSetTask)
	if s.registry != nil {
		s.registry.registerTasks(mux)
	}

	// Task types from before the change registry, kept so tasks queued by an
	// older release still run. Remove them in a later release.
	mux.HandleFunc(legacyTaskTypeReconcileConnectionToolSets, s.legacyReconcileConnectionToolSetsTask)
	mux.HandleFunc(legacyTaskTypeSweepToolSets, s.legacySweepToolSetsTask)
}

func (s *service) GetCronTasks() []*asynq.PeriodicTaskConfig {
	s.logger.Info("refreshing core service periodic tasks")
	start := time.Now()
	defer func() {
		s.logger.Info("refreshing core service tasks periodic completed", "duration", time.Since(start))
	}()

	periodTasks := []*asynq.PeriodicTaskConfig{}
	err := s.db.ListConnectionsBuilder().
		WithDeletedHandling(database.DeletedHandlingExclude).
		ForStates([]database.ConnectionState{
			database.ConnectionStateSetup,
			database.ConnectionStateConfigured,
		}).
		Enumerate(
			context.Background(),
			func(pr pagination.PageResult[database.Connection]) (keepGoing pagination.KeepGoing, err error) {
				for _, dbConn := range pr.Results {
					logger := aplog.NewBuilder(s.logger).
						WithConnectionId(dbConn.Id).
						Build()
					c, err := s.getConnectionForDb(context.Background(), &dbConn)
					if err != nil {
						s.logger.Error("failed to get connection to scheduled periodic tasks", "error", err)
						continue
					}

					probes, err := c.GetEnabledProbes(context.Background())
					if err != nil {
						logger.Error("failed to resolve enabled probes for periodic tasks", "error", err)
						continue
					}

					for _, probe := range probes {
						if probe.IsPeriodic() {
							logger.Debug("adding periodic probe task", "probe_id", probe.GetId())
							t, err := newProbeTask(c.Id, probe.GetId())
							if err != nil {
								logger.Error("failed to create probe task", "error", err, "probe_id", probe.GetId())
								continue
							}

							periodTasks = append(periodTasks, &asynq.PeriodicTaskConfig{
								Task:     t,
								Cronspec: probe.GetScheduleString(),
							})
							logger.Debug("added periodic probe task", "probe", probe.GetId(), "schedule", probe.GetScheduleString())
						}
					}
				}

				return pagination.Continue, nil
			},
		)

	if err != nil {
		s.logger.Error("failed to enumerate connections for periodic tasks", "error", err)
	}

	// Daily probe-outcome cleanup. One singleton task per service — the
	// handler walks all connections internally and prunes per-(connection,
	// probe). Cadence == retention so the table holds at most one extra day
	// of rows in steady state.
	if cleanupTask, err := newProbeOutcomeCleanupTask(DefaultProbeOutcomeRetention); err != nil {
		s.logger.Error("failed to create probe outcome cleanup task", "error", err)
	} else {
		periodTasks = append(periodTasks, &asynq.PeriodicTaskConfig{
			Task:     cleanupTask,
			Cronspec: "@every 24h",
		})
	}

	// Each change subscriber's sweep, such as the ToolSet membership repair,
	// catching changes that were missed or that no code path publishes.
	if s.registry != nil {
		periodTasks = append(periodTasks, s.registry.cronTasks()...)
	}

	return periodTasks
}
