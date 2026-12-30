package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"obzly/internal/broker"
	"obzly/internal/cache"
	"obzly/internal/config"
	"obzly/internal/downdetect"
	access_tokens "obzly/internal/features/access_tokens"
	"obzly/internal/features/aiusage"
	"obzly/internal/features/alerting"
	"obzly/internal/features/api_keys"
	"obzly/internal/features/audit_logs"
	"obzly/internal/features/cloudcost"
	control_plane_controllers "obzly/internal/features/control_plane/controllers"
	control_plane_services "obzly/internal/features/control_plane/services"
	correlation_api "obzly/internal/features/correlation/api"
	correlation_core "obzly/internal/features/correlation/core"
	correlation_repository "obzly/internal/features/correlation/repository"
	correlation_worker "obzly/internal/features/correlation/worker"
	dashboards_controllers "obzly/internal/features/dashboards/controllers"
	dashboards_services "obzly/internal/features/dashboards/services"
	"obzly/internal/features/datamigration"
	"obzly/internal/features/disk"
	"obzly/internal/features/ingestion"
	"obzly/internal/features/inventory"
	logs_cleanup "obzly/internal/features/logs/cleanup"
	logs_core "obzly/internal/features/logs/core"
	logs_jetstream "obzly/internal/features/logs/jetstream"
	logs_livetail "obzly/internal/features/logs/livetail"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	logs_querier "obzly/internal/features/logs/querier"
	logs_querying "obzly/internal/features/logs/querying"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	logs_receiving "obzly/internal/features/logs/receiving"
	mcp_server "obzly/internal/features/mcp"
	metrics_cleanup "obzly/internal/features/metrics/cleanup"
	metrics_core "obzly/internal/features/metrics/core"
	metrics_jetstream "obzly/internal/features/metrics/jetstream"
	metrics_parquetstore "obzly/internal/features/metrics/parquetstore"
	metrics_promapi "obzly/internal/features/metrics/promapi"
	metrics_querying "obzly/internal/features/metrics/querying"
	"obzly/internal/features/oauth"
	"obzly/internal/features/organizations"
	"obzly/internal/features/orgplan"
	"obzly/internal/features/otlp"
	otlp_logs "obzly/internal/features/otlp/logs"
	otlp_metrics "obzly/internal/features/otlp/metrics"
	otlp_traces "obzly/internal/features/otlp/traces"
	"obzly/internal/features/posture"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_services "obzly/internal/features/projects/services"
	prometheus_remotewrite "obzly/internal/features/prometheus/remotewrite"
	rum_apps "obzly/internal/features/rum/apps"
	rum_receiving "obzly/internal/features/rum/receiving"
	rum_reports "obzly/internal/features/rum/reports"
	"obzly/internal/features/savedviews"
	"obzly/internal/features/screenshots"
	"obzly/internal/features/servicemap"
	"obzly/internal/features/sharedconfig"
	spans_cleanup "obzly/internal/features/spans/cleanup"
	spans_core "obzly/internal/features/spans/core"
	spans_jetstream "obzly/internal/features/spans/jetstream"
	spans_parquetstore "obzly/internal/features/spans/parquetstore"
	"obzly/internal/features/synthetics"
	system_catalog "obzly/internal/features/system/catalog"
	system_health "obzly/internal/features/system/health"
	system_healthcheck "obzly/internal/features/system/healthcheck"
	system_integrity "obzly/internal/features/system/integrity"
	system_selfmetrics "obzly/internal/features/system/selfmetrics"
	system_selftracing "obzly/internal/features/system/selftracing"
	system_siteinfo "obzly/internal/features/system/siteinfo"
	system_upgradestatus "obzly/internal/features/system/upgradestatus"
	system_usage "obzly/internal/features/system/usage"
	traces_jaeger "obzly/internal/features/traces/jaeger"
	traces_querying "obzly/internal/features/traces/querying"
	"obzly/internal/features/useraccess"
	users_controllers "obzly/internal/features/users/controllers"
	mfa_controllers "obzly/internal/features/users/mfa/controllers"
	users_middleware "obzly/internal/features/users/middleware"
	users_services "obzly/internal/features/users/services"
	sso_controllers "obzly/internal/features/users/sso/controllers"
	"obzly/internal/features/webanalytics"
	"obzly/internal/ingest"
	"obzly/internal/query"
	"obzly/internal/query/partcache"
	"obzly/internal/query/resultcache"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/bodylimit"
	cache_utils "obzly/internal/util/cache"
	env_utils "obzly/internal/util/env"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"
	"obzly/internal/util/proxytrust"
	"obzly/internal/util/publichosts"
	"obzly/internal/util/requestlog"
	"obzly/internal/util/security_headers"
	"obzly/internal/util/swaggerui"
	"obzly/internal/util/tlsutil"
	_ "obzly/swagger" // swagger docs

	// Object storage drivers: azblob://, gs:// and s3:// (AWS S3 and
	// S3-compatible endpoints such as MinIO).
	_ "gocloud.dev/blob/azureblob"
	_ "gocloud.dev/blob/gcsblob"
	_ "gocloud.dev/blob/s3blob"

	"github.com/gin-contrib/cors"
	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/nats-io/nats-server/v2/server"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc"
)

// @title Obzly Backend API
// @version 1.0
// @description API for Obzly
// @termsOfService http://swagger.io/terms/

// @host localhost:4005
// @BasePath /api/v1
// @schemes http
func main() {
	if len(os.Args) > 1 && os.Args[1] == "reconcile" {
		os.Exit(runReconcile(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "rotate-master-secret" {
		os.Exit(runRotateMasterSecret(os.Args[2:]))
	}

	log := logger.GetLogger()

	// Account repair next to a running server: before anything binds a port.
	if command, ok, err := parseAdminCommand(os.Args[1:], os.Stderr); ok {
		if err != nil {
			if !errors.Is(err, flag.ErrHelp) {
				log.Error("Invalid command", "error", err)
			}
			os.Exit(2)
		}
		os.Exit(runAdminCommand(command, log))
	}

	config.StartListeningForShutdownSignal()

	mode := config.GetEnv().ServiceMode
	log.Info("Starting obzly", "serviceMode", mode)

	// First, so a worker replica and a slow startup are observable too.
	startMetricsServer(log)
	warnLimitOverMachine(log)
	// Before any DuckDB handle opens.
	segments.SetMaxSpillSize(config.GetEnv().QuerierSpillMaxSize)
	segments.SetSpillBudget(config.GetEnv().SpillDiskBudget)
	limitScratchDisk(log)
	segments.SetMetricPartials1mDays(config.GetEnv().MetricsPartials1mDays)
	segments.SetCompactionThreads(config.GetEnv().CompactionThreads)

	if mode.IsBroker() {
		runBroker(log)
		return
	}
	if mode.IsQuerier() {
		runQuerier(log)
		return
	}

	// Before setUpDependencies and before any request or worker runs: callers
	// fetch the repository lazily, so this is the one place the storage engine is
	// wired. A control plane never owns segments, so it wires none.
	if mode.RunsSignalStorage() {
		setUpLocalWriter(log, mode)
		setUpLogsStorage(log)
		setUpSpansStorage(log)
		setUpMetricsStorage(log)
		setUpCorrelationStorage(log)

		// A no-op without a cold tier and cheap with one, so it runs in every mode.
		go runPeriodicColdCacheEviction(log)
	}

	setUpDependencies()

	cache_utils.TestCacheConnection()

	if mode.RunsSignalStorage() {
		testLogsStorageConnection(log)
		testSpansStorageConnection(log)
		testMetricsStorageConnection(log)
		testCorrelationStorageConnection(log)
	}

	// Migrations and admin bootstrap run in every mode; both are safe to run on
	// several replicas at once (leader lock, single-root-admin index).
	runMigrations(log)
	logMasterKeys(log)
	segments.SetPartialDownloads(config.GetEnv().QueryPartialDownloads.On())
	logs_querier.SetSQLStreaming(config.GetEnv().QuerySQLStreaming.On())
	logs_querier.SetSQLDistributed(config.GetEnv().QuerySQLDistributed.On())
	query.SetFragmentMaxBytes(int64(config.GetEnv().QueryFragmentMaxMB) << 20)
	resultcache.SetEnabled(config.GetEnv().QueryResultCache.On())
	if err := system_upgradestatus.RecordRelease(); err != nil {
		log.Warn("Failed to record this release's schema", "error", err)
	}

	if mode.RunsSignalStorage() {
		startSelfTracing(log)
		// RUM web apps in memory: visitors' requests never query the database.
		rum_apps.StartRefresh(context.Background())
	}

	if config.GetEnv().UsesJetStream() {
		setUpBroker(log)
	}
	if config.GetEnv().UsesRemoteQuery() {
		registry := query.NewRegistry(broker.Default().Conn, config.GetEnv().QuerierToken,
			queryResultsClientTLS(log), log)
		query.SetDefaultRegistry(registry)
		go registry.Executors() // first discovery now, not on the first search
		log.Info("Distributed query on: searches use SERVICE_MODE=querier replicas when any run")
	}

	system_selfmetrics.Start(context.Background(), log, system_selfmetrics.Options{
		Catalog:              mode.RunsBackgroundWorkers(),
		ObjectStorageEnabled: config.GetEnv().ObjectStorageURL != "",
		JetStream:            mode.RunsBackgroundWorkers() && config.GetEnv().UsesJetStream(),
	})

	// Control plane only, after runMigrations: the signing-key table must exist.
	if mode.IsControlPlane() {
		if err := control_plane_services.EnsureSigningKey(); err != nil {
			log.Error("Failed to set up control-plane signing key", "error", err)
			os.Exit(1)
		}
	}

	err := users_services.GetUserService().CreateInitialAdmin()
	if err != nil {
		log.Error("Failed to create initial admin", "error", err)
		os.Exit(1)
	}

	if err := users_services.GetUserService().SyncRootAdminEmail(); err != nil {
		log.Error("Failed to sync root admin email from ADMIN_EMAIL", "error", err)
		os.Exit(1)
	}

	system_health.StartReporter(context.Background(), log)
	orgplan.Start(context.Background(), log)
	// Dynamically registered OAuth clients never used within a day (leader-locked).
	oauth.GetOAuthService().StartClientCleanup(context.Background())
	// Browser sessions' refresh tokens a week past expiry (leader-locked, hourly).
	users_services.StartSessionCleanup(context.Background())
	// MCP activity past MCP_ACTIVITY_RETENTION_DAYS, other audit entries past
	// AUDIT_LOG_RETENTION_DAYS (leader-locked, daily).
	audit_logs.GetAuditLogService().StartMCPActivityRetention(context.Background())
	// Monitor alerts ride the shared-config document: built here on a control
	// plane, kept as managed rules on a Site.
	sharedconfig.SetMonitorAlerts(synthetics.GetService().MonitorAlertsFor, alerting.ApplyManagedRules)
	sharedconfig.SetMaintenance(synthetics.GetService().MaintenanceFor, alerting.ApplyManagedSilences)
	sharedconfig.SetInputsMarker(synthetics.GetService().SharedConfigMarker)
	synthetics.SetCloudTokenSigner(control_plane_services.SignCloudToken)
	alerting.SetAICostSource(aiusage.GetAIUsageService().EvaluateBudgetRule)
	alerting.SetCloudCostSource(cloudcost.GetService().EvaluateRule)
	alerting.SetCloudPostureSource(posture.GetService().EvaluateRule)
	alerting.SetSiteHealthSource(system_health.GetService().EvaluateRule)
	alerting.SetIncidentImpactSource(incidentImpact)
	sharedconfig.SetTemplatesChanged(alerting.ForgetTemplates)
	sharedconfig.Start(context.Background(), log)

	if mode.RunsBackgroundWorkers() {
		runBackgroundCleanupWorkers(log)
		if config.GetEnv().UsesJetStream() {
			startIngestConsumers(log)
		}
	}

	if mode.RunsSignalStorage() {
		logDuckDBBudget(log)
		startQueryMemoryGate(log)
	}

	if !mode.ServesHTTP() {
		log.Info("SERVICE_MODE=worker: background workers started, not serving HTTP/gRPC")
		waitForShutdownSignal(log)
		return
	}

	// Kept-warm dashboards' finished hours, into the query cache only replicas
	// serving the API hold (leader-locked).
	if mode.RunsSignalStorage() {
		dashboards_services.GetWarmer().Start(context.Background())
	}

	go generateSwaggerDocs(log)

	gin.SetMode(gin.ReleaseMode)
	ginApp, err := newRouter(log, config.GetEnv())
	if err != nil {
		log.Error("Invalid TRUSTED_PROXIES", "error", err)
		os.Exit(1)
	}
	enableCors(ginApp)
	setUpRoutes(ginApp)

	// Ingest and the OTLP gRPC listener only exist on a replica that holds signal
	// data; a control plane proxies those to Sites.
	var grpcServer *grpc.Server
	if mode.RunsSignalStorage() {
		runIngestPipeline(log)
	}
	// MCP for AI assistants: tools call this router's REST API as the user.
	oauth.GetOAuthController().RegisterPublicRoutes(ginApp)
	ginApp.Any("/mcp", gin.WrapH(mcp_server.NewHandler(ginApp, mode.IsControlPlane(), config.GetEnv().AppVersion)))
	mountFrontend(ginApp)
	if mode.RunsSignalStorage() {
		grpcServer = startOtlpGrpcServer(log)
	}

	startServerWithGracefulShutdown(log, ginApp, grpcServer)
}

// newRouter is the router without its routes: every request passes these middlewares.
func newRouter(log *slog.Logger, env config.EnvVariables) (*gin.Engine, error) {
	// Not gin.Default(): its gin.Logger() logs raw query strings (?api_key=...)
	// and is open to log injection. requestlog redacts.
	ginApp := gin.New()
	// First, so nothing else runs for a stranger on a host published to visitors.
	// Startup has validated RUM_PUBLIC_HOSTS.
	publicHosts, _ := config.ParseRumPublicHosts(env.RumPublicHosts, env.PublicURL)
	if len(publicHosts) > 0 {
		ginApp.Use(publichosts.Middleware(publicHosts))
		log.Info("Hosts published to website visitors serve only RUM paths", "hosts", publicHosts)
	}
	ginApp.Use(requestlog.CutUnfinished())
	// Only for a panic in a middleware below; requestlog.Recovery takes the handlers'.
	ginApp.Use(gin.Recovery())
	ginApp.Use(requestlog.Middleware(log))
	ginApp.Use(telemetry.GinMiddleware())

	// Without this Gin trusts X-Forwarded-For from anyone, so a client could spoof
	// ClientIP() (project IP allow-lists, stored client_ip).
	if err := ginApp.SetTrustedProxies(trustedProxyList(env.TrustedProxies)); err != nil {
		return nil, err
	}
	// Site health and the log flag a proxy that TRUSTED_PROXIES is missing.
	proxytrust.WarnAtStartup(log, env.TrustedProxies)
	ginApp.Use(proxytrust.Middleware(log, proxytrust.ParseTrusted()))

	ginApp.Use(security_headers.Middleware())

	// gzipResponse keeps the exclusions (/sites/, /ingest/, images) and skips UI
	// files served from their precompressed copies.
	ginApp.Use(gzip.Gzip(
		gzip.DefaultCompression,
		gzip.WithCustomShouldCompressFn(gzipResponse(frontendDir, env.RuntimeConfigFile)),
	))
	// Last: outside gzip it would come too late to turn a panic into a 500.
	ginApp.Use(requestlog.Recovery(log))
	return ginApp, nil
}

// trustedProxyList turns TRUSTED_PROXIES into Gin's slice; empty means nil,
// which trusts no proxy.
func trustedProxyList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}

	var proxies []string
	for _, entry := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			proxies = append(proxies, trimmed)
		}
	}
	return proxies
}

// startMetricsServer serves Prometheus /metrics on METRICS_ADDR, a listener
// the control plane never proxies. A bind failure exits.
func startMetricsServer(log *slog.Logger) {
	env := config.GetEnv()
	telemetry.BuildInfo.WithLabelValues(env.AppVersion, string(env.ServiceMode)).Set(1)

	// A broker or query executor never uses Postgres.
	if !env.ServiceMode.IsBroker() && !env.ServiceMode.IsQuerier() {
		sqlDB, err := storage.GetDb().DB()
		if err != nil {
			log.Error("Failed to get database handle for metrics", "error", err)
			os.Exit(1)
		}
		telemetry.RegisterDBStats(sqlDB)
	}

	if !env.MetricsEnabled() {
		log.Info("Metrics listener disabled (METRICS_ADDR=off)")
		return
	}
	listener, err := telemetry.Listen(env.MetricsAddr)
	if err != nil {
		log.Error("Failed to start metrics listener", "addr", env.MetricsAddr, "error", err)
		os.Exit(1)
	}
	telemetry.Serve(listener, log)
	log.Info("Metrics listening", "addr", env.MetricsAddr)
}

// runBroker is SERVICE_MODE=broker: only the NATS JetStream server, until
// SIGTERM, then lame-duck shutdown so clients move to the other brokers.
// Kubernetes probes use the server's own /healthz on NATS_MONITOR_PORT.
func runBroker(log *slog.Logger) {
	env := config.GetEnv()
	if limit := brokerGoMemoryLimit(segments.ContainerMemoryLimit(), os.Getenv("GOMEMLIMIT") != ""); limit > 0 {
		debug.SetMemoryLimit(limit)
		log.Info("Go memory limit set", "limit", segments.FormatBytes(limit))
	}
	checkBrokerRaftLogs(log, env.JetStreamDir, segments.ContainerMemoryLimit())
	srv, err := broker.StartServer(broker.ServerConfig{
		Name:        env.NatsServerName,
		StoreDir:    env.JetStreamDir,
		Token:       env.NatsToken,
		ClientPort:  env.NatsPort,
		ClusterPort: env.NatsClusterPort,
		MonitorPort: env.NatsMonitorPort,
		ClusterName: env.NatsClusterName,
		Routes:      env.NatsRouteList(),
		TLS: broker.ServerTLS{
			CertFile: env.NatsTLSCertFile, KeyFile: env.NatsTLSKeyFile, CAFile: env.NatsTLSCAFile,
			VerifyClients: env.NatsTLSVerifyClients,
		},
		MemoryLimit: segments.ContainerMemoryLimit(),
	}, log)
	if err != nil {
		log.Error("Failed to start the NATS broker", "error", err)
		os.Exit(1)
	}
	log.Info("NATS broker running", "name", env.NatsServerName, "routes", len(env.NatsRouteList()),
		"tls", env.NatsTLSCertFile != "")
	go reportBrokerRaftLogs(srv, env.JetStreamDir, log)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit
	log.Info("Shutdown signal received, entering lame duck mode")
	srv.LameDuckShutdown()
	srv.WaitForShutdown()
	log.Info("NATS broker stopped")
}

// runQuerier runs this process as a query executor: fragments arrive over
// NATS, segments come from object storage, results leave over gRPC.
func runQuerier(log *slog.Logger) {
	env := config.GetEnv()
	var resultsTLS *tls.Config
	if env.QueryResultsTLSCertFile != "" {
		var err error
		resultsTLS, err = tlsutil.ServerConfig(env.QueryResultsTLSCertFile, env.QueryResultsTLSKeyFile)
		if err != nil {
			log.Error("Failed to load the query results TLS certificate", "error", err)
			os.Exit(1)
		}
	}
	store, err := segments.NewObjectStore(context.Background(), env.ObjectStorageURL)
	if err != nil {
		log.Error("Failed to open object storage bucket", "url", env.ObjectStorageURL, "error", err)
		os.Exit(1)
	}
	client, err := broker.Connect(env.NatsURL, env.NatsToken, "obzly-querier-"+env.NatsServerName, natsClientTLS(log))
	if err != nil {
		log.Error("Failed to connect to the NATS broker", "error", err)
		os.Exit(1)
	}
	resultsDir := filepath.Join(env.LogsDataDir, "query-results")
	executorLimit := segments.HandleMemoryLimit(queryExecutorMemoryFraction)
	duckHandle, err := openQueryExecutorDB(executorLimit, filepath.Join(resultsDir, "spill"), env.QuerierThreads)
	if err != nil {
		log.Error("Failed to open the query executor's DuckDB", "error", err)
		os.Exit(1)
	}
	followDuckDBWithGoMemoryLimit(log)
	go runPeriodicColdCacheEviction(log)
	// The id file follows the disk: with a persistent cache volume this
	// executor keeps its share of segments, and its cache, across restarts.
	affinity, err := segments.LoadOrCreateWriterID(env.LogsDataDir)
	if err != nil {
		log.Error("Failed to load the query executor's affinity id", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if env.QuerierWarmHours > 0 {
		// Lists executors only, never fetches results: no client TLS needed.
		registry := query.NewRegistry(client.Conn, env.QuerierToken, nil, log)
		cacheDir := segments.CacheDir(env.LogsDataDir)
		// The first call discovers synchronously; this executor isn't one yet.
		joining := slices.ContainsFunc(registry.Executors(), func(executor query.Executor) bool {
			withAffinity, ok := executor.(interface{ Affinity() string })
			return !ok || withAffinity.Affinity() != affinity
		})
		warmed := make(chan struct{})
		go func() {
			defer close(warmed)
			warmQuerierCache(ctx, log, registry, store, affinity, joining)
		}()
		go func() {
			err := query.ServePrefetch(ctx, client.Conn, registry, affinity, func(record *segments.SegmentRecord) {
				segments.WarmCache(ctx, store, cacheDir, []*segments.SegmentRecord{record}, record.SizeBytes)
			}, log)
			if err != nil {
				log.Warn("Pre-fetching uploaded segments is off", "error", err)
			}
		}()
		if joining && env.QuerierWarmWait > 0 {
			waitForWarmCache(ctx, log, warmed, env.QuerierWarmWait)
		}
	}
	// The catalog tells a segment replaced since a fragment was planned from
	// a lost one; without it, both are left out as before.
	var catalog segments.SegmentCatalog
	if env.DatabaseDsn != "" {
		catalog = &segments.SegmentRepository{}
	} else {
		log.Warn("DATABASE_DSN is not set: fragments planned on replaced segments answer without them")
	}
	executor := query.NewLocalExecutor(
		env.NatsServerName, duckHandle.DB, store, segments.CacheDir(env.LogsDataDir), catalog,
	)
	err = query.Serve(ctx, query.ServeConfig{
		Conn:          client.Conn,
		Executor:      executor,
		ResultsDir:    resultsDir,
		ListenAddr:    env.QuerierGRPCAddr,
		AdvertiseAddr: env.QuerierAdvertiseAddr,
		Token:         env.QuerierToken,
		Concurrency:   env.QuerierConcurrency,
		Log:           log,
		Affinity:      affinity,
		TLS:           resultsTLS,
	})
	client.Close()
	// A clean Close is what deletes DuckDB's spill files.
	if closeErr := duckHandle.Close(); closeErr != nil {
		log.Warn("Failed to close the query executor's DuckDB", "error", closeErr)
	}
	if err != nil {
		log.Error("Query executor stopped", "error", err)
		os.Exit(1)
	}
	log.Info("Query executor stopped")
}

// queryExecutorMemoryFraction is the executor DuckDB's share of the pod's
// memory limit; DuckDB's default 80% leaves Go, gRPC and the cache too little.
const queryExecutorMemoryFraction = 0.6

// brokerRaftLogInterval: how often a broker measures its Raft logs for
// obzly_broker_raft_log_bytes.
const brokerRaftLogInterval = time.Minute

// limitScratchDisk keeps what this replica writes to its data volume under
// SCRATCH_DISK_LIMIT.
func limitScratchDisk(log *slog.Logger) {
	env := config.GetEnv()
	options, ok := scratchOptions(env)
	if !ok {
		return
	}
	shares, err := segments.SetScratchLimit(options)
	if err != nil {
		// Not worth stopping for: the chart sets it, and it worked without.
		log.Error("SCRATCH_DISK_LIMIT is invalid; the scratch disk isn't limited", "error", err)
		return
	}
	log.Info("Scratch disk limited", "limitMB", shares.Limit>>20, "spillMB", shares.Spill>>20,
		"cacheMB", shares.Cache>>20, "queryResultsMB", shares.Results>>20, "segmentsMB", shares.Segments>>20)
	go segments.WatchScratch(context.Background())
}

// scratchOptions is what a replica of this role keeps on its data volume;
// false when it has no limit to keep to.
func scratchOptions(env config.EnvVariables) (segments.ScratchOptions, bool) {
	mode := env.ServiceMode
	if env.ScratchDiskLimit == "" || !mode.RunsSignalStorage() && !mode.IsQuerier() {
		return segments.ScratchOptions{}, false
	}
	options := segments.ScratchOptions{
		Size: env.ScratchDiskLimit, DataDir: env.LogsDataDir, CacheMax: env.ColdCacheMaxSizeMB << 20,
		// Without object storage a worker's segments are the only copy.
		WritesSegments:    mode.RunsBackgroundWorkers() && env.ObjectStorageURL != "",
		OneSpillingHandle: mode.IsQuerier(),
	}
	if mode.ServesHTTP() {
		options.Results = int64(env.QueryJobResultsTotalMB) << 20
	}
	return options, true
}

// openQueryExecutorDB opens the executor's DuckDB capped at limit ("" keeps
// DuckDB's default) and threads (0 keeps DuckDB's: every core of the node),
// spilling to spillDir.
func openQueryExecutorDB(limit, spillDir string, threads int) (*segments.Handle, error) {
	// DuckDB deletes its spill files only on a clean Close, so an executor
	// that was OOM-killed left them on the persistent volume.
	if err := os.RemoveAll(spillDir); err != nil {
		return nil, fmt.Errorf("failed to clear the duckdb spill directory: %w", err)
	}
	return segments.OpenHandle(segments.HandleOptions{
		Kind: "query_executor", MemoryLimit: limit, SpillRoot: spillDir, Threads: threads,
		Setup: segments.RegisterNormalizationFunctions,
	})
}

// querierWarmPeerWait: after this executor is discoverable, how long it
// waits for the others restarting with it before deciding its share.
const querierWarmPeerWait = 15 * time.Second

// waitForWarmCache holds an executor joining running ones until its cache is
// warm, at most wait: it takes no fragments meanwhile, and its readiness
// probe (the results port) holds a rolling update. The update used to move
// on at once, so the next executor restarted while this one, alone, warmed
// the other's share too and read the rest of every query from object storage.
func waitForWarmCache(ctx context.Context, log *slog.Logger, warmed <-chan struct{}, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-warmed:
	case <-ctx.Done():
	case <-timer.C:
		log.Info("Taking query fragments before the cache is warm; it keeps warming", "waited", wait)
	}
}

// warmQuerierCache downloads this executor's share of the last
// QUERIER_WARM_HOURS of segments into its cache, up to half of it (the rest
// stays for what queries bring in), so the first wide search after a
// restart doesn't read everything from object storage. Joining running
// executors, its share is clear at once; else it waits until it is
// discoverable and for the others starting with it.
func warmQuerierCache(
	ctx context.Context, log *slog.Logger, registry *query.Registry, store *segments.ObjectStore, affinity string,
	joining bool,
) {
	if !joining && !waitForQuerierPeers(ctx, registry, affinity) {
		return
	}
	env := config.GetEnv()
	started := time.Now()
	records, err := (&segments.SegmentRepository{}).ListUploadedSince(
		time.Now().UTC().Add(-time.Duration(env.QuerierWarmHours) * time.Hour))
	if err != nil {
		log.Warn("Failed to list segments to warm the query cache", "error", err)
		return
	}
	owned := query.Owned(records, registry.Executors(), affinity)
	cacheDir := segments.CacheDir(env.LogsDataDir)
	limit := segments.ColdCacheLimit(cacheDir, env.ColdCacheMaxSizeMB<<20)
	// Trimmed first: the cache a restart kept plus the warm-up outgrew the
	// volume before the periodic eviction's next pass.
	if err := segments.EvictColdCache(cacheDir, limit/2); err != nil {
		log.Warn("Failed to trim the query cache before warming it", "error", err)
	}
	result := segments.WarmCache(ctx, store, cacheDir, owned, limit/2)
	log.Info("Query cache warmed", "hours", env.QuerierWarmHours, "segments", len(owned),
		"downloaded", result.Downloaded, "alreadyCached", result.Cached, "failed", result.Failed,
		"bytes", result.Bytes, "duration", time.Since(started).Round(time.Second))
}

// waitForQuerierPeers waits until this executor is discoverable, then for
// the others starting with it; false when ctx ends first.
func waitForQuerierPeers(ctx context.Context, registry *query.Registry, affinity string) bool {
	discoverable := func() bool {
		for _, executor := range registry.Executors() {
			if withAffinity, ok := executor.(interface{ Affinity() string }); ok &&
				withAffinity.Affinity() == affinity {
				return true
			}
		}
		return false
	}
	for !discoverable() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(querierWarmPeerWait):
		return true
	}
}

// setUpBroker connects to the JetStream ingest buffer (in-process in
// SERVICE_MODE=all) and creates the ingest streams. Failure stops the replica.
func setUpBroker(log *slog.Logger) {
	env := config.GetEnv()
	name := fmt.Sprintf("obzly-%s-%s", env.ServiceMode, env.NatsServerName)

	var client *broker.Client
	var err error
	if env.EmbedsBroker() {
		client, err = broker.StartInProcess(env.NatsServerName, env.JetStreamDir, log)
	} else {
		client, err = broker.Connect(env.NatsURL, env.NatsToken, name, natsClientTLS(log),
			broker.WithZoneFollowing(env.NatsFollowZone))
	}
	if err != nil {
		log.Error("Failed to connect to the NATS broker", "error", err)
		os.Exit(1)
	}

	settings := broker.StreamSettings{Replicas: env.JetStreamReplicas, MaxBytes: env.IngestStreamMaxBytes}
	if err := client.EnsureIngestStreamsWithRetry(settings, log); err != nil {
		log.Error("Failed to set up the ingest streams", "error", err)
		os.Exit(1)
	}
	broker.SetDefault(client)
	go client.FollowZone(context.Background(), log, query.RemoteRunning)
	segments.SetUploadNotifier(func(record *segments.SegmentRecord) { query.PublishUploaded(client.Conn, record) })
	// Receivers spread a busy project's batches over its lanes; workers place
	// lane shards by the same counts.
	if env.IngestLanes == config.IngestLanesAuto {
		lanes := broker.NewLaneCache(broker.NewPostgresLaneStore(storage.GetDb()), cache.GetCache(), log)
		broker.SetLaneCache(lanes)
		go lanes.Run(context.Background())
	}
	// In-process there is no network to save on.
	if env.IngestCompression == config.IngestCompressionAuto && !env.EmbedsBroker() {
		gate := broker.NewCompressionGate(cache.GetCache(), system_health.EveryReplicaReadsCompressed, log)
		broker.SetCompressionGate(gate)
		go gate.Run(context.Background())
	}
	log.Info("JetStream ingest buffer connected",
		"embedded", env.EmbedsBroker(), "replicas", env.JetStreamReplicas)
}

// queryHandleMemoryFraction: each search DuckDB handle's share of the
// container's memory limit (DuckDB would default each to 80%).
const queryHandleMemoryFraction = 0.4

// A worker's search handles (logs, AI logs, spans, metrics, and each SQL
// sandbox) get 1/16 of the container each, between 256 and 512 MB: 268 MB at
// 4 GiB, 403 MB at 6 GiB. A worker only searches for background work
// (inventory PromQL, alert rules, AI budgets, correlation) over small
// windows, spilling past the cap. They had 1 GB (logs) and 1.6 GB (spans,
// metrics, at 4 GiB), and the inventory's PromQL on the metrics handle drove
// 1.3-2.3 GB spikes that OOM-killed workers.
const (
	workerQuerierMemoryShare = 1.0 / 16
	workerQuerierMemoryFloor = 256_000_000
	workerQuerierMemoryCap   = 512_000_000
)

// workerQuerierThreads caps each search handle's threads on a worker. Without
// a pod CPU limit DuckDB starts one per core of the node, each with its own
// row-group buffers, which neither go_memstats nor duckdb_memory() shows.
const workerQuerierThreads = 2

// workerRareSearchMemoryLimit caps the search handles of the RUM and kept AI
// content streams on a worker, which searches neither (the RUM summary builder
// reads in SQL sandboxes with a cap of their own). At a full share each, the
// caps would add up to more than a 4 GiB pod.
const workerRareSearchMemoryLimit = "64MB"

// ingestConsumers stops the JetStream shard runners and waits for them to
// release their shards (flush, upload, ack). Nil unless they run.
var ingestConsumers func()

// ackConfirmTimeout: how long a stopping worker waits for JetStream to confirm
// its last acks, within the 180 s grace period of the shipped manifests.
const ackConfirmTimeout = 20 * time.Second

// startIngestConsumers makes this all/worker replica a segment writer for its
// share of each signal's ingest shards.
func startIngestConsumers(log *slog.Logger) {
	env := config.GetEnv()
	logsStore, okLogs := logs_core.GetLogCoreRepository().(*logs_parquetstore.LogParquetStore)
	aiStore, okAI := logs_core.GetAIRepository().(*logs_parquetstore.LogParquetStore)
	contentStore, okContent := logs_core.GetAIContentRepository().(*logs_parquetstore.LogParquetStore)
	rumStore, okRUM := logs_core.GetRUMRepository().(*logs_parquetstore.LogParquetStore)
	spansStore, okSpans := spans_core.GetSpanCoreRepository().(*spans_parquetstore.SpanParquetStore)
	metricsStore, okMetrics := metrics_core.GetMetricCoreRepository().(*metrics_parquetstore.MetricParquetStore)
	if !okLogs || !okAI || !okContent || !okRUM || !okSpans || !okMetrics {
		log.Error("JetStream ingest needs the Parquet stores")
		os.Exit(1)
	}
	logsWriter := mustDurableWriter(log, "logs", logsStore.NewDurableWriter)
	aiWriter := mustDurableWriter(log, "AI logs", aiStore.NewDurableWriter)
	contentWriter := mustDurableWriter(log, "AI content", contentStore.NewDurableWriter)
	rumWriter := mustDurableWriter(log, "RUM", rumStore.NewDurableWriter)
	spansWriter := mustDurableWriter(log, "spans", spansStore.NewDurableWriter)
	metricsWriter := mustDurableWriter(log, "metrics", metricsStore.NewDurableWriter)

	target, maxAge := env.IngestL0TargetBytes, env.IngestL0MaxAge
	sinks := map[string]*ingest.Sink{
		broker.SignalLogs: logs_jetstream.NewSink(map[string]logs_jetstream.Writer{
			logs_core.StreamLogs:      logsWriter,
			logs_core.StreamAILogs:    aiWriter,
			logs_core.StreamAIContent: contentWriter,
			logs_core.StreamRUM:       rumWriter,
		}, target, maxAge, log),
		broker.SignalSpans:   spans_jetstream.NewSink(spansWriter, target, maxAge, log),
		broker.SignalMetrics: metrics_jetstream.NewSink(metricsWriter, metricsWriter.Series(), target, maxAge, log),
	}

	budgetBytes := ingestBufferBudget(env.IngestBufferMaxBytes, segments.ContainerMemoryLimit())
	budget := ingest.NewBudget(budgetBytes)
	for _, sink := range sinks {
		sink.SetBudget(budget)
		sink.SetMaxAckPending(env.IngestMaxAckPending)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var runners []*broker.ShardRunner
	for signal, sink := range sinks {
		runner, err := broker.NewShardRunner(broker.Default(), cache.GetCache(), signal,
			ingest.AckWait, sink, log, broker.WithConsumerLimits(env.IngestMaxAckPending, env.IngestConsumerReplicas))
		if err != nil {
			log.Error("Failed to set up an ingest consumer", "signal", signal, "error", err)
			os.Exit(1)
		}
		// Compaction follows the same shard leases.
		broker.RegisterRunner(runner)
		runners = append(runners, runner)
	}
	// By load across signals unless INGEST_SHARD_BALANCE=count; set before
	// the runners start, so they never claim by count first.
	if env.IngestShardBalance == config.IngestShardBalanceLoad {
		maxLanes := 0
		if env.IngestLanes == config.IngestLanesAuto {
			maxLanes = env.IngestMaxLanes
		}
		balancer := broker.NewBalancer(cache.GetCache(), runners, log,
			broker.WithLanes(maxLanes, broker.DefaultLaneCache()))
		wg.Add(1)
		go func() {
			defer wg.Done()
			balancer.Run(ctx)
		}()
	}
	for _, runner := range runners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runner.Run(ctx)
		}()
	}
	ingestConsumers = func() {
		cancel()
		wg.Wait()
		confirmCtx, stop := context.WithTimeout(context.Background(), ackConfirmTimeout)
		defer stop()
		var confirming sync.WaitGroup
		for _, sink := range sinks {
			confirming.Go(func() { sink.ConfirmAcks(confirmCtx) })
		}
		confirming.Wait()
	}
	log.Info("JetStream ingest consumers started", "l0TargetBytes", target, "l0MaxAge", maxAge,
		"bufferBudget", budgetBytes, "maxAckPending", env.IngestMaxAckPending,
		"consumerReplicas", env.IngestConsumerReplicas, "shardBalance", env.IngestShardBalance)
}

// ingestBufferBudget is INGEST_BUFFER_MAX_BYTES: 0 picks
// ingest.DefaultBufferBudget, negative is no budget.
func ingestBufferBudget(setting, containerBytes int64) int64 {
	switch {
	case setting < 0:
		return 0
	case setting == 0:
		return ingest.DefaultBufferBudget(containerBytes)
	}
	return setting
}

// mustDurableWriter exits when a store's durable writer can't be created.
func mustDurableWriter[W any](log *slog.Logger, name string, newWriter func() (W, error)) W {
	writer, err := newWriter()
	if err != nil {
		log.Error("Failed to set up a JetStream writer", "stream", name, "error", err)
		os.Exit(1)
	}
	return writer
}

func stopIngestConsumers(log *slog.Logger) {
	if ingestConsumers == nil {
		return
	}
	ingestConsumers()
	log.Info("JetStream ingest consumers released their shards")
}

// selfTracing is set once startSelfTracing installs a tracer provider.
var selfTracing *system_selftracing.Tracing

// selfTracingShutdownTimeout bounds the final span flush at shutdown.
const selfTracingShutdownTimeout = 5 * time.Second

// startSelfTracing traces SELF_TRACING_SAMPLE_RATE of this replica's requests
// and background passes into the system project, via the local spans store.
// A failure disables tracing, never the replica.
func startSelfTracing(log *slog.Logger) {
	env := config.GetEnv()
	if env.SelfTracingSampleRate == 0 {
		log.Info("Self-tracing disabled (SELF_TRACING_SAMPLE_RATE=0)")
		return
	}

	project, err := projects_services.GetProjectService().EnsureSystemProject()
	if err != nil {
		log.Error("Self-tracing disabled: failed to set up the system project", "error", err)
		return
	}

	selfTracing = system_selftracing.Start(system_selftracing.Options{
		ProjectID:  project.ID,
		SampleRate: env.SelfTracingSampleRate,
		Attributes: []attribute.KeyValue{
			attribute.String("service.version", env.AppVersion),
			attribute.String("obzly.service_mode", string(env.ServiceMode)),
			attribute.String("obzly.site_id", env.SiteID),
		},
	})
	log.Info("Self-tracing enabled", "sampleRate", env.SelfTracingSampleRate, "projectId", project.ID)
}

// stopSelfTracing writes buffered spans into the spans store. Call it
// before the final segment flush.
func stopSelfTracing(log *slog.Logger) {
	if selfTracing == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), selfTracingShutdownTimeout)
	defer cancel()
	if err := selfTracing.Shutdown(ctx); err != nil {
		log.Warn("Failed to flush self-tracing spans", "error", err)
	}
}

// waitForShutdownSignal is the SERVICE_MODE=worker counterpart of
// startServerWithGracefulShutdown: block until a shutdown signal, then flush.
func waitForShutdownSignal(log *slog.Logger) {
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit
	log.Info("Shutdown signal received")

	alerting.GetEvaluator().Stop()
	stopSelfTracing(log)
	flushAllSegmentsOnce(log)
	uploadOwnSegmentsBeforeExit(log)
	stopIngestConsumers(log)
	broker.ShutdownDefault()
	system_health.StopReporter()

	log.Info("Worker shut down")
}

// startOtlpGrpcServer starts the shared OTLP gRPC receiver on OtlpGrpcPort
// (default 4317), with every signal's service registered. A bind failure exits.
func startOtlpGrpcServer(log *slog.Logger) *grpc.Server {
	env := config.GetEnv()
	port := env.OtlpGrpcPort

	var tlsConfig *tls.Config
	if env.OtlpGrpcTLSCertFile != "" {
		var err error
		tlsConfig, err = tlsutil.ServerConfig(env.OtlpGrpcTLSCertFile, env.OtlpGrpcTLSKeyFile)
		if err != nil {
			log.Error("Failed to load the OTLP gRPC TLS certificate", "error", err)
			os.Exit(1)
		}
	} else {
		log.Warn("OTLP gRPC is plaintext: API keys cross the network unencrypted unless TLS is " +
			"terminated in front of it; set OTLP_GRPC_TLS_CERT_FILE and OTLP_GRPC_TLS_KEY_FILE to serve TLS")
	}

	listener, err := otlp.Listen(port)
	if err != nil {
		log.Error("Failed to start OTLP gRPC server", "error", err)
		os.Exit(1)
	}

	grpcServer := otlp.NewGRPCServer(tlsConfig)
	otlp_logs.RegisterGRPCServer(grpcServer)
	otlp_traces.RegisterGRPCServer(grpcServer)
	otlp_metrics.RegisterGRPCServer(grpcServer)

	go func() {
		log.Info("OTLP gRPC server listening", "port", port, "tls", tlsConfig != nil)
		if err := grpcServer.Serve(listener); err != nil {
			log.Error("OTLP gRPC server stopped unexpectedly", "error", err)
		}
	}()

	return grpcServer
}

// queryResultsClientTLS is how coordinators dial executors' result
// listeners: nil (plaintext) unless QUERY_RESULTS_TLS_* asks for TLS.
func queryResultsClientTLS(log *slog.Logger) *tls.Config {
	env := config.GetEnv()
	if !env.QueryResultsClientTLS() {
		return nil
	}
	tlsConfig, err := tlsutil.ClientConfig(env.QueryResultsTLSCAFile, env.QueryResultsTLSServerName)
	if err != nil {
		log.Error("Invalid query results TLS settings", "error", err)
		os.Exit(1)
	}
	return tlsConfig
}

// natsClientTLS is how replicas dial the brokers: nil (plaintext) unless
// NATS_TLS_CA_FILE or a client certificate asks for TLS.
func natsClientTLS(log *slog.Logger) *tls.Config {
	env := config.GetEnv()
	if !env.NatsClientTLS() {
		return nil
	}
	tlsConfig, err := broker.ClientTLS(env.NatsTLSCAFile, env.NatsTLSClientCertFile, env.NatsTLSClientKeyFile)
	if err != nil {
		log.Error("Invalid NATS TLS settings", "error", err)
		os.Exit(1)
	}
	return tlsConfig
}

func startServerWithGracefulShutdown(log *slog.Logger, app *gin.Engine, grpcServer *grpc.Server) {
	host := ""
	if config.GetEnv().EnvMode == env_utils.EnvModeDevelopment {
		// Localhost in dev avoids a Windows firewall prompt on each run.
		host = "127.0.0.1"
	}

	srv := &http.Server{
		Addr:    host + ":" + config.GetEnv().HTTPPort,
		Handler: app,
		// ReadHeaderTimeout is the slowloris guard; ReadTimeout is generous for large
		// ingest batches and bounds only reading the request: net/http clears the
		// deadline once the body is read, so a 170 s query is not cut at 60 s.
		// No WriteTimeout: Live Tail holds SSE responses open.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			// Exit rather than run without an HTTP server: a busy or bad HTTP_PORT
			// must be loud.
			log.Error("HTTP server could not start", "addr", srv.Addr, "error", err)
			os.Exit(1)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit
	log.Info("Shutdown signal received")

	alerting.GetEvaluator().Stop() // before the drain: another replica takes the rules over

	// /system/ready already fails (config.IsShouldShutdown), but the load
	// balancer only notices at its next probe; keep serving until it has
	// deregistered this replica, or requests arriving meanwhile are refused.
	if drain := time.Duration(config.GetEnv().ShutdownDrainSeconds) * time.Second; drain > 0 {
		log.Info("Draining before shutdown", "delay", drain)
		time.Sleep(drain)
	}

	// Stop accepting work in every protocol before flushing: a request arriving
	// after the flush would write rows that are never flushed. Ingest requests
	// are short; shutdownIngestWait covers them. Live Tail streams end here.
	srv.RegisterOnShutdown(config.StopServing)
	srv.RegisterOnShutdown(logs_queryjobs.GetQueryJobService().StopAccepting)
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), shutdownIngestWait)
	defer cancel()
	idle := true
	if err := srv.Shutdown(ctx); err != nil {
		idle = false
		if !errors.Is(err, context.DeadlineExceeded) {
			log.Error("HTTP server shutdown failed", "error", err)
		}
	}
	// nil on a control plane, which never starts the OTLP gRPC listener.
	if grpcServer != nil {
		stopGRPCWithDeadline(log, grpcServer, grpcShutdownTimeout)
	}

	// A control plane has no ingest pipeline or segment buffers; these steps would
	// panic on its unwired storage engine.
	if config.GetEnv().ServiceMode.RunsSignalStorage() {
		// Before the flush below, so buffered self-trace spans land in segments.
		stopSelfTracing(log)
		rum_receiving.Stop()

		// Flush buffered rows, or they are lost. Every producer is stopped by now.
		flushAllSegmentsOnce(log)

		// Last chance for this replica's newest segments: on an emptyDir they
		// die with the pod.
		uploadOwnSegmentsBeforeExit(log)

		stopIngestConsumers(log)
		broker.ShutdownDefault()
	}

	system_health.StopReporter()

	// Data is safe now; queries still running (a Logs query takes up to 170 s)
	// may finish within SHUTDOWN_REQUEST_GRACE_SECONDS. If the pod is killed
	// first, only they are cut off.
	if !idle {
		waitForRequests(log, srv, started)
	}
	// Query jobs run outside requests: they get the same grace, then the rest
	// are stopped and report that a restart interrupted them.
	if config.GetEnv().ServiceMode.RunsSignalStorage() && config.GetEnv().ServiceMode.ServesHTTP() {
		grace := time.Duration(config.GetEnv().ShutdownRequestGraceSeconds) * time.Second
		jobsCtx, cancelJobs := context.WithTimeout(context.Background(), max(grace-time.Since(started), 0))
		logs_queryjobs.GetQueryJobService().Shutdown(jobsCtx)
		cancelJobs()
	}

	log.Info("Server gracefully stopped")
}

// shutdownIngestWait: how long in-flight requests get before the buffered
// rows are flushed; ingest requests finish well within it.
const shutdownIngestWait = 10 * time.Second

// waitForRequests waits for the HTTP requests still running, until
// SHUTDOWN_REQUEST_GRACE_SECONDS after the server stopped accepting them.
func waitForRequests(log *slog.Logger, srv *http.Server, started time.Time) {
	grace := time.Duration(config.GetEnv().ShutdownRequestGraceSeconds) * time.Second
	remaining := grace - time.Since(started)
	if remaining <= 0 {
		return
	}
	log.Info("Waiting for in-flight requests", "upTo", remaining)
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Warn("In-flight requests still running at the end of the grace period", "grace", grace)
	}
}

// grpcShutdownTimeout bounds GracefulStop, which otherwise waits forever on
// a client that keeps a stream open.
const grpcShutdownTimeout = 10 * time.Second

// stopGRPCWithDeadline lets in-flight OTLP exports finish for up to timeout,
// then closes whatever is left so the buffered-row flush that follows still
// runs inside the pod's termination grace period.
func stopGRPCWithDeadline(log *slog.Logger, server *grpc.Server, timeout time.Duration) {
	stopped := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(timeout):
		log.Warn("OTLP gRPC server did not stop gracefully in time, forcing", "timeout", timeout)
		server.Stop()
		<-stopped
	}
}

// setUpRoutes mounts this replica's HTTP surface: setUpIdentityRoutes (users,
// SSO, MFA, settings) in every HTTP mode, and setUpSiteRoutes (signal data)
// only where RunsSignalStorage(). Both share one protected group so the MFA
// ordering rule lives in one place.
func setUpRoutes(r *gin.Engine) {
	mode := config.GetEnv().ServiceMode
	v1 := r.Group("/api/v1")

	// Swagger UI only in development: it maps every endpoint, unauthenticated.
	if config.GetEnv().EnvMode == env_utils.EnvModeDevelopment {
		v1.GET("/docs/swagger/*any", swaggerui.Handler())
	}

	// Bodies are capped on every /api/v1 route but logs receiving, which
	// keeps its own larger limit (mounted on v1 itself in setUpSiteRoutes);
	// OTLP and remote write live outside /api/v1 with theirs.
	limited := v1.Group("", bodylimit.Middleware(int64(config.GetEnv().APIMaxBodyMB)<<20))
	protected := setUpIdentityRoutes(r, limited)
	// Obzly settings → Email and Notification channels, in every mode.
	alerting.GetSettingsController().RegisterRoutes(protected)
	sharedconfig.GetController().RegisterRoutes(protected)
	sharedconfig.GetController().RegisterPublicRoutes(r)

	if mode.RunsSignalStorage() {
		setUpSiteRoutes(r, v1, protected)
	}
	if mode.IsControlPlane() {
		setUpControlPlaneRoutes(r, protected)
	}
}

// setUpControlPlaneRoutes mounts the Site registry and grants API, the public
// JWKS endpoint and the Site reverse proxy. It must run before mountFrontend
// so /sites/:siteId/*path wins over the SPA fallback.
func setUpControlPlaneRoutes(r *gin.Engine, protected *gin.RouterGroup) {
	control_plane_controllers.GetJWKSController().RegisterRoutes(r)
	control_plane_controllers.GetSiteController().RegisterRoutes(protected)
	control_plane_controllers.GetGrantController().RegisterRoutes(protected)
	control_plane_controllers.GetSSOSiteMappingController().RegisterRoutes(protected)
	organizations.GetController().RegisterRoutes(protected)
	organizations.GetController().RegisterSCIMRoutes(r.Group("/scim/v2"))
	organizations.GetController().RegisterSitePlanRoutes(r)
	control_plane_controllers.GetSigningKeyController().RegisterRoutes(protected)
	synthetics.GetController().RegisterRoutes(protected)
	synthetics.GetProbeController().RegisterRoutes(r)

	// The proxy isn't on `protected` (rooted at /api/v1): a Site's /api/v1 is at
	// /sites/{id}/api/v1, so it gets its own group with the same middlewares.
	authMiddleware := users_middleware.AuthMiddleware(users_services.GetUserService())
	control_plane_controllers.GetProxyController().
		RegisterRoutes(r, authMiddleware, users_middleware.RequireMFAIfEnforced())

	// OTLP for Sites the senders can't reach, relayed to the Site's api_url.
	control_plane_controllers.GetIngestRelayController().RegisterRoutes(r)
	// Visitors' RUM data for those Sites: anonymous, so no session or auth here.
	control_plane_controllers.GetRumRelayController().RegisterRoutes(r)
}

// setUpIdentityRoutes mounts the identity/admin surface and returns the
// protected group (Bearer auth + MFA enforcement already applied) for the
// caller to keep registering data routes onto.
func setUpIdentityRoutes(r *gin.Engine, v1 *gin.RouterGroup) *gin.RouterGroup {
	// Public routes: only user auth.
	userController := users_controllers.GetUserController()
	userController.RegisterRoutes(v1)
	// Login-time MFA endpoints, authorized by the challenge token.
	mfa_controllers.GetMFAController().RegisterPublicRoutes(v1)
	downdetect.GetDowndetectController().RegisterRoutes(v1)
	system_healthcheck.GetHealthcheckController().RegisterRoutes(v1)
	// Unauthenticated, secret-free "who am I" for registering this backend as a Site.
	system_siteinfo.GetController().RegisterRoutes(v1)

	userService := users_services.GetUserService()
	authMiddleware := users_middleware.AuthMiddleware(userService)

	protected := v1.Group("")
	protected.Use(authMiddleware)

	// Self-service MFA routes and sign-out go BEFORE the MFA-enforcement middleware: the
	// first are how an admin satisfies it. Everything after requires MFA when enforced.
	mfa_controllers.GetMFAController().RegisterProtectedRoutes(protected)
	userController.RegisterSessionRoutes(protected)
	protected.Use(users_middleware.RequireMFAIfEnforced())

	audit_logs.GetAuditLogController().RegisterRoutes(protected)
	userController.RegisterProtectedRoutes(protected)
	users_controllers.GetSettingsController().RegisterRoutes(protected)
	sso_controllers.GetConnectorController().RegisterRoutes(protected)
	users_controllers.GetManagementController().RegisterRoutes(protected)
	useraccess.GetController().RegisterRoutes(protected)
	users_controllers.GetUserPlanController().RegisterRoutes(protected)
	access_tokens.GetAccessTokenController().RegisterRoutes(protected)
	oauth.GetOAuthController().RegisterRoutes(protected)
	// Saved Cost Explorer and Posture Trends views belong to the user, like the account.
	savedviews.GetController().RegisterRoutes(protected)
	// Served everywhere: a control plane reports its own schema, a Site
	// adds its rewrite and segment backlog (the service checks the mode).
	system_upgradestatus.GetController().RegisterRoutes(protected)
	system_health.GetController().RegisterRoutes(protected)

	return protected
}

// setUpSiteRoutes mounts everything that reads or writes signal data -
// the half a control plane never serves itself.
func setUpSiteRoutes(r *gin.Engine, v1 *gin.RouterGroup, protected *gin.RouterGroup) {
	logs_receiving.GetReceivingController().RegisterRoutes(v1)

	// OTLP/HTTP receivers at the root (POST /v1/logs, /v1/traces), the default
	// path of every OTLP exporter.
	// Requests a control plane relays carry its signed token and need a key with
	// the relay scope; direct ones pass through unchanged.
	otlpRoutes := r.Group("/", otlp.RelayMiddleware())
	otlp_logs.GetHTTPController().RegisterRoutes(otlpRoutes)
	otlp_traces.GetHTTPController().RegisterRoutes(otlpRoutes)
	otlp_metrics.GetHTTPController().RegisterRoutes(otlpRoutes)

	// Prometheus remote write: root-mounted with API-key auth, like OTLP/HTTP.
	prometheus_remotewrite.GetHTTPController().RegisterRoutes(r)

	// Cloud cost and posture from probes (POST /v1/cloud/*): root-mounted with
	// API-key auth like OTLP/HTTP, but the key needs the cloud scope.
	cloudcost.GetController().RegisterReceiver(r)
	posture.GetController().RegisterReceiver(r)
	// Browser monitors' screenshots from probes.
	screenshots.GetController().RegisterReceiver(r)
	// Visitors' browser events (RUM): anonymous, with a web app's public key.
	rum_receiving.GetController().RegisterReceiver(r)

	// Jaeger- and Prometheus-compatible query APIs: root-mounted with their own
	// auth (readauth) for datasources that send a personal access token, not
	// a session; API keys are refused there.
	traces_jaeger.GetJaegerController().RegisterRoutes(r)
	metrics_promapi.GetController().RegisterRoutes(r)

	disk.GetDiskController().RegisterRoutes(protected)
	system_usage.GetController().RegisterRoutes(protected)
	projects_controllers.GetProjectController().RegisterRoutes(protected)
	projects_controllers.GetMembershipController().RegisterRoutes(protected)
	api_keys.GetApiKeyController().RegisterRoutes(protected)
	logs_querying.GetLogQueryController().RegisterRoutes(protected)
	logs_queryjobs.GetQueryJobController().RegisterRoutes(protected)
	logs_livetail.GetController().RegisterRoutes(protected)
	traces_querying.GetTraceQueryController().RegisterRoutes(protected)
	metrics_querying.GetMetricQueryController().RegisterRoutes(protected)
	servicemap.GetServiceMapController().RegisterRoutes(protected)
	datamigration.GetController().RegisterRoutes(protected)
	correlation_api.GetCorrelationController().RegisterRoutes(protected)
	dashboards_controllers.GetDashboardController().RegisterRoutes(protected)
	aiusage.GetAIUsageController().RegisterRoutes(protected)
	aiusage.GetBudgetController().RegisterRoutes(protected)
	alerting.GetController().RegisterRoutes(protected)
	inventory.GetController().RegisterRoutes(protected)
	cloudcost.GetController().RegisterRoutes(protected)
	posture.GetController().RegisterRoutes(protected)
	screenshots.GetController().RegisterRoutes(protected)
	ingestion.GetController().RegisterRoutes(protected)
	rum_apps.GetController().RegisterRoutes(protected)
	rum_reports.GetController().RegisterRoutes(protected)
	webanalytics.GetController().RegisterRoutes(protected)
	// Organizations live where users are managed: here only on a standalone
	// install (its own control plane); a Site enrolled in one has its
	// organizations there.
	if !config.GetEnv().SiteExchangeEnabled() {
		organizations.GetController().RegisterRoutes(protected)
		organizations.GetController().RegisterSCIMRoutes(r.Group("/scim/v2"))
	}
}

func setUpDependencies() {
	audit_logs.SetupDependencies()
	logs_core.SetupDependencies()
	spans_core.SetupDependencies()
	metrics_core.SetupDependencies()
	dashboards_services.SetupDependencies()

	if config.GetEnv().ServiceMode.IsControlPlane() {
		// Wiring only; main() ensures the signing key after migrations.
		control_plane_services.SetupDependencies(audit_logs.GetAuditLogService())
	}
}

// runIngestPipeline starts the background tasks tied to this replica serving
// ingest/query HTTP traffic (SERVICE_MODE all or api).
func runIngestPipeline(log *slog.Logger) {
	log.Info("Starting ingest pipeline...")

	// Query and Live Tail slots are leased (querylimit.Slots): a previous
	// run's expire on their own, so nothing is wiped at startup.

	go drainLegacyLogsQueue(log)

	// Flushes this replica's own write buffer, so it's tied to local ingest.
	go runPeriodicSegmentFlush(log)

	// Writes what each source sent to this replica, for the ingestion status.
	go ingestion.GetTracker().Run(context.Background())

	// Joins visitors' small requests before they are queued.
	rum_receiving.Start()

	// all/worker replicas upload after each compaction tick; an api replica has
	// no such tick, and nobody else can read its disk.
	if !config.GetEnv().ServiceMode.RunsBackgroundWorkers() && config.GetEnv().ObjectStorageURL != "" {
		go runPeriodicSegmentUpload(log)
	}

	log.Info("Ingest pipeline started successfully")
}

// runBackgroundCleanupWorkers starts the logs/spans/metrics quota, retention,
// compaction and reconciliation workers (SERVICE_MODE all or worker). Each
// pass is leader-locked, so many replicas are safe.
func runBackgroundCleanupWorkers(log *slog.Logger) {
	log.Info("Starting background cleanup workers...")

	logs_cleanup.GetLogCleanupBackgroundService().StartWorkers()
	spans_cleanup.GetSpanCleanupBackgroundService().StartWorkers()
	metrics_cleanup.GetMetricCleanupBackgroundService().StartWorkers()
	correlation_worker.GetCorrelationBackgroundService().StartWorkers()
	system_catalog.Start(context.Background(), log)
	// Rewrites legacy segments and dashboards to the attrnames rule
	// (leader-locked, stops when done).
	datamigration.GetWorker().Start(context.Background())
	// Alert rules (sharded leader locks) and notification delivery (outbox
	// rows claimed with SKIP LOCKED).
	if env := config.GetEnv(); env.UsesJetStream() {
		// SERVICE_MODE=all has the API's tails, ready to read: it needn't judge
		// rules in the past to spare itself.
		shift := alerting.MaxShift
		if env.ServiceMode.ServesHTTP() {
			shift = 0
		}
		alerting.GetEvaluator().UsePendingRows(alertTails, shift)
	}
	alerting.GetEvaluator().Start(context.Background())
	alerting.GetDispatcher().Start(context.Background())
	// Puts back AI budget rules an older replica removed (leader-locked).
	aiusage.GetAIUsageService().StartBudgetRuleSync(context.Background())
	// The alert on this Site's own health (leader-locked).
	system_health.GetService().StartRuleSync(context.Background())
	// The infrastructure inventory, rebuilt every 5 minutes (leader-locked).
	inventory.GetBuilder().Start(context.Background())
	// Web analytics hourly and daily rollups (leader-locked).
	webanalytics.GetBuilder().Start(context.Background())
	// AI usage and LLM overview hourly rollups (leader-locked).
	aiusage.GetRollupBuilder().Start(context.Background())
	rum_reports.GetBuilder().Start(context.Background())
	// Drops cost batches that never completed, hourly (leader-locked).
	cloudcost.GetService().StartMaintenance(context.Background())
	posture.GetService().StartMaintenance(context.Background())
	screenshots.GetService().StartSweep(context.Background())
	// A sample of uploaded segments against object storage, weekly.
	if url := config.GetEnv().ObjectStorageURL; url != "" {
		if store, err := segments.NewObjectStore(context.Background(), url); err != nil {
			log.Error("Integrity audit off: can't open object storage", "error", err)
		} else {
			system_integrity.Start(context.Background(), store, log)
		}
	}

	log.Info("Background cleanup workers started successfully")
}

// segmentFlushInterval bounds how long a below-threshold project's rows sit
// unqueryable in RAM before being flushed to a segment.
const segmentFlushInterval = 30 * time.Second

// runPeriodicSegmentFlush force-flushes the logs/spans/metrics writers so
// low-traffic projects show up in queries within a bounded time.
func runPeriodicSegmentFlush(log *slog.Logger) {
	ticker := time.NewTicker(segmentFlushInterval)
	defer ticker.Stop()

	for range ticker.C {
		flushAllSegmentsOnce(log)
	}
}

// segmentUploadInterval: how often an api replica uploads its own flushed
// segments. Until then they exist only on its local disk.
const segmentUploadInterval = 15 * time.Second

// shutdownUploadTimeout caps the final upload so shutdown fits in the pod's
// termination grace period (180s for workers, which also release their
// shards; more on api and single pods for the drain and the HTTP and gRPC
// deadlines).
const shutdownUploadTimeout = 15 * time.Second

// setUpLocalWriter gives this process its stream_segments.writer_id, stored in
// LOGS_DATA_DIR so it follows the disk. Worker replicas also upload rows
// written before writer_id existed.
func setUpLocalWriter(log *slog.Logger, mode config.ServiceMode) {
	writerID, err := segments.LoadOrCreateWriterID(config.GetEnv().LogsDataDir)
	if err != nil {
		log.Error("Failed to set up segment writer id", "error", err)
		os.Exit(1)
	}
	segments.SetLocalWriter(writerID, mode.RunsBackgroundWorkers())
	log.Info("Segment writer id loaded", "writerId", writerID)
	go runWriterHeartbeat(log, writerID)
}

// runWriterHeartbeat keeps this writer in segment_writers, so its pending
// segments aren't taken for orphans (segments.MarkOrphansLost). The first
// beat waits a tick, for migrations to create the table on an upgrade;
// nothing this young can be an orphan anyway.
func runWriterHeartbeat(log *slog.Logger, writerID string) {
	ticker := time.NewTicker(segments.WriterHeartbeatInterval)
	defer ticker.Stop()

	for range ticker.C {
		if config.IsShouldShutdown() {
			return
		}
		if err := segments.HeartbeatWriter(writerID, time.Now().UTC()); err != nil {
			log.Warn("Failed to record segment writer heartbeat", "error", err)
		}
	}
}

// runPeriodicSegmentUpload uploads this replica's own pending segments on a
// ticker - see runIngestPipeline for when it runs.
func runPeriodicSegmentUpload(log *slog.Logger) {
	ticker := time.NewTicker(segmentUploadInterval)
	defer ticker.Stop()

	for range ticker.C {
		if config.IsShouldShutdown() {
			return
		}
		uploadAllSegmentsOnce(log)
	}
}

// uploadOwnSegmentsBeforeExit runs one bounded upload pass after the final
// flush. A pass cut short leaves its segments pending; on a persistent
// volume they upload after the restart.
func uploadOwnSegmentsBeforeExit(log *slog.Logger) {
	if config.GetEnv().ObjectStorageURL == "" {
		return
	}

	done := make(chan struct{})
	go func() {
		uploadAllSegmentsOnce(log)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(shutdownUploadTimeout):
		log.Warn("Final segment upload did not finish before shutdown", "timeout", shutdownUploadTimeout)
	}
}

func uploadAllSegmentsOnce(log *slog.Logger) {
	for _, repository := range logs_core.GetAllRepositories() {
		if err := repository.UploadPendingSegments(); err != nil {
			log.Error("Failed to upload pending log segments", slog.String("error", err.Error()))
		}
	}
	if err := spans_core.GetSpanCoreRepository().UploadPendingSegments(); err != nil {
		log.Error("Failed to upload pending span segments", slog.String("error", err.Error()))
	}
	if err := metrics_core.GetMetricCoreRepository().UploadPendingSegments(); err != nil {
		log.Error("Failed to upload pending metric segments", slog.String("error", err.Error()))
	}
}

// coldCacheEvictionInterval is far longer than the flush interval: the cache
// takes many downloads to approach ColdCacheMaxSizeMB.
const coldCacheEvictionInterval = 10 * time.Minute

// runPeriodicColdCacheEviction enforces COLD_CACHE_MAX_SIZE_MB on the cold-tier
// download cache all three signals share. A no-op without a cold tier.
func runPeriodicColdCacheEviction(log *slog.Logger) {
	if config.GetEnv().ObjectStorageURL == "" {
		return
	}

	cacheDir := segments.CacheDir(config.GetEnv().LogsDataDir)
	maxBytes := segments.ColdCacheLimit(cacheDir, config.GetEnv().ColdCacheMaxSizeMB*1024*1024)
	if configured := config.GetEnv().ColdCacheMaxSizeMB * 1024 * 1024; maxBytes < configured {
		log.Info("Cold cache capped by its volume", "configuredMB", configured>>20, "capMB", maxBytes>>20)
	}

	evictOnce := func() {
		if err := segments.EvictColdCache(cacheDir, maxBytes); err != nil {
			log.Error("Failed to evict cold-tier cache", slog.String("error", err.Error()))
		}
	}

	evictOnce() // don't wait a full interval after a restart that inherited an already-oversized cache

	ticker := time.NewTicker(coldCacheEvictionInterval)
	defer ticker.Stop()
	for range ticker.C {
		evictOnce()
	}
}

// drainLegacyLogsQueue stores logs an older release left in the Valkey queue.
func drainLegacyLogsQueue(log *slog.Logger) {
	stored, err := logs_receiving.DrainLegacyQueue(log)
	if err != nil {
		log.Error("Failed to drain the legacy Valkey logs queue", "stored", stored, "error", err)
		return
	}
	if stored > 0 {
		log.Info("Drained the legacy Valkey logs queue", "stored", stored)
	}
}

func flushAllSegmentsOnce(log *slog.Logger) {
	for _, repository := range logs_core.GetAllRepositories() {
		if err := repository.ForceFlush(); err != nil {
			log.Error("Failed to flush pending log segments", slog.String("error", err.Error()))
		}
	}
	if err := spans_core.GetSpanCoreRepository().ForceFlush(); err != nil {
		log.Error("Failed to flush pending span segments", slog.String("error", err.Error()))
	}
	if err := metrics_core.GetMetricCoreRepository().ForceFlush(); err != nil {
		log.Error("Failed to flush pending metric segments", slog.String("error", err.Error()))
	}
}

// generateSwaggerDocs runs swag init in development; new docs show only after
// a restart, since swag generates Go files.
func generateSwaggerDocs(log *slog.Logger) {
	if config.GetEnv().EnvMode == env_utils.EnvModeProduction {
		return
	}

	currentDir, err := os.Getwd()
	if err != nil {
		log.Error("Failed to get current directory", "error", err)
		return
	}

	cmd := exec.Command("swag", "init", "-d", currentDir, "-g", "cmd/main.go", "-o", "swagger")

	output, err := cmd.CombinedOutput()
	if err != nil {
		log.Error("Failed to generate Swagger docs", "error", err, "output", string(output))
		return
	}

	log.Info("Swagger documentation generated successfully")
}

// alertTails is each signal's tail, for this replica's alert rules.
var alertTails = map[string]alerting.PendingRows{}

// workerTailMinBytes: a worker reads at least this much pending payload per
// refresh, one default-sized segment's worth.
const workerTailMinBytes = 64 << 20

// workerTailGate: a worker refreshes one tail at a time.
var workerTailGate = make(chan struct{}, 1)

// setUpTail returns the source of signal's rows still pending in JetStream, so
// queries don't lag by INGEST_L0_MAX_AGE (the broker connects after this). A
// worker's is a small one that only alert rules read.
func setUpTail(log *slog.Logger, signal, dataDir string,
	newTail func(dir string, log *slog.Logger, options ...ingest.TailOption) (*ingest.Tail, error),
) segments.TailSource {
	env := config.GetEnv()
	var options []ingest.TailOption
	if !env.ServiceMode.ServesHTTP() {
		options = append(options, ingest.WithWorkerLimits(
			int(max(env.IngestL0TargetBytes, workerTailMinBytes)), workerTailGate))
	}
	tail, err := newTail(filepath.Join(dataDir, "tail", signal), log, options...)
	if err != nil {
		log.Error("Failed to set up the tail", "signal", signal, "error", err)
		os.Exit(1)
	}
	alertTails[signal] = tail
	if !env.ServiceMode.ServesHTTP() {
		return segments.OnRequest(tail)
	}
	return tail
}

// setUpLogsStorage builds the logs storage engine and wires it in via
// logs_core.SetRepository. OBJECT_STORAGE_URL unset means local disk only.
func setUpLogsStorage(log *slog.Logger) {
	dataDir := config.GetEnv().LogsDataDir

	var opts []logs_parquetstore.Option
	objectStorageURL := config.GetEnv().ObjectStorageURL
	if objectStorageURL != "" {
		log.Info("Object storage configured, enabling cold tier", "url", objectStorageURL)

		store, err := segments.NewObjectStore(context.Background(), objectStorageURL)
		if err != nil {
			log.Error("Failed to open object storage bucket", "url", objectStorageURL, "error", err)
			os.Exit(1)
		}

		cacheDir := segments.CacheDir(dataDir)
		opts = append(opts, logs_parquetstore.WithObjectStore(store, cacheDir))
		if config.GetEnv().ServiceMode.ServesHTTP() {
			logs_queryjobs.SetUp(dataDir, store)
		}
	} else if config.GetEnv().ServiceMode.ServesHTTP() {
		logs_queryjobs.SetUp(dataDir, nil)
	}
	if config.GetEnv().ServiceMode.ServesHTTP() {
		go logs_queryjobs.RunExpiry(context.Background())
	}

	if config.GetEnv().UsesJetStream() {
		opts = append(
			opts,
			logs_parquetstore.WithTail(setUpTail(log, broker.SignalLogs, dataDir, logs_jetstream.NewTail)),
		)
	}

	// Histograms, dashboard series and alert rules (on workers) reuse finished
	// partitions' counts.
	if partitions := partcache.New(partcache.Valkey{Client: cache.GetCache()}, config.GetEnv().QueryCacheTTL,
		config.GetEnv().QueryCacheDelay); partitions != nil {
		opts = append(opts, logs_parquetstore.WithPartitionCache(partitions))
	}

	// A worker's searches are background work in a memory-capped container: an
	// oversized one should fail, not kill the worker.
	opts = append(opts,
		logs_parquetstore.WithQuerierMemoryLimit(searchMemoryLimit()),
		logs_parquetstore.WithQuerierThreads(searchThreads(config.GetEnv().ServiceMode)),
	)

	repository, err := logs_parquetstore.New(dataDir, opts...)
	if err != nil {
		log.Error("Failed to set up logs storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, "logs", repository.CleanupStaleTempFiles)

	logs_core.SetRepository(repository)

	aiRepository, err := logs_parquetstore.New(
		dataDir, append(opts, logs_parquetstore.WithStream(logs_core.StreamAILogs))...,
	)
	if err != nil {
		log.Error("Failed to set up AI logs storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, logs_core.StreamAILogs, aiRepository.CleanupStaleTempFiles)

	logs_core.SetAIRepository(aiRepository)

	contentRepository, err := logs_parquetstore.New(
		dataDir, append(opts, rareSearchOptions(logs_core.StreamAIContent, config.GetEnv().ServiceMode)...)...,
	)
	if err != nil {
		log.Error("Failed to set up AI content storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, logs_core.StreamAIContent, contentRepository.CleanupStaleTempFiles)

	logs_core.SetAIContentRepository(contentRepository)

	rumRepository, err := logs_parquetstore.New(
		dataDir, append(opts, rareSearchOptions(logs_core.StreamRUM, config.GetEnv().ServiceMode)...)...,
	)
	if err != nil {
		log.Error("Failed to set up RUM storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, logs_core.StreamRUM, rumRepository.CleanupStaleTempFiles)

	logs_core.SetRUMRepository(rumRepository)
}

// Memory gate for SQL mode's per-query DuckDB handles (segments.MemoryGate).
const (
	// sandboxMemoryFloor: a sandbox admitted with less would spill too much
	// to be useful; it waits for room instead.
	sandboxMemoryFloor = 256 << 20
	// sandboxMemoryWait: how long a sandbox waits for room before a 429.
	sandboxMemoryWait = 10 * time.Second
	// queryMemoryRefresh: how often the long-lived handles' use is re-read
	// and Go's memory limit follows.
	queryMemoryRefresh = 2 * time.Second
	// workerGoMemoryPercent: a worker's Go heap stays under this share of the
	// container even while DuckDB is idle (workerGoMemoryLimit).
	workerGoMemoryPercent = 45
)

// startQueryMemoryGate admits SQL-mode sandboxes within QUERY_MEMORY_FRACTION
// of the container and, unless GOMEMLIMIT is set, keeps Go's soft memory limit
// at what DuckDB leaves (goMemoryLimit, on a worker workerGoMemoryLimit), so Go
// collects harder while DuckDB is busy. A no-op without a container memory
// limit or with the fraction at 0.
func startQueryMemoryGate(log *slog.Logger) {
	container := segments.ContainerMemoryLimit()
	fraction := config.GetEnv().QueryMemoryFraction
	if container <= 0 || fraction <= 0 {
		log.Info("Query memory gate off", "containerLimit", container, "fraction", fraction)
		return
	}
	gate := segments.NewMemoryGate(int64(float64(container)*fraction), sandboxMemoryFloor, sandboxMemoryWait)
	segments.SetQueryMemoryGate(gate)
	goManaged := os.Getenv("GOMEMLIMIT") == ""
	limitOf := goMemoryLimit
	if mode := config.GetEnv().ServiceMode; mode.RunsBackgroundWorkers() && !mode.ServesHTTP() {
		buffered := ingestBufferBudget(config.GetEnv().IngestBufferMaxBytes, container)
		limitOf = func(containerBytes, nativeBytes int64) int64 {
			return workerGoMemoryLimit(containerBytes, nativeBytes, buffered)
		}
	}
	refresh := func() {
		returnFreedMemory(log)
		gate.SetInUse(telemetry.DuckDBMemoryInUse(segments.IsSandboxHandle))
		if goManaged {
			debug.SetMemoryLimit(limitOf(container, max(gate.InUse()+gate.Admitted(), segments.NativeMemory())))
		}
	}
	refresh()
	go func() {
		ticker := time.NewTicker(queryMemoryRefresh)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()
	log.Info("Query memory gate on", "capacity", segments.FormatBytes(int64(float64(container)*fraction)),
		"goMemoryLimit", map[bool]string{true: "follows DuckDB", false: "GOMEMLIMIT"}[goManaged])
}

// brokerGoMemoryLimit is a broker's Go soft memory limit: 90% of its
// container, unless GOMEMLIMIT is set or there is no container limit (0:
// leave Go's default). Recovering a full stream after a restart (5.6 GB of
// pending batches in the lab) reads block after block; Go let the heap grow
// to twice what was live, past a 2 GiB limit, and each restart, rebuilding
// the stream's index again, was OOM-killed: all three brokers crash-looped.
func brokerGoMemoryLimit(containerBytes int64, gomemlimitSet bool) int64 {
	if gomemlimitSet || containerBytes <= 0 {
		return 0
	}
	return containerBytes * 9 / 10
}

// checkBrokerRaftLogs logs the largest stream Raft log before the server
// replays it, and warns when it may not fit the container's memory: the
// replay is queued in memory all at once, and a broker OOM-killed before it
// finishes never compacts the log, so it crash-loops (see broker.RaftLogRisky).
func checkBrokerRaftLogs(log *slog.Logger, storeDir string, containerBytes int64) {
	sizes, err := broker.RaftLogSizes(storeDir)
	if err != nil {
		log.Warn("Could not measure the JetStream Raft logs", "error", err)
		return
	}
	group, largest := broker.LargestStreamRaftLog(sizes)
	if group == "" {
		return
	}
	attrs := []any{"group", group, "size", segments.FormatBytes(largest)}
	if containerBytes > 0 {
		attrs = append(attrs, "containerLimit", segments.FormatBytes(containerBytes))
	}
	if broker.RaftLogRisky(largest, containerBytes) {
		attrs = append(attrs, "recommendedLimit", segments.FormatBytes(broker.RecommendedBrokerMemory(largest)))
		log.Warn("A stream's Raft log is large for this broker's memory: it is replayed into memory on start, "+
			"and a broker OOM-killed before the replay ends crash-loops; if it is, raise the broker memory limit "+
			"(broker.resources.limits.memory) to the recommended limit until it recovers", attrs...)
		return
	}
	log.Info("Largest stream Raft log", attrs...)
}

// reportBrokerRaftLogs keeps obzly_broker_raft_log_bytes up to date: each
// stream's Raft log on this broker, so an alert can fire before a restart
// has to replay a log that doesn't fit.
func reportBrokerRaftLogs(srv *server.Server, storeDir string, log *slog.Logger) {
	telemetry.SetBrokerMemoryLimit(segments.ContainerMemoryLimit())
	ticker := time.NewTicker(brokerRaftLogInterval)
	defer ticker.Stop()
	for {
		sizes, err := broker.RaftLogSizes(storeDir)
		if err != nil {
			log.Warn("Could not measure the JetStream Raft logs", "error", err)
		} else {
			groups := broker.StreamRaftGroups(srv)
			telemetry.BrokerRaftLogBytes.Reset()
			for group, size := range sizes {
				if stream, ok := groups[group]; ok {
					telemetry.BrokerRaftLogBytes.WithLabelValues(stream).Set(float64(size))
				}
			}
		}
		<-ticker.C
	}
}

// followDuckDBWithGoMemoryLimit keeps a querier's Go soft memory limit at
// what its DuckDB executor leaves, refreshed like the api's (which the
// memory gate does), unless GOMEMLIMIT is set. Queriers had none: Go's heap
// (results, fetched column chunks, gRPC buffers) could grow to twice what
// was live beside an executor allowed 60% of the pod.
func followDuckDBWithGoMemoryLimit(log *slog.Logger) {
	container := segments.ContainerMemoryLimit()
	refresh := func() int64 {
		returnFreedMemory(log)
		limit := replicaGoMemoryLimit(container, max(telemetry.DuckDBMemoryInUse(nil), segments.NativeMemory()),
			os.Getenv("GOMEMLIMIT") != "")
		if limit > 0 {
			debug.SetMemoryLimit(limit)
		}
		return limit
	}
	if refresh() <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(queryMemoryRefresh)
		defer ticker.Stop()
		for range ticker.C {
			refresh()
		}
	}()
	log.Info("Go memory limit follows DuckDB", "containerLimit", segments.FormatBytes(container))
}

func returnFreedMemory(log *slog.Logger) {
	if err := segments.ReturnFreedMemory(); err != nil {
		log.Warn("DuckDB could not be told to return freed memory", "error", err)
	}
}

// replicaGoMemoryLimit is goMemoryLimit, or 0 (leave Go's default) when
// GOMEMLIMIT is set or the container has no limit.
func replicaGoMemoryLimit(containerBytes, duckDBBytes int64, gomemlimitSet bool) int64 {
	if gomemlimitSet || containerBytes <= 0 {
		return 0
	}
	return goMemoryLimit(containerBytes, duckDBBytes)
}

// goMemoryLimit is Go's soft memory limit while DuckDB uses duckDBBytes (its
// own count, or segments.NativeMemory when that is more) of a container of
// containerBytes: 90% of the container minus DuckDB's share, and never under a
// quarter of it, where garbage collection would spin.
func goMemoryLimit(containerBytes, duckDBBytes int64) int64 {
	return max(containerBytes/4, containerBytes*9/10-duckDBBytes)
}

// workerGoMemoryLimit is goMemoryLimit for a worker, which besides leaves
// merges and rollups room before they ask for it: they take 1 GB within a
// second or two, faster than the limit is refreshed or Go gives memory back.
// Reading a deep backlog, Go otherwise lets its heap grow to twice the held
// batches, and a 3 GiB worker was OOM-killed when the 5-minute jobs started.
// A decoded batch takes about twice its bytes, so bufferedBytes (the ingest
// buffer budget) keeps room for three times that.
func workerGoMemoryLimit(containerBytes, nativeBytes, bufferedBytes int64) int64 {
	held := max(containerBytes*workerGoMemoryPercent/100, 3*bufferedBytes)
	return min(goMemoryLimit(containerBytes, nativeBytes), max(containerBytes/4, held))
}

// warnLimitOverMachine says once at startup that the container's memory limit
// is more than the machine has, so the sizes logged after it follow the machine.
func warnLimitOverMachine(log *slog.Logger) {
	limit, machine, over := segments.LimitOverMachine()
	if !over {
		return
	}
	log.Warn("The container's memory limit is more than the machine has: this replica sizes itself for the "+
		"machine instead, and can still be evicted when other pods need the memory. Set the memory request "+
		"equal to the limit, or lower the limit", "containerLimit", segments.FormatBytes(limit),
		"machineMemory", segments.FormatBytes(machine), "using", segments.FormatBytes(segments.ContainerMemoryLimit()))
}

// logDuckDBBudget logs once what this replica's DuckDB handles may use if
// all fill their caps at once (plus Go's share). Caps are ceilings and add up
// to more than most containers, so that alone is no warning (Site health
// watches what is used); it is one when the memory gate doesn't hold SQL
// queries back either. Call it after every long-lived handle is open.
func logDuckDBBudget(log *slog.Logger) {
	budget := duckDBBudget(telemetry.DuckDBHandles(), searchMemoryLimit(), segments.ContainerMemoryLimit())
	reportDuckDBBudget(log, budget, config.GetEnv().QueryMemoryFraction)
}

// reportDuckDBBudget: fraction is QUERY_MEMORY_FRACTION.
func reportDuckDBBudget(log *slog.Logger, budget segments.MemoryBudget, fraction float64) {
	attrs := []any{
		"duckdb", segments.FormatBytes(budget.DuckDBBytes), "go", segments.FormatBytes(budget.GoBytes),
		"total", segments.FormatBytes(budget.TotalBytes), "uncappedHandles", budget.Uncapped,
		"handles", budget.Summary(),
	}
	if budget.ContainerBytes > 0 {
		attrs = append(attrs, "containerLimit", segments.FormatBytes(budget.ContainerBytes))
	}
	if budget.Exceeds() && !gateLeavesRoomForGo(fraction) {
		log.Warn("SQL queries can take the memory this replica needs: QUERY_MEMORY_FRACTION is 0 (off) or leaves "+
			"Go under a quarter of the container, and the DuckDB memory caps add up to more than its limit",
			append(attrs, "fraction", fraction)...)
		return
	}
	log.Info("DuckDB memory budget", attrs...)
}

// gateLeavesRoomForGo: the memory gate is on, and what it admits leaves Go the
// least goMemoryLimit gives it.
func gateLeavesRoomForGo(fraction float64) bool {
	return fraction > 0 && fraction <= 0.75
}

// duckDBBudget is the budget of the registered handles plus those opened on
// demand: a logs SQL sandbox (capped at sandboxLimit, the logs querier's
// cap), audits, the schema anchor and the footer reader.
func duckDBBudget(
	handles []telemetry.DuckDBHandleKind, sandboxLimit string, containerBytes int64,
) segments.MemoryBudget {
	items := make([]segments.BudgetItem, 0, len(handles)+4)
	for _, kind := range handles {
		items = append(items, segments.BudgetItem{Kind: kind.Handle, Count: kind.Count, LimitBytes: kind.LimitBytes})
	}
	items = append(items, segments.BudgetItem{
		Kind: "logs_sql_sandbox", Count: 1, LimitBytes: segments.MemoryLimitBytes(sandboxLimit),
	})
	items = append(items, segments.OnDemandBudget()...)
	return segments.NewMemoryBudget(items, containerBytes)
}

// searchMemoryLimit caps a search DuckDB handle (a querier's, and its SQL
// sandboxes'): workerQuerierMemoryShare on a worker, else
// queryHandleMemoryFraction of the container.
func searchMemoryLimit() string {
	if config.GetEnv().ServiceMode == config.ServiceModeWorker {
		return workerSearchMemoryLimit(segments.ContainerMemoryLimit())
	}
	return segments.HandleMemoryLimit(queryHandleMemoryFraction)
}

// workerSearchMemoryLimit is a worker search handle's cap in a container
// of containerBytes.
func workerSearchMemoryLimit(containerBytes int64) string {
	return segments.ContainerShare(containerBytes, workerQuerierMemoryShare, workerQuerierMemoryFloor,
		workerQuerierMemoryCap)
}

// rareSearchOptions store stream apart, with workerRareSearchMemoryLimit on a
// worker.
func rareSearchOptions(stream string, mode config.ServiceMode) []logs_parquetstore.Option {
	opts := []logs_parquetstore.Option{logs_parquetstore.WithStream(stream)}
	if mode == config.ServiceModeWorker {
		opts = append(opts, logs_parquetstore.WithQuerierMemoryLimit(workerRareSearchMemoryLimit))
	}
	return opts
}

// searchThreads caps a search handle's (and its SQL sandboxes') threads:
// workerQuerierThreads on a worker, else the CPUs this process may use
// (GOMAXPROCS follows the pod's CPU limit), less one from three on, as these
// replicas also receive data: SQL on every core of the machine made uploads
// wait. On two CPUs one thread less helped them little and slowed queries.
func searchThreads(mode config.ServiceMode) int {
	if mode == config.ServiceModeWorker {
		return workerQuerierThreads
	}
	cpus := runtime.GOMAXPROCS(0)
	if cpus <= 2 {
		return cpus
	}
	return cpus - 1
}

func testLogsStorageConnection(log *slog.Logger) {
	log.Info("Testing logs storage connection...")

	err := logs_core.GetLogCoreRepository().TestConnection()
	if err != nil {
		log.Error("Failed to connect to logs storage", "error", err)
		os.Exit(1)
	}

	log.Info("Logs storage connection test successful")
}

// setUpSpansStorage builds the spans storage engine and wires it in via
// spans_core.SetRepository. It shares LOGS_DATA_DIR: the writer namespaces by
// stream, so one directory and bucket serve every signal.
func setUpSpansStorage(log *slog.Logger) {
	dataDir := config.GetEnv().LogsDataDir

	var opts []spans_parquetstore.Option
	objectStorageURL := config.GetEnv().ObjectStorageURL
	if objectStorageURL != "" {
		store, err := segments.NewObjectStore(context.Background(), objectStorageURL)
		if err != nil {
			log.Error("Failed to open object storage bucket for spans", "url", objectStorageURL, "error", err)
			os.Exit(1)
		}

		cacheDir := segments.CacheDir(dataDir)
		opts = append(opts, spans_parquetstore.WithObjectStore(store, cacheDir))
	}

	if config.GetEnv().UsesJetStream() {
		opts = append(
			opts,
			spans_parquetstore.WithTail(setUpTail(log, broker.SignalSpans, dataDir, spans_jetstream.NewTail)),
		)
	}

	opts = append(opts,
		spans_parquetstore.WithQuerierMemoryLimit(searchMemoryLimit()),
		spans_parquetstore.WithQuerierThreads(searchThreads(config.GetEnv().ServiceMode)),
	)

	repository, err := spans_parquetstore.New(dataDir, opts...)
	if err != nil {
		log.Error("Failed to set up spans storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, "spans", repository.CleanupStaleTempFiles)

	spans_core.SetRepository(repository)
}

func testSpansStorageConnection(log *slog.Logger) {
	log.Info("Testing spans storage connection...")

	err := spans_core.GetSpanCoreRepository().TestConnection()
	if err != nil {
		log.Error("Failed to connect to spans storage", "error", err)
		os.Exit(1)
	}

	log.Info("Spans storage connection test successful")
}

// setUpMetricsStorage builds the metrics storage engine and wires it in via
// metrics_core.SetRepository, sharing LOGS_DATA_DIR like spans.
func setUpMetricsStorage(log *slog.Logger) {
	dataDir := config.GetEnv().LogsDataDir

	var opts []metrics_parquetstore.Option
	objectStorageURL := config.GetEnv().ObjectStorageURL
	if objectStorageURL != "" {
		store, err := segments.NewObjectStore(context.Background(), objectStorageURL)
		if err != nil {
			log.Error("Failed to open object storage bucket for metrics", "url", objectStorageURL, "error", err)
			os.Exit(1)
		}

		cacheDir := segments.CacheDir(dataDir)
		opts = append(opts, metrics_parquetstore.WithObjectStore(store, cacheDir))
	}

	if config.GetEnv().UsesJetStream() {
		opts = append(
			opts,
			metrics_parquetstore.WithTail(setUpTail(log, broker.SignalMetrics, dataDir, metrics_jetstream.NewTail)),
		)
	}

	opts = append(opts,
		metrics_parquetstore.WithQuerierMemoryLimit(searchMemoryLimit()),
		metrics_parquetstore.WithQuerierThreads(searchThreads(config.GetEnv().ServiceMode)),
	)

	repository, err := metrics_parquetstore.New(dataDir, opts...)
	if err != nil {
		log.Error("Failed to set up metrics storage", "dataDir", dataDir, "error", err)
		os.Exit(1)
	}

	cleanupStaleTempSegments(log, "metrics", repository.CleanupStaleTempFiles)

	metrics_core.SetRepository(repository)
}

// cleanupStaleTempSegments removes "*.parquet.tmp" files a crash left
// mid-flush. Failure only logs: queries are catalog-driven, so a stray temp
// file is inert.
func cleanupStaleTempSegments(log *slog.Logger, stream string, cleanup func() (int, error)) {
	removed, err := cleanup()
	if err != nil {
		log.Warn("Failed to clean up stale temp segment files", "stream", stream, "error", err)
		return
	}
	if removed > 0 {
		log.Info("Cleaned up stale temp segment files from a prior crash", "stream", stream, "count", removed)
	}
}

func testMetricsStorageConnection(log *slog.Logger) {
	log.Info("Testing metrics storage connection...")

	err := metrics_core.GetMetricCoreRepository().TestConnection()
	if err != nil {
		log.Error("Failed to connect to metrics storage", "error", err)
		os.Exit(1)
	}

	log.Info("Metrics storage connection test successful")
}

// setUpCorrelationStorage wires correlation_core.SetRepository to Postgres:
// low volume and needs joins, so not a segment stream.
func setUpCorrelationStorage(log *slog.Logger) {
	log.Info("Setting up correlation storage...")
	correlation_core.SetRepository(correlation_repository.New())
}

func testCorrelationStorageConnection(log *slog.Logger) {
	log.Info("Testing correlation storage connection...")

	err := correlation_core.GetIncidentSessionRepository().TestConnection()
	if err != nil {
		log.Error("Failed to connect to correlation storage", "error", err)
		os.Exit(1)
	}

	log.Info("Correlation storage connection test successful")
}

// runMigrations runs `goose up` behind a Valkey lock so replicas starting
// together serialize; the losers then run it too, a no-op.
func runMigrations(log *slog.Logger) {
	log.Info("Running database migrations...")

	err := leaderlock.RunExclusiveBlocking(
		context.Background(), cache.GetCache(), "db-migrations",
		2*time.Minute, 10*time.Minute, 500*time.Millisecond,
		func(ctx context.Context) error {
			cmd := exec.CommandContext(ctx, "goose", "up")
			cmd.Env = append(
				os.Environ(),
				"GOOSE_DRIVER=postgres",
				"GOOSE_DBSTRING="+config.GetEnv().DatabaseDsn,
			)
			cmd.Dir = config.GetEnv().BackendRootPath

			output, err := cmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("goose up failed: %w (output: %s)", err, string(output))
			}

			log.Info("Database migrations completed successfully", "output", string(output))
			return nil
		},
	)
	if err != nil {
		log.Error("Failed to run migrations", "error", err)
		os.Exit(1)
	}
}

func enableCors(ginApp *gin.Engine) {
	if config.GetEnv().EnvMode == env_utils.EnvModeDevelopment {
		ginApp.Use(cors.New(cors.Config{
			// Echoes the origin rather than "*": the dev UI sends the session cookie
			// (credentials) to this other port.
			AllowOriginFunc: func(string) bool { return true },
			AllowMethods:    []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"},
			AllowHeaders: []string{
				"Origin",
				"Content-Length",
				"Content-Type",
				"Authorization",
				"Accept",
				"Accept-Language",
				"Accept-Encoding",
				"Access-Control-Request-Method",
				"Access-Control-Request-Headers",
				"Access-Control-Allow-Methods",
				"Access-Control-Allow-Headers",
				"Access-Control-Allow-Origin",
				"X-Obzly-Session",
			},
			AllowCredentials: true,
		}))
	}
}

func mountFrontend(ginApp *gin.Engine) {
	env := config.GetEnv()
	ginApp.NoRoute(frontendFallback(frontendDir, env.RuntimeConfigFile, env.ServiceMode.IsControlPlane()))
}

// frontendFallback serves static files and index.html for unknown GET paths,
// and /runtime-config.js from runtimeConfigFile when set. Anything else is a
// JSON 404: answering index.html turns client bugs into "Unexpected token
// '<'" and swallowed OTLP exports on a control plane.
func frontendFallback(staticDir, runtimeConfigFile string, isControlPlane bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Cleaned against "/" so ".." can't climb out of staticDir.
		requestPath := filepath.Clean("/" + c.Request.URL.Path)
		c.Request.URL.Path = requestPath
		isPageRequest := c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead
		if strings.HasPrefix(requestPath, "/v1/") && isControlPlane {
			c.JSON(http.StatusNotFound, gin.H{
				"error": "this is a control plane: send telemetry to a Site's URL, not the control plane's",
			})
			return
		}
		if !isPageRequest || strings.HasPrefix(requestPath, "/api/") || strings.HasPrefix(requestPath, "/sites/") ||
			strings.HasPrefix(requestPath, "/v1/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}

		answer := resolveFrontendFile(staticDir, runtimeConfigFile, requestPath)
		if answer.file == "" {
			c.Header("Cache-Control", answer.cacheControl)
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		serveFrontendFile(c, answer)
	}
}

// cacheControlFor picks Cache-Control by filename: Vite's hashed assets cache
// forever; index.html and runtime-config.js (rewritten at each start) always
// revalidate; everything else gets a short cache.
func cacheControlFor(urlPath string) string {
	switch {
	case strings.HasSuffix(urlPath, "/index.html"), strings.HasSuffix(urlPath, "/runtime-config.js"):
		return "no-cache"
	case strings.Contains(urlPath, "/assets/"):
		return "public, max-age=31536000, immutable"
	default:
		return "public, max-age=3600"
	}
}

// incidentImpact is the Incidents page's impact query for incident
// notifications' top impacted services.
func incidentImpact(projectID, sessionID uuid.UUID) ([]alerting.ImpactedService, error) {
	impact, err := correlation_api.ComputeSessionImpact(projectID, sessionID)
	if err != nil {
		return nil, err
	}
	services := make([]alerting.ImpactedService, 0, len(impact.Services))
	for _, service := range impact.Services {
		services = append(services, alerting.ImpactedService{
			Name:       service.ServiceName,
			ErrorLogs:  service.ErrorLogs,
			ErrorSpans: service.ErrorSpans,
			Total:      service.Total,
		})
	}
	return services, nil
}
