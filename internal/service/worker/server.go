package worker

import (
	"context"
	context2 "context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	workflowworker "github.com/cschleiden/go-workflows/worker"
	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/rmorlok/authproxy/internal/apasynq"
	authSync "github.com/rmorlok/authproxy/internal/apauth/tasks"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/app_metrics"
	"github.com/rmorlok/authproxy/internal/auth_methods/oauth2"
	"github.com/rmorlok/authproxy/internal/config"
	dbTasks "github.com/rmorlok/authproxy/internal/database/tasks"
	"github.com/rmorlok/authproxy/internal/encrypt"
	schemaConfig "github.com/rmorlok/authproxy/internal/schema/config"
	"github.com/rmorlok/authproxy/internal/service"
	apworkflows "github.com/rmorlok/authproxy/internal/workflows"
)

func Serve(cfg config.C) {
	dm := service.NewDependencyManager("worker", cfg)
	aplog.SetDefaultLog(dm.GetRootLogger())
	logger := dm.GetLogger()

	if !cfg.IsDebugMode() {
		gin.SetMode(gin.ReleaseMode)
	}

	// Initialise telemetry early; flush last so other shutdowns can still emit.
	dm.GetTelemetry()
	defer dm.ShutdownTelemetry()

	// The Asynq server shares this client's connection pool. Register this
	// before starting it so the pool is closed only after its shutdown has
	// completed.
	defer dm.GetRedisClient().Close()

	workerConfig := cfg.GetRoot().Worker
	router := apgin.ForService(
		&workerConfig,
		logger,
		cfg.IsDebugMode(),
		apgin.WithTelemetry(dm.GetTelemetry(), dm.GetConfigRoot().Telemetry, dm.GetServiceId()),
	)

	router.GET("/ping", func(c *gin.Context) {
		c.PureJSON(http.StatusOK, gin.H{
			"service": "worker",
			"message": "pong",
		})
	})

	// Readiness state for the background subsystems started below.
	health := &workerHealth{}

	dm.GetAsyncClient().Ping()

	dm.RegisterDatabasePing()
	dm.RegisterRedisPing()
	dm.RegisterAsynqClientPing()
	dm.RegisterAppMetricsPing()
	dm.RegisterWorkflowRuntimePing()
	dm.RegisterPing("asynqServer", func(ctx context.Context) bool {
		return health.asyncHealthy()
	})
	dm.RegisterPing("workflowWorker", func(ctx context.Context) bool {
		return health.workflowHealthy()
	})

	router.GET("/healthz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 1*time.Second)
		defer cancel()

		results, allOk := dm.RunPings(ctx)
		status := http.StatusOK
		if !allOk {
			status = http.StatusServiceUnavailable
		}

		response := gin.H{
			"service":               "worker",
			"ok":                    allOk,
			"asyncIsScheduler":      health.asyncIsScheduler.Load(),
			"isResourceChangeRelay": health.isResourceChangeRelay.Load(),
		}
		for k, v := range results {
			response[k] = v
		}
		c.PureJSON(status, response)
	})

	defer dm.ShutdownDatabase()
	defer dm.GetEncryptService().Shutdown()
	defer dm.ShutdownWorkflowRuntime()
	// Deferred after the shutdowns above so it runs before them (LIFO): buffered request events are flushed
	// while telemetry is still up.
	defer dm.ShutdownAppMetrics()

	// The workflow worker has no shutdown method; cancelling the context
	// passed to Start stops its pollers so WaitForCompletion can drain and
	// return. Keep its context separate from the Asynq BaseContext so Asynq
	// can continue its own graceful in-flight task shutdown.
	workflowCtx, stopWorkflow := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopWorkflow()
	ctx := context.Background()

	// Build the asynq telemetry surface (middleware + scheduler-sync
	// wrapper + queue-depth gauge). Safe to call when telemetry is
	// disabled — every entry point is a no-op in that case.
	asynqTel, err := apasynq.NewTelemetry(dm.GetTelemetry(), dm.GetConfigRoot().Telemetry, dm.GetAsyncInspector())
	if err != nil {
		log.Fatalf("failed to construct asynq telemetry: %v", err)
	}

	srv := asynq.NewServerFromRedisClient(
		dm.GetRedisClient(),
		asynq.Config{
			HealthCheckFunc: health.onAsyncHealthCheck,
			Concurrency:     workerConfig.GetConcurrency(context.Background()),
			BaseContext: func() context2.Context {
				return ctx
			},
			Logger:   &asyncLogger{inner: dm.GetLogBuilder().WithComponent("asynq").Build()},
			LogLevel: asynq.InfoLevel,
			Queues: map[string]int{
				"default": 5,
			},
		},
	)

	// Register the queue-depth observable gauge for every queue the
	// asynq server is configured to consume. The returned stop function
	// unregisters the callback on shutdown.
	stopQueueGauge, err := asynqTel.StartQueueDepthGauge([]string{"default"})
	if err != nil {
		log.Fatalf("failed to start queue depth gauge: %v", err)
	}
	defer stopQueueGauge()

	mux := asynq.NewServeMux()
	// Telemetry middleware wraps every handler with a span + duration
	// histogram observation. Identity wrapper when telemetry is disabled.
	mux.Use(asynqTel.Middleware())

	workflowRuntime := dm.GetWorkflowRuntime()
	workflowWorker, err := apworkflows.NewWorker(
		workflowRuntime,
		workflowOptionsFromConfig(context.Background(), &workerConfig),
	)
	if err != nil {
		log.Fatalf("failed to construct workflow worker: %v", err)
	}
	if err := dm.GetCoreService().RegisterWorkflows(workflowWorker); err != nil {
		log.Fatalf("failed to register core workflows: %v", err)
	}

	oauth2TaskHandler := oauth2.NewTaskHandler(
		cfg,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		dm.GetCoreService(),
		dm.GetAsyncClient(),
		dm.GetHttpf(),
		dm.GetEncryptService(),
		logger,
		oauth2.WithTelemetry(dm.GetTelemetry(), dm.GetConfigRoot().Telemetry),
	)
	oauth2TaskHandler.RegisterTasks(mux)
	dm.GetCoreService().RegisterTasks(mux)

	adminSyncTaskHandler := authSync.NewTaskHandler(
		cfg,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		dm.GetEncryptService(),
		logger,
	)
	adminSyncTaskHandler.RegisterTasks(mux)

	encryptTaskHandler := encrypt.NewEncryptServiceTaskHandler(
		dm.GetConfig(),
		dm.GetDatabase(),
		dm.GetEncryptService(),
		dm.GetRedisClient(),
		logger,
		encrypt.WithDataEncryptionKeyTelemetry(dm.GetDataEncryptionKeyTelemetry()),
	)
	encryptTaskHandler.RegisterTasks(mux)

	dbTaskHandler := dbTasks.NewTaskHandler(
		cfg,
		dm.GetDatabase(),
		logger,
	)
	dbTaskHandler.RegisterTasks(mux)

	appMetricsTaskHandler := app_metrics.NewResourceSnapshotTaskHandler(
		dm.GetDatabase(),
		dm.GetAppMetricsService(),
		dm.GetConfigRoot().AppMetrics,
		logger,
	)
	appMetricsTaskHandler.RegisterTasks(mux)

	workflowTaskHandler := apworkflows.NewTaskHandler(workflowRuntime, dm.GetConfigRoot().Tasks, logger)
	workflowTaskHandler.RegisterTasks(mux)

	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		health.workflowRunning.Store(true)
		if err := runWorkflowWorker(workflowCtx, workflowWorker); err != nil {
			health.workflowFailed.Store(true)
			log.Fatalf("workflow worker failed: %v", err)
		}
		health.workflowRunning.Store(false)
		logger.Info("Workflow worker shutdown complete")
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		// srv.Run blocks for the server's lifetime and returns an error right
		// away if the server cannot start, so mark it running first.
		health.asyncRunning.Store(true)
		if err := srv.Run(mux); err != nil {
			health.asyncFailed.Store(true)
			log.Fatalf("could not run async server: %v", err)
		}
		health.asyncRunning.Store(false)
		logger.Info("Async worker shutdown complete")
	}()

	scheduler := newScheduler(
		dm.GetRedisClient(),
		health.onSchedulerHealthCheck,
		dm.GetLogBuilder().WithComponent("scheduler").Build(),
		workerConfig.GetCronSyncInterval(),
		asynqTel,
	).
		addRegistrar(oauth2TaskHandler).
		addRegistrar(dm.GetCoreService()).
		addRegistrar(adminSyncTaskHandler).
		addRegistrar(encryptTaskHandler).
		addRegistrar(dbTaskHandler).
		addRegistrar(appMetricsTaskHandler).
		addRegistrar(workflowTaskHandler)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := scheduler.Run(); err != nil {
			health.asyncFailed.Store(true)
			log.Fatalf("could not run scheduler: %v", err)
		}
		health.asyncIsScheduler.Store(false)
		logger.Info("Async scheduler shutdown complete")
	}()

	// The resource change relay runs on whichever worker holds its lock. It
	// stops on SIGTERM and releases the lock so another worker takes over.
	relayCtx, stopRelay := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopRelay()
	relay := newRelayRunner(
		dm.GetRedisClient(),
		dm.GetCoreService().RunResourceChangeRelay,
		health.onRelayHealthCheck,
		dm.GetLogBuilder().WithComponent("resource-change-relay").Build(),
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		relay.Run(relayCtx)
		logger.Info("Resource change relay shutdown complete")
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		httpServer := &http.Server{
			Addr:    fmt.Sprintf(":%d", workerConfig.HealthCheckPort()),
			Handler: router,
		}
		if err := apgin.RunServer(httpServer, logger); err != nil {
			log.Fatalf("could not run gin server: %v", err)
		}
		logger.Info("Gin shutdown complete")
	}()

	wg.Wait()
	logger.Info("Worker shutting down")
	defer logger.Info("Worker shutdown complete")
}

type workflowWorker interface {
	Start(context.Context) error
	WaitForCompletion() error
}

func runWorkflowWorker(ctx context.Context, worker workflowWorker) error {
	if err := worker.Start(ctx); err != nil {
		return fmt.Errorf("start workflow worker: %w", err)
	}
	if err := worker.WaitForCompletion(); err != nil {
		return fmt.Errorf("wait for workflow worker completion: %w", err)
	}
	return nil
}

func workflowOptionsFromConfig(ctx context.Context, workerConfig *schemaConfig.ServiceWorker) *workflowworker.Options {
	options := workflowworker.DefaultOptions

	if workerConfig == nil {
		return &options
	}

	if workflowPollers := workerConfig.GetWorkflowPollers(ctx); workflowPollers != nil {
		options.WorkflowPollers = *workflowPollers
	}
	if activityPollers := workerConfig.GetActivityPollers(ctx); activityPollers != nil {
		options.ActivityPollers = *activityPollers
	}
	if maxParallelWorkflowTasks := workerConfig.GetMaxParallelWorkflowTasks(ctx); maxParallelWorkflowTasks != nil {
		options.MaxParallelWorkflowTasks = *maxParallelWorkflowTasks
	}
	if maxParallelActivityTasks := workerConfig.GetMaxParallelActivityTasks(ctx); maxParallelActivityTasks != nil {
		options.MaxParallelActivityTasks = *maxParallelActivityTasks
	}
	if workflowHeartbeatInterval := workerConfig.GetWorkflowHeartbeatInterval(); workflowHeartbeatInterval != nil {
		options.WorkflowHeartbeatInterval = *workflowHeartbeatInterval
	}

	return &options
}
