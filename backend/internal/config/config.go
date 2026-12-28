package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	env_utils "obzly/internal/util/env"
	"obzly/internal/util/logger"
	"obzly/internal/util/tlsutil"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ilyakaznacheev/cleanenv"
	"github.com/joho/godotenv"
)

// SiteIDPattern is a DNS-label-like slug, enforced on SITE_ID and on every id a control
// plane registers or proxies to, so it can appear in a URL path and an `aud` claim
// unescaped.
var SiteIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

var log = logger.GetLogger()

const (
	AppModeWeb        = "web"
	AppModeBackground = "background"
)

// ServiceMode selects which subsystems this process runs (ARCHITECTURE.md "High
// availability"). Every mode is the same binary/image.
type ServiceMode string

const (
	// ServiceModeAll runs everything in one process; the default.
	ServiceModeAll ServiceMode = "all"
	// ServiceModeAPI serves HTTP/gRPC (REST, OTLP, the UI) but runs no background
	// cleanup workers; the tier that scales horizontally.
	ServiceModeAPI ServiceMode = "api"
	// ServiceModeWorker runs only the background workers (one replica, or more with
	// leaderlock failover).
	ServiceModeWorker ServiceMode = "worker"
	// ServiceModeControlPlane runs the multi-site control plane (ARCHITECTURE.md
	// "Multi-site: control plane and Sites"): central identity, the Site registry and
	// grants, the assertion signer/JWKS and the Site proxy. It holds no signal data, and
	// requires PUBLIC_URL.
	ServiceModeControlPlane ServiceMode = "control-plane"
	// ServiceModeBroker runs only the embedded NATS JetStream server, the durable ingest
	// buffer shared by api and worker replicas. No HTTP API, storage, Postgres or Valkey.
	ServiceModeBroker ServiceMode = "broker"
	// ServiceModeQuerier runs a distributed query executor: it takes query fragments over
	// NATS, reads segments from object storage into its cache and returns results over
	// internal gRPC. No HTTP API, Postgres or Valkey.
	ServiceModeQuerier ServiceMode = "querier"
)

// Ingest buffers (INGEST_BUFFER): where accepted batches wait before a
// segment writer takes them.
const (
	IngestBufferValkey    = "valkey"
	IngestBufferJetStream = "jetstream"
)

// Ingest shard placement (INGEST_SHARD_BALANCE): by load across signals
// (docs/INGEST_SHARD_BALANCING.md) or, as before, an even count per signal.
const (
	IngestShardBalanceLoad  = "load"
	IngestShardBalanceCount = "count"
)

// Ingest batch compression (INGEST_COMPRESSION).
const (
	IngestCompressionAuto = "auto"
	IngestCompressionOff  = "off"
)

// Ingest lanes (INGEST_LANES): a busy project's batches spread over several
// shards (docs/INGEST_LANES.md), or every project on one.
const (
	IngestLanesAuto       = "auto"
	IngestLanesOff        = "off"
	DefaultIngestMaxLanes = 8
)

// Default per-project ingest rates: far above what a busy cluster sends, so
// they only stop a runaway or abusive sender.
const (
	DefaultIngestMetricSamplesPerSecond = 200_000
	DefaultIngestSpansPerSecond         = 50_000
)

// ServesHTTP reports whether this mode starts the Gin server. Whether it also owns
// ingest and storage is RunsSignalStorage (false on a control plane).
func (m ServiceMode) ServesHTTP() bool {
	return m == ServiceModeAll || m == ServiceModeAPI || m == ServiceModeControlPlane
}

// RunsBackgroundWorkers reports whether this mode starts the logs/spans/metrics cleanup
// workers (quota, retention, compaction, reconciliation).
func (m ServiceMode) RunsBackgroundWorkers() bool {
	return m == ServiceModeAll || m == ServiceModeWorker
}

// RunsSignalStorage reports whether this mode owns the signal storage engine (storage
// setup, cache eviction, OTLP gRPC receiver, ingest pipeline, shutdown flush). False only
// for a control plane, which proxies queries and never touches segment data.
func (m ServiceMode) RunsSignalStorage() bool {
	return m != ServiceModeControlPlane && m != ServiceModeBroker && m != ServiceModeQuerier
}

// IsControlPlane reports whether this is the control-plane mode, with its own route
// surface.
func (m ServiceMode) IsControlPlane() bool {
	return m == ServiceModeControlPlane
}

// IsBroker: the process runs only the NATS server.
func (m ServiceMode) IsBroker() bool {
	return m == ServiceModeBroker
}

// IsQuerier: the process runs only a query executor.
func (m ServiceMode) IsQuerier() bool {
	return m == ServiceModeQuerier
}

// UsesPostgres: a broker never opens the database, so its pods don't get
// DATABASE_DSN. A querier lists recent segments there to warm its cache.
func (m ServiceMode) UsesPostgres() bool {
	return m != ServiceModeBroker
}

type EnvVariables struct {
	// DatabaseDsn: every mode but the broker (ServiceMode.UsesPostgres).
	DatabaseDsn string `env:"DATABASE_DSN"`
	// This process's Postgres pool; each tier sets its own (0: the default).
	// Postgres needs max_connections above the sum over every pod.
	DatabaseMaxOpenConns int `env:"DATABASE_MAX_OPEN_CONNS"`
	// DatabaseMaxIdleConns: 0 keeps up to DatabaseMaxOpenConns idle.
	DatabaseMaxIdleConns           int `env:"DATABASE_MAX_IDLE_CONNS"`
	DatabaseConnMaxLifetimeSeconds int `env:"DATABASE_CONN_MAX_LIFETIME_SECONDS"`
	DatabaseConnMaxIdleSeconds     int `env:"DATABASE_CONN_MAX_IDLE_SECONDS"`
	// DatabaseStatementTimeoutSecondsRaw is DATABASE_STATEMENT_TIMEOUT_SECONDS:
	// a statement running longer is cancelled. Unset means
	// DefaultDatabaseStatementTimeoutSeconds, "0" none. Migrations (goose)
	// connect without it. Read it through DatabaseStatementTimeout.
	DatabaseStatementTimeoutSecondsRaw string `env:"DATABASE_STATEMENT_TIMEOUT_SECONDS"`
	DatabaseStatementTimeout           time.Duration

	EnvMode         env_utils.EnvMode `env:"ENV_MODE"          required:"true"`
	BackendRootPath string            `env:"BACKEND_ROOT_PATH" required:"true"`
	// HTTPPort is the main Gin server's port (routes, frontend, OTLP/HTTP); defaults to
	// DefaultHTTPPort.
	HTTPPort string `env:"HTTP_PORT"`
	// RuntimeConfigFile is where the image's start script writes
	// runtime-config.js, served at /runtime-config.js; unset, the copy in the
	// UI build. A read-only root filesystem points it at a writable volume.
	RuntimeConfigFile string `env:"RUNTIME_CONFIG_FILE"`
	// cache
	ValkeyHost     string `env:"VALKEY_HOST"     required:"true"`
	ValkeyPort     string `env:"VALKEY_PORT"     required:"true"`
	ValkeyUsername string `env:"VALKEY_USERNAME" required:"false"`
	ValkeyPassword string `env:"VALKEY_PASSWORD" required:"false"`
	ValkeyIsSsl    bool   `env:"VALKEY_IS_SSL"   required:"true"`
	// logs storage engine (ARCHITECTURE.md); LogsDataDir has a default.
	LogsDataDir string `env:"LOGS_DATA_DIR"`
	// ObjectStorageURL is a gocloud.dev/blob bucket URL ("s3://bucket", "gs://bucket",
	// "azblob://container?storage_account=account", "file:///data/cold"). Empty means local disk only, no cold
	// tier. For MinIO or another S3-compatible endpoint, use s3:// with query params, e.g.
	//   s3://obzly-segments?endpoint=http://minio:9000&region=us-east-1&use_path_style=true&disable_https=true&hostname_immutable=true
	// Credentials come from each cloud's SDK (docs/configuration.md).
	ObjectStorageURL string `env:"OBJECT_STORAGE_URL"`
	// ColdCacheMaxSizeMB caps the local cache of cold-tier segments downloaded from
	// object storage (enforced by segments.EvictColdCache); has a default.
	ColdCacheMaxSizeMB int64 `env:"COLD_CACHE_MAX_SIZE_MB"`
	// LogContextDefaultFields (LOG_CONTEXT_DEFAULT_FIELDS): comma-separated
	// fields added to a log context's default source scope
	// (logs_core.ContextScopeFields), e.g. "service_name,deployment".
	LogContextDefaultFields string `env:"LOG_CONTEXT_DEFAULT_FIELDS"`
	// OtlpGrpcPort is the OTLP gRPC receiver's port (default 4317). gRPC needs its own
	// listener; OTLP/HTTP shares the main server at /v1/logs etc.
	OtlpGrpcPort string `env:"OTLP_GRPC_PORT"`
	// OtlpGrpcTLSCertFile / OtlpGrpcTLSKeyFile: PEM files the OTLP gRPC
	// receiver serves TLS with (re-read when they change). Unset means
	// plaintext, fine only behind something that terminates TLS: port 4317
	// is often exposed directly and API keys travel in its metadata.
	OtlpGrpcTLSCertFile string `env:"OTLP_GRPC_TLS_CERT_FILE"`
	OtlpGrpcTLSKeyFile  string `env:"OTLP_GRPC_TLS_KEY_FILE"`
	// MetricsAddr is the internal listener for Prometheus /metrics (host:port,
	// default ":9464"; "off" disables it). Separate from HTTP_PORT so it can
	// be closed to everything but the scraper; the control plane never
	// proxies it.
	MetricsAddr string `env:"METRICS_ADDR"`

	// --- NATS JetStream ingest buffer. Off unless INGEST_BUFFER=jetstream, except
	// for SERVICE_MODE=broker. ---

	// IngestBuffer: IngestBufferValkey (default) or IngestBufferJetStream. "valkey"
	// keeps its name for existing configs but now means no buffer: receivers write to
	// their own segment writer.
	IngestBuffer string `env:"INGEST_BUFFER"`
	// IngestShardBalance: IngestShardBalanceLoad (default) or IngestShardBalanceCount.
	IngestShardBalance string `env:"INGEST_SHARD_BALANCE"`
	// IngestLanes: IngestLanesAuto (default) or IngestLanesOff. The lane
	// controller runs in the load balancer, so lanes need INGEST_SHARD_BALANCE=load.
	IngestLanes string `env:"INGEST_LANES"`
	// IngestMaxLanes caps a project's lanes per signal (1 to 64, default 8).
	IngestMaxLanes int `env:"INGEST_MAX_LANES"`
	// IngestCompression: IngestCompressionAuto (default) publishes batches
	// zstd-compressed once every worker has been able to read them for 10
	// minutes; IngestCompressionOff never does. Reading them always works.
	IngestCompression string `env:"INGEST_COMPRESSION"`
	// NatsFollowZone: api and worker replicas move back to the broker the
	// Service at NATS_URL prefers. For a Service with trafficDistribution.
	NatsFollowZone bool `env:"NATS_FOLLOW_ZONE"`
	// Per-project rate limits on metric samples and spans per second
	// (bursts 5x); negative turns one off. Logs use each project's own limit.
	IngestMetricSamplesPerSecond int `env:"INGEST_METRIC_SAMPLES_PER_SECOND"`
	IngestSpansPerSecond         int `env:"INGEST_SPANS_PER_SECOND"`
	// NatsURL: the broker cluster's client URL(s), comma-separated, for api
	// and worker replicas. Unset in SERVICE_MODE=all, which runs the server
	// in-process instead.
	NatsURL string `env:"NATS_URL"`
	// NatsToken authenticates clients to the broker and brokers to each
	// other. Required wherever NATS listens on the network.
	NatsToken string `env:"NATS_TOKEN"`
	// NatsServerName must be unique per broker; defaults to the hostname
	// (the pod name in a StatefulSet).
	NatsServerName string `env:"NATS_SERVER_NAME"`
	// NatsClusterName and NatsRoutes (comma-separated nats-route://host:port
	// of every broker, itself included) form the broker cluster.
	NatsClusterName string `env:"NATS_CLUSTER_NAME"`
	NatsRoutes      string `env:"NATS_ROUTES"`
	// Broker listeners: clients (4222), peers (6222), monitoring and the
	// health probes (8222).
	NatsPort        int `env:"NATS_PORT"`
	NatsClusterPort int `env:"NATS_CLUSTER_PORT"`
	NatsMonitorPort int `env:"NATS_MONITOR_PORT"`
	// Broker TLS, off while unset. A broker serves NatsTLSCertFile on the
	// client and cluster ports and verifies peers (and, with
	// NatsTLSVerifyClients, clients) against NatsTLSCAFile; clients verify
	// the brokers against it and present the client pair when set.
	NatsTLSCertFile       string `env:"NATS_TLS_CERT_FILE"`
	NatsTLSKeyFile        string `env:"NATS_TLS_KEY_FILE"`
	NatsTLSCAFile         string `env:"NATS_TLS_CA_FILE"`
	NatsTLSVerifyClients  bool   `env:"NATS_TLS_VERIFY_CLIENTS"`
	NatsTLSClientCertFile string `env:"NATS_TLS_CLIENT_CERT_FILE"`
	NatsTLSClientKeyFile  string `env:"NATS_TLS_CLIENT_KEY_FILE"`
	// JetStreamDir holds the broker's file store; defaults under LOGS_DATA_DIR.
	JetStreamDir string `env:"JETSTREAM_DIR"`
	// JetStreamReplicas: ingest stream replicas - 3 on a broker cluster, 1
	// in-process (the defaults).
	JetStreamReplicas int `env:"JETSTREAM_REPLICAS"`
	// IngestStreamMaxBytes caps each signal's ingest stream (the worker lag
	// budget); a full stream rejects new batches.
	IngestStreamMaxBytes int64 `env:"INGEST_STREAM_MAX_BYTES"`
	// A worker writes a project's L0 segment once this many bytes of batches
	// are buffered, or once the oldest is INGEST_L0_MAX_AGE old - rows are
	// queryable only after that, so max-age is the low-volume freshness.
	IngestL0TargetBytes int64         `env:"INGEST_L0_TARGET_BYTES"`
	IngestL0MaxAge      time.Duration `env:"INGEST_L0_MAX_AGE"`
	// IngestBufferMaxBytes caps the batches one worker holds unflushed, over
	// every project and signal; past it the largest project's buffer is
	// written first. 0: an eighth of the container's memory limit (at least
	// 128 MB, 1 GB without a limit); negative: no cap.
	IngestBufferMaxBytes int64 `env:"INGEST_BUFFER_MAX_BYTES"`
	// IngestMaxAckPending caps each shard consumer's unacked batches; a
	// worker writes a shard's largest buffer once half are held. -1: no cap
	// (before 1.3.5).
	IngestMaxAckPending int `env:"INGEST_MAX_ACK_PENDING"`
	// IngestConsumerReplicas: replicas of each shard consumer's state; 0
	// (default) follows JETSTREAM_REPLICAS, the only count NATS takes.
	IngestConsumerReplicas int `env:"INGEST_CONSUMER_REPLICAS"`
	// IngestCompactJSONMessages (default true) stores a JSON message as sent
	// instead of re-indented; the UI indents it to show it, and its pattern
	// hash is taken from the indented form, so patterns don't change.
	IngestCompactJSONMessages OnUnlessFalse `env:"INGEST_COMPACT_JSON_MESSAGES"`

	// --- Distributed query. api replicas send query fragments to SERVICE_MODE=querier
	// replicas when QUERIER_TOKEN is set and any are running; otherwise they run queries
	// themselves. ---

	// QuerierToken authenticates coordinators to executors' result
	// listeners; the same value on api and querier replicas.
	QuerierToken string `env:"QUERIER_TOKEN"`
	// QuerierGRPCAddr: an executor's internal result listener. Never expose
	// it outside the Site.
	QuerierGRPCAddr string `env:"QUERIER_GRPC_ADDR"`
	// QuerierAdvertiseAddr: how api replicas reach that listener; defaults
	// to the hostname and the listener's port (set it to the pod IP and
	// port on Kubernetes).
	QuerierAdvertiseAddr string `env:"QUERIER_ADVERTISE_ADDR"`
	// QueryResultsTLS*: TLS on the executors' result listener, which
	// carries QUERIER_TOKEN. Executors serve with the cert/key; coordinators
	// dial TLS when any of these is set, trusting the CA file (or the system
	// roots). Executors advertise pod IPs, so either the cert has IP SANs or
	// SERVER_NAME names a DNS SAN it does have.
	QueryResultsTLSCertFile   string `env:"QUERY_RESULTS_TLS_CERT_FILE"`
	QueryResultsTLSKeyFile    string `env:"QUERY_RESULTS_TLS_KEY_FILE"`
	QueryResultsTLSCAFile     string `env:"QUERY_RESULTS_TLS_CA_FILE"`
	QueryResultsTLSServerName string `env:"QUERY_RESULTS_TLS_SERVER_NAME"`
	// QuerierConcurrency: fragments an executor runs at once; more wait
	// (0: the pod's CPU limit, see applyQuerierDefaults).
	QuerierConcurrency int `env:"QUERIER_CONCURRENCY"`
	// QuerierThreads: the executor DuckDB's threads, shared by every fragment
	// it runs (0: the pod's CPU limit).
	QuerierThreads int `env:"QUERIER_THREADS"`
	// QuerierSpillMaxSize caps the executor's DuckDB spill files (DuckDB
	// size syntax, "8GB"), which share the querier volume with the cold
	// cache; a search that would spill past it fails instead of filling the
	// disk.
	QuerierSpillMaxSize string `env:"QUERIER_SPILL_MAX_SIZE"`
	// CompactionThreads: DuckDB threads of the process's compaction handle,
	// which merges one sorted segment at a time (0: the pod's CPU limit, at
	// most 4).
	CompactionThreads int `env:"COMPACTION_THREADS"`
	// SpillDiskBudget caps what one process's DuckDB handles spill together
	// (DuckDB size syntax; empty: segments.DefaultSpillBudget).
	SpillDiskBudget string `env:"SPILL_DISK_BUDGET"`
	// ScratchDiskLimit is the size of the data volume when the process can't
	// see it (a pod's emptyDir sizeLimit, "20Gi"): spill files, the cold cache
	// and query results are kept under it together. Empty: no such limit.
	ScratchDiskLimit string `env:"SCRATCH_DISK_LIMIT"`
	// QuerierWarmHoursRaw is QUERIER_WARM_HOURS as given: on start an executor caches its
	// share of this many recent hours of segments, so the first wide search after a
	// restart doesn't read them all from object storage. Unset means
	// DefaultQuerierWarmHours; "0" off. Read it through QuerierWarmHours.
	QuerierWarmHoursRaw string `env:"QUERIER_WARM_HOURS"`
	QuerierWarmHours    int
	// MetricsPartials1mDaysRaw is METRICS_PARTIALS_1M_DAYS as given: how many
	// days of 1-minute metric partials are built and kept (they hold about
	// half the samples' rows; longer ranges step coarser and read the
	// 5-minute ones). Unset means DefaultMetricsPartials1mDays; "0" builds
	// none. Read it through MetricsPartials1mDays.
	MetricsPartials1mDaysRaw string `env:"METRICS_PARTIALS_1M_DAYS"`
	MetricsPartials1mDays    int
	// QuerierWarmWaitSecondsRaw is QUERIER_WARM_WAIT_SECONDS: how long an executor
	// joining running ones warms its share before it takes fragments (and its
	// readiness probe passes, which holds a rolling update). Read it through
	// QuerierWarmWait.
	QuerierWarmWaitSecondsRaw string `env:"QUERIER_WARM_WAIT_SECONDS"`
	QuerierWarmWait           time.Duration
	// Partition result cache for aggregations (logs histogram, dashboard series):
	// finished partitions are kept in Valkey for QUERY_CACHE_TTL_HOURS ("0" off);
	// partitions ending within QUERY_CACHE_DELAY_SECONDS of now are always read fresh,
	// as rows still arrive. Read through QueryCacheTTL/Delay.
	QueryCacheTTLHoursRaw     string `env:"QUERY_CACHE_TTL_HOURS"`
	QueryCacheDelaySecondsRaw string `env:"QUERY_CACHE_DELAY_SECONDS"`
	// QueryPartialDownloads (QUERY_PARTIAL_DOWNLOADS, default true): read a
	// large cold segment's needed columns from object storage instead of
	// downloading it whole (segments/partial.go).
	QueryPartialDownloads OnUnlessFalse `env:"QUERY_PARTIAL_DOWNLOADS"`
	QueryCacheTTL         time.Duration
	QueryCacheDelay       time.Duration
	// QuerySQLStreaming (QUERY_SQL_STREAMING, default true): SQL mode reads the
	// window's files through a view instead of copying them into a table first.
	QuerySQLStreaming OnUnlessFalse `env:"QUERY_SQL_STREAMING"`
	// QuerySQLDistributed (QUERY_SQL_DISTRIBUTED, default true): a SQL-mode
	// statement the planner proves decomposable (count/sum/min/max/avg grouped
	// by plain expressions over "logs") runs as fragments on the queriers and
	// merges, instead of scanning the window in the API pod.
	QuerySQLDistributed OnUnlessFalse `env:"QUERY_SQL_DISTRIBUTED"`
	// QueryResultCache (QUERY_RESULT_CACHE, default true): dashboard SQL, span
	// and metric panels, Prometheus API range queries and instant PromQL
	// queries asking for an aligned end (Synthetics' uptime and p95) share
	// results in Valkey for one step of their window (at most 5 minutes),
	// computed once across replicas.
	QueryResultCache OnUnlessFalse `env:"QUERY_RESULT_CACHE"`
	// Query admission and fan-out. 0 means the default.
	// QueryProjectConcurrency: log queries one project runs at once, over all
	// users and replicas (each user also has 3). QuerySQLProjectConcurrency:
	// SQL-mode statements and SQL panels one project runs at once.
	// QueryFragmentMaxMB: the most planned (compressed) segment data one
	// query fragment reads; a querier's share past it is split into more
	// fragments, in time order.
	QueryProjectConcurrency    int `env:"QUERY_PROJECT_CONCURRENCY"`
	QuerySQLProjectConcurrency int `env:"QUERY_SQL_PROJECT_CONCURRENCY"`
	QueryFragmentMaxMB         int `env:"QUERY_FRAGMENT_MAX_MB"`
	// QueryMaxScanGBRaw is QUERY_MAX_SCAN_GB as given: the most compressed data, in GiB,
	// one user query may plan to read; over it the query is refused before reading (a
	// count is skipped). Background work is never limited. Unset means
	// DefaultQueryMaxScanGB; "0" off. Read it through QueryMaxScanBytes.
	QueryMaxScanGBRaw string `env:"QUERY_MAX_SCAN_GB"`
	QueryMaxScanBytes int64
	// QueryMemoryFractionRaw is QUERY_MEMORY_FRACTION as given: the share (0 to 1) of
	// the container's memory limit that DuckDB query work may use at once. Unset
	// means DefaultQueryMemoryFraction; "0" turns the memory gate off. Read it
	// through QueryMemoryFraction.
	QueryMemoryFractionRaw string `env:"QUERY_MEMORY_FRACTION"`
	QueryMemoryFraction    float64
	// Alerting. AlertEgressAllowlist: CIDRs alert webhooks may reach although not public
	// (in-network receivers); AlertEgressDenylist: CIDRs they may never reach (e.g. the
	// cluster's service range, which the binary can't discover). AlertEvalShards: rule
	// evaluation is split this many ways, each under its own leader lock (default 1).
	// SMTP is set in Obzly settings; old ALERT_SMTP_* vars are imported once.
	AlertEgressAllowlist string `env:"ALERT_EGRESS_ALLOWLIST"`
	AlertEgressDenylist  string `env:"ALERT_EGRESS_DENYLIST"`
	AlertEvalShards      int    `env:"ALERT_EVAL_SHARDS"`
	// Infrastructure inventory: assets not seen for InventoryRetentionDays
	// (default 30) are dropped; terminated pods after 7 days.
	InventoryRetentionDays int `env:"INVENTORY_RETENTION_DAYS"`
	// InventoryMaxAssetsPerProject caps one project's inventory (default
	// 50000); past it the least recently seen assets are dropped.
	InventoryMaxAssetsPerProject int `env:"INVENTORY_MAX_ASSETS_PER_PROJECT"`
	// WebAnalyticsGeoIPDB: the country MMDB Web analytics looks visitor IPs
	// up in (default the DB-IP Lite file bundled in the image). A missing
	// file only turns the Countries panel off.
	WebAnalyticsGeoIPDB string `env:"WEB_ANALYTICS_GEOIP_DB"`
	// AIUsageRollups (AI_USAGE_ROLLUPS, default true): the AI usage and LLM
	// overviews read closed hours from hourly rollups a worker builds, and
	// only the rest of their range raw. "false" reads every range raw.
	AIUsageRollups OnUnlessFalse `env:"AI_USAGE_ROLLUPS"`
	// APIMaxBodyMB caps request bodies on /api/v1 routes that set no limit
	// of their own (default 5); ingest routes keep their own limits.
	APIMaxBodyMB int `env:"API_MAX_BODY_MB"`
	// The integrity audit: a sample of uploaded segments checked against object storage
	// every IntegrityAuditHours (default 168; negative turns it off),
	// IntegrityAuditPercent of them (default 1) up to IntegrityAuditMaxSamples (default 500).
	IntegrityAuditHours      int     `env:"INTEGRITY_AUDIT_HOURS"`
	IntegrityAuditPercent    float64 `env:"INTEGRITY_AUDIT_PERCENT"`
	IntegrityAuditMaxSamples int     `env:"INTEGRITY_AUDIT_MAX_SAMPLES"`
	// ShutdownDrainSeconds is how long an HTTP-serving replica keeps serving after
	// SIGTERM, with /system/ready failing, so the load balancer can deregister it. 0
	// (default) suits a single container; behind a load balancer set it above the
	// readiness probe period, and terminationGracePeriodSeconds above it plus shutdown.
	ShutdownDrainSeconds int `env:"SHUTDOWN_DRAIN_SECONDS"`
	// ShutdownRequestGraceSeconds is how long in-flight requests may finish
	// after the drain (0: DefaultShutdownRequestGraceSeconds). A Logs query
	// runs up to 170 s; a replica stopped by a rollout or a scale-down cut
	// them off after 10 s (502 through the control plane). Buffered rows are
	// flushed first; set terminationGracePeriodSeconds above drain + this.
	ShutdownRequestGraceSeconds int `env:"SHUTDOWN_REQUEST_GRACE_SECONDS"`
	// SearchCountTimeoutSeconds bounds a search's total count (0: default 30).
	// A count past it is skipped and the page returned without a total, instead
	// of the whole search timing out.
	SearchCountTimeoutSeconds int `env:"SEARCH_COUNT_TIMEOUT_SECONDS"`
	// Prometheus-compatible read API (metrics_promapi): how long one call
	// may run, and how many run at once per reader (over all api replicas)
	// and per replica. 0 means the default.
	PrometheusAPITimeoutSeconds     int `env:"PROMETHEUS_API_TIMEOUT_SECONDS"`
	PrometheusAPIConcurrency        int `env:"PROMETHEUS_API_CONCURRENCY"`
	PrometheusAPIReplicaConcurrency int `env:"PROMETHEUS_API_REPLICA_CONCURRENCY"`
	// Query jobs (docs/MCP_ASYNC_QUERIES.md): long-running searches and SQL
	// queries started through MCP. 0 means the default.
	QueryJobTimeoutSeconds   int `env:"QUERY_JOB_TIMEOUT_SECONDS"`
	QueryJobsPerUser         int `env:"QUERY_JOBS_PER_USER"`
	QueryJobConcurrency      int `env:"QUERY_JOB_CONCURRENCY"`
	QueryJobResultTTLMinutes int `env:"QUERY_JOB_RESULT_TTL_MINUTES"`
	// Disk budgets for kept job rows: one job, one user's kept results (all
	// replicas), and every kept result on one replica's data volume.
	QueryJobResultMaxMB      int `env:"QUERY_JOB_RESULT_MAX_MB"`
	QueryJobResultsPerUserMB int `env:"QUERY_JOB_RESULTS_PER_USER_MB"`
	QueryJobResultsTotalMB   int `env:"QUERY_JOB_RESULTS_TOTAL_MB"`
	// QueryJobOrphanSeconds stops a query job nobody read this long after its start.
	QueryJobOrphanSeconds int `env:"QUERY_JOB_ORPHAN_SECONDS"`
	// McpActivityRetentionDays: MCP activity entries (one per tool call) older
	// than this are deleted from the audit log; other entries are kept.
	McpActivityRetentionDays int `env:"MCP_ACTIVITY_RETENTION_DAYS"`
	// SyntheticsScreenshotRetentionDays: browser monitors' screenshots
	// older than this are deleted.
	SyntheticsScreenshotRetentionDays int `env:"SYNTHETICS_SCREENSHOT_RETENTION_DAYS"`
	// Retention of Postgres records, in days (docs/configuration.md
	// "Retention"): unset means the default, "0" keeps them forever. Each
	// *Raw is the setting as given; read the parsed field beside it.
	// AuditLogRetentionDays: audit entries other than MCP activity.
	AuditLogRetentionDaysRaw string `env:"AUDIT_LOG_RETENTION_DAYS"`
	AuditLogRetentionDays    int
	// IncidentSessionRetentionDays: correlated incident sessions and their signals.
	IncidentSessionRetentionDaysRaw string `env:"INCIDENT_SESSION_RETENTION_DAYS"`
	IncidentSessionRetentionDays    int
	// CloudCostRetentionDays: daily cloud cost rows.
	CloudCostRetentionDaysRaw string `env:"CLOUD_COST_RETENTION_DAYS"`
	CloudCostRetentionDays    int
	// CostAnomalyRetentionDays: cost anomalies, by the day they flag.
	CostAnomalyRetentionDaysRaw string `env:"COST_ANOMALY_RETENTION_DAYS"`
	CostAnomalyRetentionDays    int
	// PostureResolvedRetentionDays: posture findings resolved this long ago,
	// with their history.
	PostureResolvedRetentionDaysRaw string `env:"POSTURE_RESOLVED_RETENTION_DAYS"`
	PostureResolvedRetentionDays    int
	// PostureScoreRetentionDays: daily posture scores (Trends).
	PostureScoreRetentionDaysRaw string `env:"POSTURE_SCORE_RETENTION_DAYS"`
	PostureScoreRetentionDays    int
	// SelfTracingSampleRateRaw is SELF_TRACING_SAMPLE_RATE as given: the fraction (0 to
	// 1) of this replica's requests and background passes traced into the system
	// project. Unset means DefaultSelfTracingSampleRate; "0" off. Read it through
	// SelfTracingSampleRate.
	SelfTracingSampleRateRaw string `env:"SELF_TRACING_SAMPLE_RATE"`
	SelfTracingSampleRate    float64
	// oauth
	GitHubClientID     string `env:"GITHUB_CLIENT_ID"`
	GitHubClientSecret string `env:"GITHUB_CLIENT_SECRET"`
	GoogleClientID     string `env:"GOOGLE_CLIENT_ID"`
	GoogleClientSecret string `env:"GOOGLE_CLIENT_SECRET"`
	// RootAdminEmail (ADMIN_EMAIL), if set, is the bootstrap super-admin's email, and the
	// account is renamed to it on startup if it differs. Callers must use
	// EffectiveRootAdminEmail, never this field.
	RootAdminEmail string `env:"ADMIN_EMAIL"`
	// ServiceMode defaults to ServiceModeAll when unset.
	ServiceMode ServiceMode `env:"SERVICE_MODE"`
	// TrustedProxies: comma-separated CIDRs/IPs of reverse proxies in front of this
	// server, passed to Gin's SetTrustedProxies. Only then are X-Forwarded-For/X-Real-IP
	// trusted for ClientIP() (IP allow-listing, stored client_ip). Unset, the TCP peer is
	// used: trusting those headers from anyone lets callers spoof their IP.
	TrustedProxies string `env:"TRUSTED_PROXIES"`
	// RumPublicHosts: comma-separated host names published to website visitors. On them
	// only the RUM script, its data paths and the health check are served, never sign-in,
	// the API or the UI (publichosts.Middleware). Empty turns the split off.
	RumPublicHosts string `env:"RUM_PUBLIC_HOSTS"`

	// --- Multi-site (ARCHITECTURE.md "Multi-site: control plane and Sites"). All
	// optional; unset, a deployment is a standalone install. ---

	// PublicURL is the browser-facing origin (scheme + host[:port], no path), e.g.
	// "https://obzly.example.com", used for OAuth metadata and MCP tokens. On a control
	// plane it is required and is the `iss` of every assertion, which must match each
	// Site's CONTROL_PLANE_ISSUER exactly.
	PublicURL string `env:"PUBLIC_URL"`
	// SiteAllowInsecureURLs lets a control plane register Sites with an http:// api_url.
	// For local compose setups only; never on an internet-reachable control plane.
	SiteAllowInsecureURLs bool `env:"SITE_ALLOW_INSECURE_URLS"`
	// ControlPlaneEgressAllowlist (control plane): comma-separated CIDRs the control
	// plane may connect to for Sites. Empty = anything allowed by the SSRF floor; set it
	// to the Sites' ranges for defense in depth against a mis-registered api_url.
	ControlPlaneEgressAllowlist string `env:"CONTROL_PLANE_EGRESS_ALLOWLIST"`
	// IngestRelayMaxMB (control plane, default 8) caps an OTLP body sent through the
	// /ingest/{siteId}/v1/... relay; IngestRelayRequestsPerSecond (default 200) is what
	// one sender address may send through it, twice that in a burst.
	IngestRelayMaxMB             int `env:"INGEST_RELAY_MAX_MB"`
	IngestRelayRequestsPerSecond int `env:"INGEST_RELAY_REQUESTS_PER_SECOND"`

	// SiteID (Site) is the slug this backend is registered under, and the `aud` every
	// assertion for it carries, so assertions for other Sites are rejected. Required
	// with ControlPlaneIssuer.
	SiteID string `env:"SITE_ID"`
	// SiteName (Site) is a label shown by GET /api/v1/site/info. Defaults to SiteID.
	SiteName string `env:"SITE_NAME"`
	// ControlPlaneIssuer (Site) enables token exchange: the exact `iss` assertions must
	// carry (the control plane's PUBLIC_URL). Unset, the exchange endpoint answers 404.
	ControlPlaneIssuer string `env:"CONTROL_PLANE_ISSUER"`
	// ControlPlaneJWKSURL (Site) is where the control plane's signing keys are fetched;
	// defaults to "<CONTROL_PLANE_ISSUER>/.well-known/jwks.json". Override it to use an
	// internal address; `iss` is still compared against ControlPlaneIssuer.
	ControlPlaneJWKSURL string `env:"CONTROL_PLANE_JWKS_URL"`
	// ControlPlaneLinkByEmail (Site, default true): whether a central user with no linked
	// identity may be attached to an existing local account with the same verified email.
	// Never the root admin or an account with its own sign-in (password, SSO, GitHub/
	// Google), only password-less ones such as invites. False always creates a new account.
	ControlPlaneLinkByEmail OnUnlessFalse `env:"CONTROL_PLANE_LINK_BY_EMAIL"`
	// ControlPlaneEgressCIDRs (Site): comma-separated CIDRs the control plane's calls come
	// from. When set, the exchange endpoint rejects other callers before doing any work.
	// Empty = no source restriction (signature/aud/exp checks still apply).
	ControlPlaneEgressCIDRs string `env:"CONTROL_PLANE_EGRESS_CIDRS"`

	// AppVersion is the build's version (Dockerfile APP_VERSION build arg), shown by
	// GET /api/v1/site/info. Defaults to "dev".
	AppVersion string `env:"APP_VERSION"`
	// UpdateCheck (UPDATE_CHECK, default true): Settings > Updates asks GitHub for the latest
	// Obzly release (a plain anonymous request, cached 6 h). False turns the check off.
	UpdateCheck OnUnlessFalse `env:"UPDATE_CHECK"`
	// MCPWriteEnabled (MCP_WRITE_ENABLED, default false): whether MCP clients can be given
	// write access (silences, dashboards). Off, every token and app connection is read-only,
	// including ones granted write access earlier.
	MCPWriteEnabled bool `env:"MCP_WRITE_ENABLED"`
	// SSOTokenSignInMaxAgeDaysRaw is SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS as given: the access
	// tokens (personal and MCP app) of an account that signs in only through SSO stop
	// working when its last SSO sign-in is older than this, so removal at the identity
	// provider ends them. Unset means DefaultSSOTokenSignInMaxAgeDays; "0" turns it off.
	SSOTokenSignInMaxAgeDaysRaw string `env:"SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS"`
	SSOTokenSignInMaxAge        time.Duration
}

const (
	// DefaultRootAdminEmail is the bootstrap super-admin's login on a standalone install
	// or Site when ADMIN_EMAIL is unset.
	DefaultRootAdminEmail = "admin"
	// DefaultControlPlaneRootAdminEmail is that login on a control plane. Different on
	// purpose: central accounts link to Site accounts by email and a Site's root admin is
	// never linkable, so a shared "admin" would leave the central root admin unable to
	// get an identity on any Site.
	DefaultControlPlaneRootAdminEmail = "superadmin"
)

// EffectiveRootAdminEmail is ADMIN_EMAIL when set, otherwise the mode's default. Startup
// renames an existing root admin to it, so an older control plane's "admin" becomes
// "superadmin".
func (e EnvVariables) EffectiveRootAdminEmail() string {
	if e.RootAdminEmail != "" {
		return e.RootAdminEmail
	}
	if e.ServiceMode.IsControlPlane() {
		return DefaultControlPlaneRootAdminEmail
	}
	return DefaultRootAdminEmail
}

// LinkByEmail resolves ControlPlaneLinkByEmail's "unset means true" default.
func (e EnvVariables) LinkByEmail() bool {
	return e.ControlPlaneLinkByEmail.On()
}

// UpdateCheckEnabled resolves UpdateCheck's "unset means true" default.
func (e EnvVariables) UpdateCheckEnabled() bool {
	return e.UpdateCheck.On()
}

// SiteExchangeEnabled reports whether this process accepts control-plane assertions
// (Site side).
func (e EnvVariables) SiteExchangeEnabled() bool {
	return e.ControlPlaneIssuer != ""
}

var (
	env  EnvVariables
	once sync.Once
)

func GetEnv() EnvVariables {
	once.Do(loadEnvVariables)
	return env
}

func loadEnvVariables() {
	cwd, err := os.Getwd()
	if err != nil {
		log.Warn("could not get current working directory", "error", err)
		cwd = "."
	}

	backendRoot := cwd
	for {
		if _, err := os.Stat(filepath.Join(backendRoot, "go.mod")); err == nil {
			break
		}

		parent := filepath.Dir(backendRoot)
		if parent == backendRoot {
			break
		}

		backendRoot = parent
	}

	env.BackendRootPath = backendRoot

	envPaths := []string{
		filepath.Join(cwd, ".env"),
		filepath.Join(backendRoot, ".env"),
	}

	var loaded bool
	for _, path := range envPaths {
		log.Info("Trying to load .env", "path", path)
		if err := godotenv.Load(path); err == nil {
			log.Info("Successfully loaded .env", "path", path)
			loaded = true
			break
		}
	}

	if !loaded {
		log.Error("Error loading .env file: could not find .env in any location")
		os.Exit(1)
	}

	err = cleanenv.ReadEnv(&env)
	if err != nil {
		log.Error("Configuration could not be loaded", "error", err)
		os.Exit(1)
	}

	if env.DatabaseDsn == "" && env.ServiceMode.UsesPostgres() {
		log.Error("DATABASE_DSN is empty")
		os.Exit(1)
	}

	if env.EnvMode == "" {
		log.Error("ENV_MODE is empty")
		os.Exit(1)
	}
	if env.EnvMode != "development" && env.EnvMode != "production" {
		log.Error("ENV_MODE is invalid", "mode", env.EnvMode)
		os.Exit(1)
	}
	log.Info("ENV_MODE loaded", "mode", env.EnvMode)

	// Valkey
	if env.ValkeyHost == "" {
		log.Error("VALKEY_HOST is empty")
		os.Exit(1)
	}
	if env.ValkeyPort == "" {
		log.Error("VALKEY_PORT is empty")
		os.Exit(1)
	}

	// Logs storage engine
	if env.LogsDataDir == "" {
		env.LogsDataDir = "/obzly-data/segments"
	}
	log.Info("LOGS_DATA_DIR loaded", "path", env.LogsDataDir)

	if env.IngestRelayMaxMB <= 0 {
		env.IngestRelayMaxMB = 8
	}
	if env.IngestRelayRequestsPerSecond <= 0 {
		env.IngestRelayRequestsPerSecond = 200
	}

	if env.ColdCacheMaxSizeMB <= 0 {
		env.ColdCacheMaxSizeMB = 20_000 // 20 GB
	}
	log.Info("COLD_CACHE_MAX_SIZE_MB loaded", "maxSizeMB", env.ColdCacheMaxSizeMB)

	// Main HTTP server port
	if env.HTTPPort == "" {
		env.HTTPPort = DefaultHTTPPort
	}
	log.Info("HTTP_PORT loaded", "port", env.HTTPPort)

	// OTLP gRPC receiver
	if env.OtlpGrpcPort == "" {
		env.OtlpGrpcPort = DefaultOtlpGrpcPort
	}
	log.Info("OTLP_GRPC_PORT loaded", "port", env.OtlpGrpcPort)

	// Fail fast on a bad port: the listeners bind in background goroutines,
	// so a typo would otherwise surface only as a log line from a process
	// that keeps running while serving nothing.
	if err := ValidatePorts(env.HTTPPort, env.OtlpGrpcPort); err != nil {
		log.Error("Invalid port configuration", "error", err)
		os.Exit(1)
	}

	if env.MetricsAddr == "" {
		env.MetricsAddr = DefaultMetricsAddr
		// Same reason the HTTP server binds 127.0.0.1 in development: no
		// firewall prompt on every run.
		if env.EnvMode == env_utils.EnvModeDevelopment {
			env.MetricsAddr = "127.0.0.1" + DefaultMetricsAddr
		}
	}
	if err := ValidateTLSSettings(env); err != nil {
		log.Error("Invalid TLS configuration", "error", err)
		os.Exit(1)
	}

	if err := ValidateMetricsAddr(env.MetricsAddr, env.HTTPPort, env.OtlpGrpcPort); err != nil {
		log.Error("Invalid METRICS_ADDR", "error", err)
		os.Exit(1)
	}
	log.Info("METRICS_ADDR loaded", "addr", env.MetricsAddr)

	rate, err := ParseSelfTracingSampleRate(env.SelfTracingSampleRateRaw)
	if err != nil {
		log.Error("Invalid SELF_TRACING_SAMPLE_RATE", "error", err)
		os.Exit(1)
	}
	env.SelfTracingSampleRate = rate
	log.Info("SELF_TRACING_SAMPLE_RATE loaded", "rate", rate)

	scanBytes, err := ParseQueryMaxScanGB(env.QueryMaxScanGBRaw)
	if err != nil {
		log.Error("Invalid QUERY_MAX_SCAN_GB", "error", err)
		os.Exit(1)
	}
	env.QueryMaxScanBytes = scanBytes
	log.Info("QUERY_MAX_SCAN_GB loaded", "bytes", scanBytes)

	memoryFraction, err := ParseQueryMemoryFraction(env.QueryMemoryFractionRaw)
	if err != nil {
		log.Error("Invalid QUERY_MEMORY_FRACTION", "error", err)
		os.Exit(1)
	}
	env.QueryMemoryFraction = memoryFraction
	log.Info("QUERY_MEMORY_FRACTION loaded", "fraction", memoryFraction)

	warmHours, err := ParseQuerierWarmHours(env.QuerierWarmHoursRaw)
	if err != nil {
		log.Error("Invalid QUERIER_WARM_HOURS", "error", err)
		os.Exit(1)
	}
	env.QuerierWarmHours = warmHours
	partials1mDays, err := ParseWholeNumber(env.MetricsPartials1mDaysRaw, DefaultMetricsPartials1mDays, 3650)
	if err != nil {
		log.Error("Invalid METRICS_PARTIALS_1M_DAYS", "error", err)
		os.Exit(1)
	}
	env.MetricsPartials1mDays = partials1mDays
	warmWait, err := ParseWholeNumber(env.QuerierWarmWaitSecondsRaw, DefaultQuerierWarmWaitSeconds, 3600)
	if err != nil {
		log.Error("Invalid QUERIER_WARM_WAIT_SECONDS", "error", err)
		os.Exit(1)
	}
	env.QuerierWarmWait = time.Duration(warmWait) * time.Second

	ssoSignInDays, err := ParseWholeNumber(env.SSOTokenSignInMaxAgeDaysRaw, DefaultSSOTokenSignInMaxAgeDays, 3650)
	if err != nil {
		log.Error("Invalid SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS", "error", err)
		os.Exit(1)
	}
	env.SSOTokenSignInMaxAge = time.Duration(ssoSignInDays) * 24 * time.Hour

	cacheHours, err := ParseWholeNumber(env.QueryCacheTTLHoursRaw, DefaultQueryCacheTTLHours, 24*30)
	if err != nil {
		log.Error("Invalid QUERY_CACHE_TTL_HOURS", "error", err)
		os.Exit(1)
	}
	env.QueryCacheTTL = time.Duration(cacheHours) * time.Hour
	cacheDelay, err := ParseWholeNumber(env.QueryCacheDelaySecondsRaw, DefaultQueryCacheDelaySeconds, 24*3600)
	if err != nil {
		log.Error("Invalid QUERY_CACHE_DELAY_SECONDS", "error", err)
		os.Exit(1)
	}
	env.QueryCacheDelay = time.Duration(cacheDelay) * time.Second

	if env.ShutdownDrainSeconds < 0 || env.ShutdownDrainSeconds > MaxShutdownDrainSeconds {
		log.Error(
			"SHUTDOWN_DRAIN_SECONDS must be from 0 to 300",
			"value", env.ShutdownDrainSeconds,
		)
		os.Exit(1)
	}

	if env.ShutdownRequestGraceSeconds < 0 || env.ShutdownRequestGraceSeconds > MaxShutdownDrainSeconds {
		log.Error(
			"SHUTDOWN_REQUEST_GRACE_SECONDS must be from 0 to 300",
			"value", env.ShutdownRequestGraceSeconds,
		)
		os.Exit(1)
	}
	if env.ShutdownRequestGraceSeconds == 0 {
		env.ShutdownRequestGraceSeconds = DefaultShutdownRequestGraceSeconds
	}
	for _, setting := range []struct {
		name     string
		value    *int
		def, max int
	}{
		{"SEARCH_COUNT_TIMEOUT_SECONDS", &env.SearchCountTimeoutSeconds, DefaultSearchCountTimeoutSeconds, 170},
		{"PROMETHEUS_API_TIMEOUT_SECONDS", &env.PrometheusAPITimeoutSeconds, DefaultPrometheusAPITimeoutSeconds, 300},
		{"PROMETHEUS_API_CONCURRENCY", &env.PrometheusAPIConcurrency, DefaultPrometheusAPIConcurrency, 100},
		{
			"PROMETHEUS_API_REPLICA_CONCURRENCY", &env.PrometheusAPIReplicaConcurrency,
			DefaultPrometheusAPIReplicaConcurrency, 1000,
		},
		{"QUERY_JOB_TIMEOUT_SECONDS", &env.QueryJobTimeoutSeconds, DefaultQueryJobTimeoutSeconds, 3600},
		{"QUERY_PROJECT_CONCURRENCY", &env.QueryProjectConcurrency, DefaultQueryProjectConcurrency, 1000},
		{"QUERY_SQL_PROJECT_CONCURRENCY", &env.QuerySQLProjectConcurrency, DefaultQuerySQLProjectConcurrency, 1000},
		{"QUERY_FRAGMENT_MAX_MB", &env.QueryFragmentMaxMB, DefaultQueryFragmentMaxMB, 1 << 20},
		{"QUERY_JOBS_PER_USER", &env.QueryJobsPerUser, DefaultQueryJobsPerUser, 100},
		{"QUERY_JOB_CONCURRENCY", &env.QueryJobConcurrency, DefaultQueryJobConcurrency, 100},
		{"QUERY_JOB_RESULT_TTL_MINUTES", &env.QueryJobResultTTLMinutes, DefaultQueryJobResultTTLMinutes, 1440},
		{"QUERY_JOB_RESULT_MAX_MB", &env.QueryJobResultMaxMB, DefaultQueryJobResultMaxMB, 1024},
		{"QUERY_JOB_RESULTS_PER_USER_MB", &env.QueryJobResultsPerUserMB, DefaultQueryJobResultsPerUserMB, 102400},
		{"QUERY_JOB_RESULTS_TOTAL_MB", &env.QueryJobResultsTotalMB, DefaultQueryJobResultsTotalMB, 1048576},
		{"QUERY_JOB_ORPHAN_SECONDS", &env.QueryJobOrphanSeconds, DefaultQueryJobOrphanSeconds, 3600},
		{"MCP_ACTIVITY_RETENTION_DAYS", &env.McpActivityRetentionDays, DefaultMcpActivityRetentionDays, 3650},
		{"DATABASE_MAX_OPEN_CONNS", &env.DatabaseMaxOpenConns, DefaultDatabaseMaxOpenConns, 1000},
		{
			"DATABASE_CONN_MAX_LIFETIME_SECONDS", &env.DatabaseConnMaxLifetimeSeconds,
			DefaultDatabaseConnMaxLifetimeSeconds, 86400,
		},
		{
			"DATABASE_CONN_MAX_IDLE_SECONDS", &env.DatabaseConnMaxIdleSeconds,
			DefaultDatabaseConnMaxIdleSeconds, 86400,
		},
		{
			"SYNTHETICS_SCREENSHOT_RETENTION_DAYS", &env.SyntheticsScreenshotRetentionDays,
			DefaultSyntheticsScreenshotRetentionDays, 365,
		},
	} {
		if *setting.value < 0 || *setting.value > setting.max {
			log.Error(setting.name+" is out of range", "value", *setting.value, "max", setting.max)
			os.Exit(1)
		}
		if *setting.value == 0 {
			*setting.value = setting.def
		}
	}
	if env.DatabaseMaxIdleConns < 0 || env.DatabaseMaxIdleConns > 1000 {
		log.Error("DATABASE_MAX_IDLE_CONNS is out of range", "value", env.DatabaseMaxIdleConns, "max", 1000)
		os.Exit(1)
	}
	if env.DatabaseMaxIdleConns == 0 {
		env.DatabaseMaxIdleConns = env.DatabaseMaxOpenConns
	}
	statementTimeout, err := ParseWholeNumber(env.DatabaseStatementTimeoutSecondsRaw,
		DefaultDatabaseStatementTimeoutSeconds, 86400)
	if err != nil {
		log.Error("Invalid DATABASE_STATEMENT_TIMEOUT_SECONDS", "error", err)
		os.Exit(1)
	}
	env.DatabaseStatementTimeout = time.Duration(statementTimeout) * time.Second
	for _, setting := range []struct {
		name  string
		raw   string
		value *int
		def   int
	}{
		{"AUDIT_LOG_RETENTION_DAYS", env.AuditLogRetentionDaysRaw, &env.AuditLogRetentionDays,
			DefaultAuditLogRetentionDays},
		{"INCIDENT_SESSION_RETENTION_DAYS", env.IncidentSessionRetentionDaysRaw, &env.IncidentSessionRetentionDays,
			DefaultIncidentSessionRetentionDays},
		{"CLOUD_COST_RETENTION_DAYS", env.CloudCostRetentionDaysRaw, &env.CloudCostRetentionDays,
			DefaultCloudCostRetentionDays},
		{"COST_ANOMALY_RETENTION_DAYS", env.CostAnomalyRetentionDaysRaw, &env.CostAnomalyRetentionDays,
			DefaultCostAnomalyRetentionDays},
		{"POSTURE_RESOLVED_RETENTION_DAYS", env.PostureResolvedRetentionDaysRaw, &env.PostureResolvedRetentionDays,
			DefaultPostureResolvedRetentionDays},
		{"POSTURE_SCORE_RETENTION_DAYS", env.PostureScoreRetentionDaysRaw, &env.PostureScoreRetentionDays,
			DefaultPostureScoreRetentionDays},
	} {
		days, err := ParseWholeNumber(setting.raw, setting.def, MaxRetentionDays)
		if err != nil {
			log.Error("Invalid "+setting.name, "error", err)
			os.Exit(1)
		}
		*setting.value = days
	}

	// Service mode
	if env.ServiceMode == "" {
		env.ServiceMode = ServiceModeAll
	}
	switch env.ServiceMode {
	case ServiceModeAll, ServiceModeAPI, ServiceModeWorker, ServiceModeControlPlane, ServiceModeBroker,
		ServiceModeQuerier:
	default:
		log.Error(
			"SERVICE_MODE is invalid - must be \"all\", \"api\", \"worker\", \"control-plane\", \"broker\" or \"querier\"",
			"mode",
			env.ServiceMode,
		)
		os.Exit(1)
	}

	applyBrokerDefaults(&env)
	if err := ValidateBrokerSettings(env); err != nil {
		log.Error("Invalid NATS JetStream settings", "error", err)
		os.Exit(1)
	}
	applyQuerierDefaults(&env)
	if err := ValidateQuerierSettings(env); err != nil {
		log.Error("Invalid distributed query settings", "error", err)
		os.Exit(1)
	}
	log.Info("SERVICE_MODE loaded", "mode", env.ServiceMode)

	if env.AppVersion == "" {
		env.AppVersion = "dev"
	}

	loadMultiSiteVariables()

	log.Info("Environment variables loaded successfully!")
}

// loadMultiSiteVariables validates and defaults the multi-site settings. Every check
// exits at startup: a misconfigured control plane or Site would otherwise only fail on
// the first login.
func loadMultiSiteVariables() {
	// Control-plane side.
	env.PublicURL = strings.TrimRight(strings.TrimSpace(env.PublicURL), "/")
	if env.ServiceMode.IsControlPlane() {
		if env.PublicURL == "" {
			log.Error(
				"PUBLIC_URL is required when SERVICE_MODE=control-plane (the browser-facing origin, e.g. https://obzly.example.com)",
			)
			os.Exit(1)
		}
		if err := validateOriginURL(env.PublicURL); err != nil {
			log.Error("PUBLIC_URL is invalid", "value", env.PublicURL, "error", err)
			os.Exit(1)
		}
		log.Info("PUBLIC_URL loaded", "url", env.PublicURL)
		if env.SiteAllowInsecureURLs {
			log.Warn(
				"SITE_ALLOW_INSECURE_URLS is enabled - Sites may be registered with plain http:// URLs; only use this for local/internal deployments",
			)
		}
	}
	if _, err := ParseRumPublicHosts(env.RumPublicHosts, env.PublicURL); err != nil {
		log.Error("RUM_PUBLIC_HOSTS is invalid", "error", err)
		os.Exit(1)
	}
	if err := validateCIDRList(env.ControlPlaneEgressAllowlist); err != nil {
		log.Error("CONTROL_PLANE_EGRESS_ALLOWLIST is invalid", "error", err)
		os.Exit(1)
	}
	for name, raw := range map[string]string{
		"ALERT_EGRESS_ALLOWLIST": env.AlertEgressAllowlist, "ALERT_EGRESS_DENYLIST": env.AlertEgressDenylist,
	} {
		if err := validateCIDRList(raw); err != nil {
			log.Error(name+" is invalid", "error", err)
			os.Exit(1)
		}
	}
	if env.IntegrityAuditHours == 0 {
		env.IntegrityAuditHours = 168
	}
	if env.IntegrityAuditPercent <= 0 {
		env.IntegrityAuditPercent = 1
	}
	if env.IntegrityAuditMaxSamples <= 0 {
		env.IntegrityAuditMaxSamples = 500
	}
	if env.AlertEvalShards <= 0 {
		env.AlertEvalShards = 1
	}
	if env.InventoryRetentionDays <= 0 {
		env.InventoryRetentionDays = 30
	}
	if env.InventoryMaxAssetsPerProject <= 0 {
		env.InventoryMaxAssetsPerProject = 50000
	}
	if env.IngestMetricSamplesPerSecond == 0 {
		env.IngestMetricSamplesPerSecond = DefaultIngestMetricSamplesPerSecond
	}
	if env.IngestSpansPerSecond == 0 {
		env.IngestSpansPerSecond = DefaultIngestSpansPerSecond
	}
	if strings.TrimSpace(env.WebAnalyticsGeoIPDB) == "" {
		env.WebAnalyticsGeoIPDB = DefaultWebAnalyticsGeoIPDB
	}
	if env.APIMaxBodyMB <= 0 {
		env.APIMaxBodyMB = 5
	}

	// Site side.
	env.ControlPlaneIssuer = strings.TrimRight(strings.TrimSpace(env.ControlPlaneIssuer), "/")
	env.SiteID = strings.TrimSpace(env.SiteID)
	if env.SiteExchangeEnabled() {
		if err := validateOriginURL(env.ControlPlaneIssuer); err != nil {
			log.Error("CONTROL_PLANE_ISSUER is invalid", "value", env.ControlPlaneIssuer, "error", err)
			os.Exit(1)
		}
		if env.SiteID == "" {
			log.Error(
				"SITE_ID is required when CONTROL_PLANE_ISSUER is set - it must match the slug this Site was registered under in the control plane",
			)
			os.Exit(1)
		}
		if !SiteIDPattern.MatchString(env.SiteID) {
			log.Error(
				"SITE_ID is invalid - lowercase letters, digits and hyphens only, max 63 chars, must start with a letter or digit",
				"value",
				env.SiteID,
			)
			os.Exit(1)
		}
		if env.ControlPlaneJWKSURL == "" {
			env.ControlPlaneJWKSURL = env.ControlPlaneIssuer + "/.well-known/jwks.json"
		}
		if _, err := url.ParseRequestURI(env.ControlPlaneJWKSURL); err != nil {
			log.Error("CONTROL_PLANE_JWKS_URL is invalid", "value", env.ControlPlaneJWKSURL, "error", err)
			os.Exit(1)
		}
		if env.SiteName == "" {
			env.SiteName = env.SiteID
		}
		if err := validateCIDRList(env.ControlPlaneEgressCIDRs); err != nil {
			log.Error("CONTROL_PLANE_EGRESS_CIDRS is invalid", "error", err)
			os.Exit(1)
		}
		log.Info("Site token exchange enabled",
			"siteId", env.SiteID, "issuer", env.ControlPlaneIssuer, "jwksUrl", env.ControlPlaneJWKSURL,
			"linkByEmail", env.LinkByEmail())
	}
}

// validateOriginURL accepts exactly scheme://host[:port], with no path, query, fragment
// or userinfo: `iss` is compared by string equality, so anything extra never matches.
func validateOriginURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errInvalidOrigin("scheme must be http or https")
	}
	if parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errInvalidOrigin("must be an origin only (scheme://host[:port]), no userinfo/query/fragment")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return errInvalidOrigin("must not include a path")
	}
	return nil
}

type errInvalidOrigin string

func (e errInvalidOrigin) Error() string { return string(e) }

// validateCIDRList parses a comma-separated CIDR list (empty allowed);
// ParseCIDRList is the runtime accessor callers use once validated.
func validateCIDRList(raw string) error {
	_, err := ParseCIDRList(raw)
	return err
}

// ParseCIDRList turns "10.0.0.0/8, 192.168.1.0/24" into networks. A bare IP
// is accepted too and treated as a /32 (or /128). Empty input = nil.
func ParseCIDRList(raw string) ([]*net.IPNet, error) {
	var nets []*net.IPNet
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "/") {
			ip := net.ParseIP(entry)
			if ip == nil {
				return nil, errInvalidOrigin("invalid IP or CIDR: " + entry)
			}
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, err
		}
		nets = append(nets, network)
	}
	return nets, nil
}

const (
	// DefaultHTTPPort is the main HTTP server's port when HTTP_PORT is unset.
	DefaultHTTPPort = "4005"
	// DefaultOtlpGrpcPort is the OTLP gRPC receiver's port when
	// OTLP_GRPC_PORT is unset (the OTel-conventional collector port).
	DefaultOtlpGrpcPort = "4317"
	// DefaultMetricsAddr is the Prometheus listener when METRICS_ADDR is
	// unset (the OTel-conventional Prometheus exporter port).
	DefaultMetricsAddr = ":9464"
	// MetricsAddrOff disables the metrics listener.
	MetricsAddrOff = "off"
	// MaxShutdownDrainSeconds caps SHUTDOWN_DRAIN_SECONDS; Kubernetes kills
	// the pod at terminationGracePeriodSeconds anyway.
	MaxShutdownDrainSeconds = 300
	// DefaultShutdownRequestGraceSeconds is above a Logs query's 170 s
	// deadline. Buffered rows are flushed before the wait, so a container
	// stopped sooner (Docker's 10 s, a short terminationGracePeriodSeconds)
	// only cuts the queries off.
	DefaultShutdownRequestGraceSeconds = 180
	// DefaultDatabaseMaxOpenConns is per process, as before it was settable.
	DefaultDatabaseMaxOpenConns = 20
	// DefaultDatabaseConnMaxLifetimeSeconds recycles connections, so a
	// failover or a DNS change is picked up and backends don't grow forever.
	DefaultDatabaseConnMaxLifetimeSeconds = 1800
	// DefaultDatabaseConnMaxIdleSeconds closes connections idle this long.
	DefaultDatabaseConnMaxIdleSeconds = 300
	// DefaultDatabaseStatementTimeoutSeconds is well above any app query:
	// it stops a runaway statement holding a connection and locks.
	DefaultDatabaseStatementTimeoutSeconds = 300
	// DefaultSearchCountTimeoutSeconds leaves a search most of its 170 s for
	// the page when the count is slow.
	DefaultSearchCountTimeoutSeconds = 30
	// DefaultPrometheusAPITimeoutSeconds matches the UI's PromQL timeout.
	DefaultPrometheusAPITimeoutSeconds = 30
	// DefaultPrometheusAPIConcurrency queues a Grafana dashboard's panels a
	// few at a time; DefaultPrometheusAPIReplicaConcurrency caps every
	// reader together on one replica.
	DefaultPrometheusAPIConcurrency        = 6
	DefaultPrometheusAPIReplicaConcurrency = 16
	DefaultQueryJobTimeoutSeconds          = 600
	// DefaultQueryProjectConcurrency is 8 users' worth of the per-user 3;
	// DefaultQuerySQLProjectConcurrency bounds the sandboxes one project's
	// dashboards open at once (panels wait for a slot).
	DefaultQueryProjectConcurrency    = 24
	DefaultQuerySQLProjectConcurrency = 8
	// DefaultQueryFragmentMaxMB: a few row groups' worth per thread on a
	// querier's default memory, and a retry repeats at most this much.
	DefaultQueryFragmentMaxMB       = 512
	DefaultQueryJobsPerUser         = 5
	DefaultQueryJobConcurrency      = 4
	DefaultQueryJobResultTTLMinutes = 30
	// DefaultSSOTokenSignInMaxAgeDays matches a session's lifetime: someone
	// removed at the identity provider loses access tokens no later than sessions.
	DefaultSSOTokenSignInMaxAgeDays = 30
	DefaultQueryJobResultMaxMB      = 64
	DefaultQueryJobResultsPerUserMB = 512
	DefaultQueryJobResultsTotalMB   = 4096
	// DefaultQueryJobOrphanSeconds is well past a start's 20 s wait and an
	// MCP client's retry.
	DefaultQueryJobOrphanSeconds = 120
	// DefaultMcpActivityRetentionDays keeps a quarter of MCP activity.
	DefaultMcpActivityRetentionDays = 90
	// DefaultSyntheticsScreenshotRetentionDays: pages can show personal data.
	DefaultSyntheticsScreenshotRetentionDays = 14
	// Record retention defaults (0 would keep forever). Audit entries are
	// compliance records: a year, the usual minimum. The others match the
	// longest range their pages offer: cost Explorer and posture Trends query
	// up to 1900 days, cost anomalies show the last 90 days, and an incident
	// session points at logs and spans most projects keep for less than 90.
	// Resolved posture findings: 90 days (Trends counts open, opened and
	// resolved findings only from findings still kept).
	DefaultAuditLogRetentionDays        = 365
	DefaultIncidentSessionRetentionDays = 90
	DefaultCloudCostRetentionDays       = 1900
	DefaultCostAnomalyRetentionDays     = 90
	DefaultPostureResolvedRetentionDays = 90
	DefaultPostureScoreRetentionDays    = 1900
	// MaxRetentionDays: a hundred years.
	MaxRetentionDays = 36500
	// DefaultSelfTracingSampleRate: 1% of requests.
	DefaultSelfTracingSampleRate = 0.01
	// DefaultQueryMemoryFraction: SQL-mode sandboxes and the long-lived
	// handles' use may take 60% of the container. DuckDB overshoots its limits
	// by about 10% and Go needs ~0.5 GB under ingest: at 0.75 three parallel
	// queries left a 4 GiB api pod 180 MB short of its limit, at 0.6 900 MB.
	DefaultQueryMemoryFraction = 0.6
)

// UsesJetStream reports whether this process runs or connects to the NATS
// JetStream ingest buffer.
func (e EnvVariables) UsesJetStream() bool {
	if e.ServiceMode.IsBroker() {
		return true
	}
	return e.IngestBuffer == IngestBufferJetStream && e.ServiceMode.RunsSignalStorage()
}

// EmbedsBroker: SERVICE_MODE=all with JetStream and no external NATS_URL
// runs the server in-process.
func (e EnvVariables) EmbedsBroker() bool {
	return e.UsesJetStream() && e.ServiceMode == ServiceModeAll && e.NatsURL == ""
}

// ValidateBrokerSettings rejects JetStream settings that cannot work: a
// networked broker without a token, or a replica that must connect to one
// without the URL or token.
func ValidateBrokerSettings(env EnvVariables) error {
	switch env.IngestBuffer {
	case IngestBufferValkey, IngestBufferJetStream:
	default:
		return fmt.Errorf("INGEST_BUFFER must be %q or %q, got %q",
			IngestBufferValkey, IngestBufferJetStream, env.IngestBuffer)
	}
	switch env.IngestShardBalance {
	case "", IngestShardBalanceLoad, IngestShardBalanceCount:
	default:
		return fmt.Errorf("INGEST_SHARD_BALANCE must be %q or %q, got %q",
			IngestShardBalanceLoad, IngestShardBalanceCount, env.IngestShardBalance)
	}
	switch env.IngestLanes {
	case "", IngestLanesAuto, IngestLanesOff:
	default:
		return fmt.Errorf("INGEST_LANES must be %q or %q, got %q", IngestLanesAuto, IngestLanesOff, env.IngestLanes)
	}
	switch env.IngestCompression {
	case "", IngestCompressionAuto, IngestCompressionOff:
	default:
		return fmt.Errorf("INGEST_COMPRESSION must be %q or %q, got %q",
			IngestCompressionAuto, IngestCompressionOff, env.IngestCompression)
	}
	if env.IngestMaxLanes < 0 || env.IngestMaxLanes > 64 {
		return fmt.Errorf("INGEST_MAX_LANES must be between 1 and 64, got %d", env.IngestMaxLanes)
	}
	if err := validateNatsTLS(env); err != nil {
		return err
	}
	if !env.UsesJetStream() {
		return nil
	}
	if env.IngestL0MaxAge != 0 && env.IngestL0MaxAge < MinIngestL0MaxAge {
		return fmt.Errorf("INGEST_L0_MAX_AGE must be at least %s, got %s", MinIngestL0MaxAge, env.IngestL0MaxAge)
	}
	pending := env.IngestMaxAckPending
	if pending < -1 || (pending > 0 && pending < MinIngestMaxAckPending) {
		return fmt.Errorf("INGEST_MAX_ACK_PENDING must be -1 or at least %d, got %d",
			MinIngestMaxAckPending, env.IngestMaxAckPending)
	}
	if env.IngestConsumerReplicas < 0 || env.IngestConsumerReplicas > 5 {
		return fmt.Errorf("INGEST_CONSUMER_REPLICAS must be between 0 and 5, got %d", env.IngestConsumerReplicas)
	}
	// JetStream refuses any other count on a stream that drops acked messages, and
	// a worker with such a setting consumed nothing while the buffer filled up.
	if env.JetStreamReplicas > 0 && env.IngestConsumerReplicas > 0 &&
		env.IngestConsumerReplicas != env.JetStreamReplicas {
		return fmt.Errorf("INGEST_CONSUMER_REPLICAS (%d) must equal JETSTREAM_REPLICAS (%d); remove it to follow that",
			env.IngestConsumerReplicas, env.JetStreamReplicas)
	}
	if env.ServiceMode.IsBroker() {
		if env.NatsToken == "" {
			return errors.New("SERVICE_MODE=broker needs NATS_TOKEN")
		}
		return nil
	}
	if env.EmbedsBroker() {
		return nil
	}
	if env.NatsURL == "" || env.NatsToken == "" {
		return fmt.Errorf("INGEST_BUFFER=jetstream in SERVICE_MODE=%s needs NATS_URL and NATS_TOKEN", env.ServiceMode)
	}
	return nil
}

// NatsClientTLS: replicas dial the brokers over TLS.
func (e EnvVariables) NatsClientTLS() bool {
	return e.NatsTLSCAFile != "" || e.NatsTLSClientCertFile != ""
}

// ValidateQuerierSettings: an executor needs the broker, the shared token
// and object storage (it has no other way to read segments).
func ValidateQuerierSettings(env EnvVariables) error {
	if !env.ServiceMode.IsQuerier() {
		return nil
	}
	if env.NatsURL == "" || env.NatsToken == "" {
		return errors.New("SERVICE_MODE=querier needs NATS_URL and NATS_TOKEN")
	}
	if env.QuerierToken == "" {
		return errors.New("SERVICE_MODE=querier needs QUERIER_TOKEN")
	}
	if env.ObjectStorageURL == "" {
		return errors.New("SERVICE_MODE=querier needs OBJECT_STORAGE_URL")
	}
	return nil
}

// ValidateTLSSettings: every certificate needs its key.
func ValidateTLSSettings(env EnvVariables) error {
	if err := tlsutil.ValidatePair("OTLP_GRPC_TLS_CERT_FILE", env.OtlpGrpcTLSCertFile,
		"OTLP_GRPC_TLS_KEY_FILE", env.OtlpGrpcTLSKeyFile); err != nil {
		return err
	}
	return tlsutil.ValidatePair("QUERY_RESULTS_TLS_CERT_FILE", env.QueryResultsTLSCertFile,
		"QUERY_RESULTS_TLS_KEY_FILE", env.QueryResultsTLSKeyFile)
}

// QueryResultsClientTLS: coordinators dial executors' result listeners
// over TLS. An api replica needs only the CA file or the server name, not
// the executors' key.
func (e EnvVariables) QueryResultsClientTLS() bool {
	return e.QueryResultsTLSCertFile != "" || e.QueryResultsTLSCAFile != "" || e.QueryResultsTLSServerName != ""
}

// UsesRemoteQuery: an HTTP-serving replica with the broker and
// QUERIER_TOKEN sends query fragments to executors when any run.
func (e EnvVariables) UsesRemoteQuery() bool {
	return e.QuerierToken != "" && e.UsesJetStream() && e.ServiceMode.ServesHTTP()
}

// DefaultQueryMaxScanGB: about a day of a multi-TB/day project's compressed
// data, far above anything an interactive query on smaller Sites plans.
const DefaultQueryMaxScanGB = 100

// ParseQueryMaxScanGB reads QUERY_MAX_SCAN_GB: "" means
// DefaultQueryMaxScanGB, "0" none, otherwise a whole number of GiB.
func ParseQueryMaxScanGB(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultQueryMaxScanGB << 30, nil
	}
	gb, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || gb < 0 || gb > 1<<20 {
		return 0, fmt.Errorf("must be a whole number of GiB from 0 (off) to 1048576, got %q", raw)
	}
	return gb << 30, nil
}

// ParseWholeNumber reads a whole-number setting: "" means def, otherwise 0
// to maxValue.
func ParseWholeNumber(raw string, def, maxValue int) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 || value > maxValue {
		return 0, fmt.Errorf("must be a whole number from 0 to %d, got %q", maxValue, raw)
	}
	return value, nil
}

// ParseQuerierWarmHours reads QUERIER_WARM_HOURS: "" means
// DefaultQuerierWarmHours, "0" off.
func ParseQuerierWarmHours(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultQuerierWarmHours, nil
	}
	hours, err := strconv.Atoi(raw)
	if err != nil || hours < 0 || hours > 24*90 {
		return 0, fmt.Errorf("must be a whole number of hours from 0 (off) to 2160, got %q", raw)
	}
	return hours, nil
}

// ParseSelfTracingSampleRate reads SELF_TRACING_SAMPLE_RATE: "" means
// DefaultSelfTracingSampleRate, otherwise a number from 0 to 1.
func ParseSelfTracingSampleRate(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultSelfTracingSampleRate, nil
	}
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil || rate < 0 || rate > 1 {
		return 0, fmt.Errorf("SELF_TRACING_SAMPLE_RATE must be a number from 0 to 1, got %q", raw)
	}
	return rate, nil
}

// ParseQueryMemoryFraction reads QUERY_MEMORY_FRACTION: "" is
// DefaultQueryMemoryFraction, "0" turns the gate off.
func ParseQueryMemoryFraction(raw string) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultQueryMemoryFraction, nil
	}
	fraction, err := strconv.ParseFloat(raw, 64)
	if err != nil || fraction < 0 || fraction > 1 {
		return 0, fmt.Errorf("QUERY_MEMORY_FRACTION must be a number from 0 to 1, got %q", raw)
	}
	return fraction, nil
}

// MetricsEnabled reports whether the /metrics listener should start.
func (e EnvVariables) MetricsEnabled() bool {
	return e.MetricsAddr != MetricsAddrOff
}

// ValidateMetricsAddr checks METRICS_ADDR is "off" or host:port with a valid
// port that differs from HTTP_PORT and OTLP_GRPC_PORT.
func ValidateMetricsAddr(addr, httpPort, otlpGrpcPort string) error {
	if addr == MetricsAddrOff {
		return nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("METRICS_ADDR must be host:port (e.g. \":9464\") or %q, got %q", MetricsAddrOff, addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("METRICS_ADDR port must be from 1 to 65535, got %q", port)
	}
	if port == httpPort || port == otlpGrpcPort {
		return fmt.Errorf("METRICS_ADDR port %s must differ from HTTP_PORT and OTLP_GRPC_PORT", port)
	}
	return nil
}

// ValidatePorts checks HTTP_PORT and OTLP_GRPC_PORT: each a whole number
// from 1 to 65535, and not the same port - the HTTP server and the gRPC
// receiver are separate listeners and can't share one.
func ValidatePorts(httpPort, otlpGrpcPort string) error {
	for _, p := range []struct{ name, value string }{
		{"HTTP_PORT", httpPort},
		{"OTLP_GRPC_PORT", otlpGrpcPort},
	} {
		n, err := strconv.Atoi(p.value)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%s must be a port number from 1 to 65535, got %q", p.name, p.value)
		}
	}
	a, _ := strconv.Atoi(httpPort)
	b, _ := strconv.Atoi(otlpGrpcPort)
	if a == b {
		return fmt.Errorf("HTTP_PORT and OTLP_GRPC_PORT must differ (both %d)", a)
	}
	return nil
}

// Broker defaults (ARCHITECTURE.md "Scale architecture").
const (
	DefaultNatsClusterName      = "obzly"
	DefaultNatsPort             = 4222
	DefaultNatsClusterPort      = 6222
	DefaultNatsMonitorPort      = 8222
	DefaultIngestStreamMaxBytes = 10 << 30 // 10 GiB per signal
	DefaultIngestL0TargetBytes  = 64 << 20
	// DefaultIngestL0MaxAge was an hour until 1.3.5: a quiet project's rows
	// sat that long in worker memory and the broker's pending acks.
	DefaultIngestL0MaxAge      = 10 * time.Minute
	DefaultIngestMaxAckPending = 50_000
	// MinIngestMaxAckPending: below it a shard's small batches would be
	// written as tiny segments.
	MinIngestMaxAckPending = 1_000
	// DefaultWebAnalyticsGeoIPDB is where the Dockerfile puts DB-IP Lite.
	DefaultWebAnalyticsGeoIPDB = "/app/geoip/dbip-country-lite.mmdb"
	// MinIngestL0MaxAge keeps low-volume projects from writing (and
	// uploading) a tiny object every few seconds.
	MinIngestL0MaxAge = 5 * time.Minute
)

// Distributed query defaults.
const (
	DefaultQuerierGRPCAddr        = ":4319"
	DefaultQuerierWarmHours       = 24
	DefaultMetricsPartials1mDays  = 7
	DefaultQuerierWarmWaitSeconds = 300
	DefaultQueryCacheTTLHours     = 24
	DefaultQueryCacheDelaySeconds = 300
)

// applyQuerierDefaults derives slots and threads from GOMAXPROCS, which
// follows the container's CPU limit (Go 1.25+); NumCPU is the node's cores,
// so a 2-CPU querier on a 16-core node ran 16 fragments of 16 threads each.
func applyQuerierDefaults(env *EnvVariables) {
	if env.QuerierGRPCAddr == "" {
		env.QuerierGRPCAddr = DefaultQuerierGRPCAddr
	}
	if env.QuerierConcurrency <= 0 {
		env.QuerierConcurrency = runtime.GOMAXPROCS(0)
	}
	if env.QuerierThreads <= 0 {
		env.QuerierThreads = runtime.GOMAXPROCS(0)
	}
	if strings.TrimSpace(env.QuerierSpillMaxSize) == "" {
		env.QuerierSpillMaxSize = "8GB"
	}
}

func applyBrokerDefaults(env *EnvVariables) {
	if env.IngestBuffer == "" {
		env.IngestBuffer = IngestBufferValkey
	}
	if env.IngestShardBalance == "" {
		env.IngestShardBalance = IngestShardBalanceLoad
	}
	if env.IngestLanes == "" {
		env.IngestLanes = IngestLanesAuto
	}
	if env.IngestCompression == "" {
		env.IngestCompression = IngestCompressionAuto
	}
	if env.IngestMaxLanes == 0 {
		env.IngestMaxLanes = DefaultIngestMaxLanes
	}
	if env.NatsServerName == "" {
		env.NatsServerName, _ = os.Hostname()
	}
	if env.NatsClusterName == "" {
		env.NatsClusterName = DefaultNatsClusterName
	}
	if env.NatsPort == 0 {
		env.NatsPort = DefaultNatsPort
	}
	if env.NatsClusterPort == 0 {
		env.NatsClusterPort = DefaultNatsClusterPort
	}
	if env.NatsMonitorPort == 0 {
		env.NatsMonitorPort = DefaultNatsMonitorPort
	}
	if env.JetStreamDir == "" {
		env.JetStreamDir = filepath.Join(env.LogsDataDir, "jetstream")
	}
	if env.JetStreamReplicas == 0 {
		env.JetStreamReplicas = 3
		if env.EmbedsBroker() {
			env.JetStreamReplicas = 1
		}
	}
	if env.IngestStreamMaxBytes == 0 {
		env.IngestStreamMaxBytes = DefaultIngestStreamMaxBytes
	}
	if env.IngestL0TargetBytes == 0 {
		env.IngestL0TargetBytes = DefaultIngestL0TargetBytes
	}
	if env.IngestL0MaxAge == 0 {
		env.IngestL0MaxAge = DefaultIngestL0MaxAge
	}
	if env.IngestMaxAckPending == 0 {
		env.IngestMaxAckPending = DefaultIngestMaxAckPending
	}
}

// validateNatsTLS: every certificate needs its key, and a TLS broker with
// peers or client verification needs the CA to check them against.
func validateNatsTLS(env EnvVariables) error {
	if err := tlsutil.ValidatePair("NATS_TLS_CERT_FILE", env.NatsTLSCertFile,
		"NATS_TLS_KEY_FILE", env.NatsTLSKeyFile); err != nil {
		return err
	}
	if err := tlsutil.ValidatePair("NATS_TLS_CLIENT_CERT_FILE", env.NatsTLSClientCertFile,
		"NATS_TLS_CLIENT_KEY_FILE", env.NatsTLSClientKeyFile); err != nil {
		return err
	}
	if !env.ServiceMode.IsBroker() {
		return nil
	}
	if env.NatsTLSCertFile == "" {
		if env.NatsTLSVerifyClients {
			return errors.New("NATS_TLS_VERIFY_CLIENTS needs NATS_TLS_CERT_FILE and NATS_TLS_KEY_FILE")
		}
		return nil
	}
	if env.NatsTLSCAFile == "" && (env.NatsTLSVerifyClients || len(env.NatsRouteList()) > 0) {
		return errors.New("a TLS broker with NATS_ROUTES or NATS_TLS_VERIFY_CLIENTS needs NATS_TLS_CA_FILE")
	}
	return nil
}

// NatsRouteList splits NATS_ROUTES.
func (e EnvVariables) NatsRouteList() []string {
	var routes []string
	for _, route := range strings.Split(e.NatsRoutes, ",") {
		if trimmed := strings.TrimSpace(route); trimmed != "" {
			routes = append(routes, trimmed)
		}
	}
	return routes
}
