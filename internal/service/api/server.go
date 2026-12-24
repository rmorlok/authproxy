package admin_api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	auth "github.com/rmorlok/authproxy/internal/apauth/service"
	"github.com/rmorlok/authproxy/internal/apgin"
	"github.com/rmorlok/authproxy/internal/aplog"
	"github.com/rmorlok/authproxy/internal/config"
	common_routes "github.com/rmorlok/authproxy/internal/routes"
	"github.com/rmorlok/authproxy/internal/service"
	_ "github.com/rmorlok/authproxy/internal/service/api/swagger"
	api_swagger "github.com/rmorlok/authproxy/internal/service/api/swagger"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

// GetCorsConfig preserves the API's configured CORS policy while exposing raw
// proxy evidence to browsers. An absent CORS configuration remains disabled.
func GetCorsConfig(cfg config.C) *cors.Config {
	return apgin.WithExposedHeaders(cfg.GetRoot().Api.CorsVal.ToGinCorsConfig(nil), common_routes.HeaderSendEvidence)
}

func GetGinServer(dm *service.DependencyManager) (httpServer *http.Server, httpHealthChecker *http.Server, err error) {
	root := dm.GetConfigRoot()
	logger := dm.GetLogger()
	service := &root.Api
	authService := auth.NewService(
		dm.GetConfig(),
		service,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		dm.GetEncryptService(),
		dm.GetLogger(),
	)

	server := apgin.ForService(service, logger, dm.GetConfig().IsDebugMode(),
		apgin.WithTelemetry(dm.GetTelemetry(), dm.GetConfigRoot().Telemetry, dm.GetServiceId()))

	corsConfig := GetCorsConfig(dm.GetConfig())
	if corsConfig != nil {
		server.Use(apgin.NewCorsMiddleware(*corsConfig, logger))
	}

	// Swagger documentation endpoint
	swaggerHost := service.GetBaseUrl()
	swaggerHost = strings.TrimPrefix(swaggerHost, "https://")
	swaggerHost = strings.TrimPrefix(swaggerHost, "http://")
	api_swagger.SwaggerInfoApi.Host = swaggerHost
	api_swagger.SwaggerInfoApi.InfoInstanceName = "api"
	server.GET("/swagger", func(c *gin.Context) {
		c.Redirect(http.StatusFound, "/swagger/index.html")
	})
	server.GET("/swagger/*any", ginSwagger.WrapHandler(
		swaggerFiles.Handler,
		ginSwagger.InstanceName("Api"),
	))

	var healthChecker *gin.Engine
	if service.Port() != service.HealthCheckPort() {
		healthChecker = apgin.ForService(service, logger, dm.GetConfig().IsDebugMode(),
			apgin.WithTelemetry(dm.GetTelemetry(), dm.GetConfigRoot().Telemetry, dm.GetServiceId()))
	} else {
		healthChecker = server
	}

	healthChecker.GET("/ping", func(c *gin.Context) {
		c.PureJSON(http.StatusOK, gin.H{
			"service": "api",
			"message": "pong",
		})
	})

	dm.RegisterDatabasePing()
	dm.RegisterRedisPing()
	dm.RegisterAppMetricsPing()

	healthChecker.GET("/healthz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 1*time.Second)
		defer cancel()

		results, allOk := dm.RunPings(ctx)
		status := http.StatusOK
		if !allOk {
			status = http.StatusServiceUnavailable
		}

		response := gin.H{"service": "api", "ok": allOk}
		for k, v := range results {
			response[k] = v
		}
		c.PureJSON(status, response)
	})

	routesConnectors := common_routes.NewConnectorsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
		dm.GetEncryptService(),
	)
	routesConnections := common_routes.NewConnectionsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		dm.GetCoreService(),
		dm.GetHttpf(),
		dm.GetEncryptService(),
		logger,
	)
	routesNamespaces := common_routes.NewNamespacesRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
	)
	routesProxy := common_routes.NewConnectionsProxyRoutes(
		dm.GetConfig(),
		authService,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		dm.GetCoreService(),
		dm.GetHttpf(),
		dm.GetEncryptService(),
		logger,
	)
	routesTasks := common_routes.NewTaskRoutes(
		dm.GetConfig(),
		authService,
		dm.GetEncryptService(),
		dm.GetAsyncInspector(),
		dm.GetWorkflowRuntime().Client(),
	)
	routesRequestEvents := common_routes.NewRequestEventsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetAppMetricsService(),
	)
	routesResourceEvents := common_routes.NewResourceEventsRoutes(
		authService,
		dm.GetDatabase(),
		dm.GetRedisClient(),
		logger,
	)
	routesActors := common_routes.NewActorsRoutes(
		authService,
		dm.GetCoreService(),
		logger,
	)
	routesRateLimits := common_routes.NewRateLimitsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
	)
	routesTools := common_routes.NewToolsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
	)
	routesToolSets := common_routes.NewToolSetsRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
	)
	routesKeys := common_routes.NewKeysRoutes(
		dm.GetConfig(),
		authService,
		dm.GetCoreService(),
	)
	routesNotifications := common_routes.NewNotificationsRoutes(
		authService,
		dm.GetCoreService(),
	)

	api := server.Group("/api/v1", common_routes.RejectSnakeCaseQueryParams())

	routesConnectors.Register(api)
	routesConnections.Register(api)
	routesNamespaces.Register(api)
	routesKeys.Register(api)
	routesProxy.Register(api)
	routesTasks.Register(api)
	routesRequestEvents.Register(api)
	routesResourceEvents.Register(api)
	routesActors.Register(api)
	routesRateLimits.Register(api)
	routesTools.Register(api)
	routesToolSets.Register(api)
	common_routes.NewAgentToolsRoutes(authService, dm.GetCoreService()).Register(api)
	routesNotifications.Register(api)

	httpServer, httpHealthChecker, err = service.GetServerAndHealthChecker(server, healthChecker)
	if err != nil {
		return nil, nil, err
	}

	// Waiting requests would otherwise outlast the graceful shutdown timeout.
	httpServer.RegisterOnShutdown(routesResourceEvents.StopWaiting)

	return httpServer, httpHealthChecker, nil
}

func Serve(cfg config.C) {
	dm := service.NewDependencyManager("api", cfg)
	aplog.SetDefaultLog(dm.GetRootLogger())
	logger := dm.GetLogger()

	if !cfg.IsDebugMode() {
		gin.SetMode(gin.ReleaseMode)
	}

	// Initialise telemetry early; flush last so other shutdowns can still emit.
	dm.GetTelemetry()
	defer dm.ShutdownTelemetry()

	// Close redis connections when we exit
	defer dm.GetRedisClient().Close()

	defer dm.ShutdownDatabase()
	defer dm.ShutdownWorkflowRuntime()
	// Deferred after the shutdowns above so it runs before them (LIFO): buffered request events are flushed
	// while telemetry is still up.
	defer dm.ShutdownAppMetrics()
	defer dm.GetEncryptService().Shutdown()

	server, healthChecker, err := GetGinServer(dm)
	if err != nil {
		panic(err)
	}

	// Boot the rate-limit cache refresher before serving traffic so the
	// initial snapshot lands before the proxy starts evaluating rules.
	stopRateLimitRefresher := dm.StartRateLimitRefresher(context.Background())
	defer stopRateLimitRefresher()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		logger.Info("running service", "addr", server.Addr)
		err := apgin.RunServer(server, logger)
		if err != nil {
			logger.Error(err.Error(), "error", err)
		}
	}()

	if healthChecker != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			logger.Info("running health checker", "addr", healthChecker.Addr)
			err := apgin.RunServer(healthChecker, logger)
			if err != nil {
				logger.Error(err.Error(), "error", err)
			}
		}()
	}

	wg.Wait()
	logger.Info("API shutting down")
	defer logger.Info("API shutdown complete")
}
