# Configuration

Every setting is an environment variable read at startup (`backend/internal/config/config.go`,
the source of truth). In Docker Compose they go in `environment:` or the `.env` file; on
Kubernetes in the ConfigMap and Secret (`deploy/kubernetes/eks/common/`) or the Helm chart's
`config` / `secrets` values. **Required** settings stop the process at startup when missing.

## Core

| Variable | Default | |
| --- | --- | --- |
| `DATABASE_DSN` | **required** (not on `broker`) | Postgres, `host=... user=... password=... dbname=... port=5432 sslmode=require`. A `broker` never opens the database and needs none |
| `DATABASE_MAX_OPEN_CONNS`, `DATABASE_MAX_IDLE_CONNS` | `20`, same as open | This process's Postgres pool; set per tier. Postgres needs `max_connections` above the open connections summed over every replica |
| `DATABASE_CONN_MAX_LIFETIME_SECONDS`, `DATABASE_CONN_MAX_IDLE_SECONDS` | `1800`, `300` | A pooled connection is replaced after this long, and closed after being idle this long |
| `DATABASE_STATEMENT_TIMEOUT_SECONDS` | `300` | A statement running longer is cancelled (`SET statement_timeout` on each new connection); `0` leaves the server's setting. A `statement_timeout` in `DATABASE_DSN` wins. Migrations connect without it |
| `ENV_MODE` | **required** | `production` or `development` (development serves Swagger, allows CORS and binds to 127.0.0.1) |
| `SERVICE_MODE` | `all` | `all`, `api`, `worker`, `broker`, `querier` or `control-plane` - see [Roles](#roles) |
| `HTTP_PORT` | `4005` | UI, REST API and OTLP/HTTP (`/v1/logs`, `/v1/traces`, `/v1/metrics`) |
| `OTLP_GRPC_PORT` | `4317` | OTLP/gRPC receiver |
| `OTLP_GRPC_TLS_CERT_FILE`, `OTLP_GRPC_TLS_KEY_FILE` | empty (plaintext) | PEM certificate and key the OTLP/gRPC receiver serves TLS 1.2+ with; set both or neither. Re-read when the files change (cert-manager rotation needs no restart). Unset, the receiver is plaintext and logs a warning at startup - set them whenever port 4317 is reachable without a TLS-terminating proxy, since API keys travel in its metadata |
| `METRICS_ADDR` | `:9464` | Prometheus `/metrics` listener (`off` disables it); keep it internal |
| `LOGS_DATA_DIR` | `/obzly-data/segments` | Local segments, caches and (in `all` mode) the embedded broker's store |
| `RUNTIME_CONFIG_FILE` | `/app/ui/build/runtime-config.js` | Where the image's start script writes the UI's runtime settings, served at `/runtime-config.js`. The Kubernetes manifests point it at `/tmp/obzly/runtime-config.js`, as their root filesystem is read-only |
| `ADMIN_EMAIL` | `admin` (`superadmin` on a control plane) | The bootstrap super-admin's login; changing it renames the account. Its password is set with the bootstrap token logged at first start, valid for 24 hours; a restart after that (or `./main --reset-bootstrap-token`) logs a new one |
| `PUBLIC_URL` | from the request | The browser-facing origin (`https://obzly.example.com`): OAuth metadata and tokens for MCP clients, and the link in invite emails (without it no invite email is sent; the inviter shares the link). **Required on a control plane**, where it is also the `iss` of every assertion it signs |
| `TRUSTED_PROXIES` | none | CIDRs of load balancers whose `X-Forwarded-For` (and, without `PUBLIC_URL`, `X-Forwarded-Host`/`-Proto`) is trusted; set it behind any proxy. Without it every client shares the proxy's IP for sign-in limits and IP allow-lists: the api warns at start on Kubernetes, logs once an hour, and Site health shows a "Client IPs" warning while requests come with `X-Forwarded-For` from a peer not listed |
| `RUM_PUBLIC_HOSTS` | none | Comma-separated host names published to website visitors for [RUM](RUM.md), for example `rum.example.com`, on a control plane or a single install. On them only the RUM script (`/rum/v1/`), its data paths (`/v1/rum`, `/ingest/<siteId>/v1/rum` and their `/config`) and `/api/v1/system/health` answer; sign-in, the API and the UI are `404`. The Web apps page shows its snippet with the first name. Names only (no `https://`, path or `*`; a port is ignored), and never `PUBLIC_URL`'s own: anything else stops the start. It goes by the request's `Host` or `X-Forwarded-Host`, so the public load balancer must route only these host names to Obzly: [Publishing RUM to website visitors](../deploy/README.md#publishing-rum-to-website-visitors) |
| `SHUTDOWN_DRAIN_SECONDS` | `0` | Seconds an HTTP replica keeps serving after SIGTERM with readiness failing; 15 behind a load balancer |
| `API_MAX_BODY_MB` | `5` | Largest request body on `/api/v1` routes; log receiving, OTLP and remote write keep their own limits |
| `SELF_TRACING_SAMPLE_RATE` | `0.01` | Fraction of the replica's own requests and background passes traced into the system project; `0` off |
| `WEBSITE_URL` | empty | Product website linked from the UI |
| `APP_VERSION` | `dev` | Set by the image build; shown in Upgrade status and Site info |
| `UPDATE_CHECK` | `true` | Settings > Updates asks GitHub for the latest Obzly release (an anonymous request with a generic User-Agent, cached 6 hours); `false` turns it off |
| `MCP_WRITE_ENABLED` | `false` | Whether MCP clients can be given write access (create and end silences, create dashboards, add panels). `false`: every access token and connected app is read-only, including ones granted write access earlier, and the option isn't offered |
| `BACKEND_ROOT_PATH` | working directory | Where `migrations/` is found |

## Master key

The key that encrypts stored secrets and signs sessions. Unset, it is kept in the database
(`master_keys`), so a database copy holds it too. See
[runbooks/master-key-rotation.md](runbooks/master-key-rotation.md) for moving it out and rotating
it with `./main rotate-master-secret`.

| Variable | Default | |
| --- | --- | --- |
| `OBZLY_MASTER_KEY` | empty | Master keys supplied from outside the database, comma-separated, each at least 32 characters (`openssl rand -base64 48`). The first is the one `rotate-master-secret` moves to; the others only decrypt and verify. Re-read every 15 seconds. Setting it alone switches nothing on an existing install; a replica without the active key refuses to start. Back it up apart from the database backups |
| `OBZLY_MASTER_KEY_FILE` | empty | A file holding the same, one key per line (`#` comments allowed), e.g. a mounted Kubernetes Secret; changes are picked up without a restart. Set this or `OBZLY_MASTER_KEY`, not both |

## Valkey

Caches, rate limits and leases only - no data that needs a backup. Ingest keeps going while Valkey
is unreachable: request-path calls give up after 300 ms (250 ms for the logs rate limit) and skip
Valkey for 2 s after one fails, projects and API keys a replica resolved in the last 30 s come from
its memory, the rate limit from its own bucket, and shard workers keep the shards they hold. Watch
`obzly_valkey_unreachable_total` and `obzly_ingest_shard_leases_unconfirmed`.

| Variable | Default | |
| --- | --- | --- |
| `VALKEY_HOST`, `VALKEY_PORT` | **required** | |
| `VALKEY_USERNAME`, `VALKEY_PASSWORD` | empty | |
| `VALKEY_IS_SSL` | `false` | |

## Object storage

| Variable | Default | |
| --- | --- | --- |
| `OBJECT_STORAGE_URL` | empty (local disk only) | `s3://bucket?region=...`, `gs://bucket` (Google Cloud Storage) or `azblob://container?storage_account=account` (Azure Blob); MinIO: `s3://bucket?endpoint=http://minio:9000&region=us-east-1&use_path_style=true&disable_https=true&hostname_immutable=true`. Any other scheme stops the process at start. **Required for the `ha` shape**: replicas read segments others wrote. Credentials: see below |
| `COLD_CACHE_MAX_SIZE_MB` | `20000` | Local cache of segments downloaded back from object storage, least recently used first out. It never takes more than 70% of its volume, and a download that would leave less than 10% free evicts older files first. Under `SCRATCH_DISK_LIMIT` it takes at most its part of that |
| `SCRATCH_DISK_LIMIT` | empty (the chart sets it to each pod's `dataSizeLimit`: `api`, `worker`, and `querier` without persistence) | Size of the data volume when the process can't see it, e.g. `20Gi`: a pod with an `emptyDir` sees the node's whole disk, and is evicted for passing its `sizeLimit`. The segment cache, DuckDB's spill files and kept query results are held under it together: `COLD_CACHE_MAX_SIZE_MB` and `SPILL_DISK_BUDGET` are cut until they fit beside `QUERY_JOB_RESULTS_TOTAL_MB` (itself at most four tenths of it) and a tenth kept free. The log line "Scratch disk limited" says what each got. Segments that running queries read stay in the cache and may pass its part while spill files leave theirs unused; a query that needs more than that fails, asking for a narrower time range. A `worker` with object storage keeps half of it for segments: ones it is still uploading and what it merges. When they outgrow that, it deletes local copies of uploaded segments, the longest unused first, and a merge that doesn't fit waits (logged as "A merge waits"). Leave it empty where the volume holds the only copy of the segments. Watch `obzly_scratch_disk_used_bytes` against `obzly_scratch_disk_limit_bytes` |

Credentials come from each cloud's own SDK, so no key is needed where the platform gives pods an
identity ([Helm setup for each](../deploy/helm/obzly/README.md#object-storage)):

| Storage | Without keys | With keys |
| --- | --- | --- |
| S3, MinIO | IRSA, EKS Pod Identity, the instance role | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` |
| Google Cloud Storage | GKE Workload Identity, the VM's service account | `GOOGLE_APPLICATION_CREDENTIALS`: path of a mounted key file. Without any credentials the process stops at start |
| Azure Blob | AKS workload identity, a managed identity (`AZURE_CLIENT_ID` picks a user-assigned one) | `AZURE_STORAGE_ACCOUNT` with `AZURE_STORAGE_KEY`; or `AZURE_STORAGE_CONNECTION_STRING`; or `AZURE_STORAGE_SAS_TOKEN` |

- **Azure**: name the storage account with `?storage_account=` or `AZURE_STORAGE_ACCOUNT`. Use a
  general-purpose v2 account without hierarchical namespace: with it, folders are listed as objects
  and `obzly reconcile` reports them. For another Azure cloud add `&domain=`, e.g.
  `&domain=blob.core.usgovcloudapi.net`.
- **Soft delete**: compaction rewrites and deletes objects all day. New Cloud Storage buckets, and
  storage accounts created in the Azure portal, keep deleted data for 7 days by default and bill for
  it. Set that window on purpose: it can serve as the recovery window for a
  [restore](runbooks/backup-restore.md#object-storage), or be turned off.
- **Storage class**: keep new objects in Standard (Azure: Hot). The colder classes charge for reads
  and for objects deleted early, which compaction does.
- **Lifecycle rules** can match the key's prefix on every store
  (`<stream>/<project>/<yyyy>/<mm>/<dd>/`). The `obzly-*` object tags exist on S3 only.

## Ingest buffer (JetStream) and brokers

| Variable | Default | |
| --- | --- | --- |
| `INGEST_BUFFER` | `valkey` (no buffer) | `jetstream`: a batch is acknowledged once the brokers hold it. In `all` mode the broker runs in-process |
| `NATS_URL` | empty | The broker cluster's client URL(s), comma-separated, on `api` / `worker` / `querier` |
| `NATS_FOLLOW_ZONE` | `false` (`true` in the Helm chart with three brokers) | On `api` / `worker`: keep the connection on the broker the Service at `NATS_URL` prefers, moving back to it after a broker restart. For a Service with `trafficDistribution: PreferClose` (Kubernetes 1.31), which prefers the broker in the pod's own zone; a pod in a zone without a broker uses any. Needs a single URL in `NATS_URL`. Moves are counted in `obzly_broker_zone_moves_total` |
| `NATS_TOKEN` | empty | Shared by brokers and their clients; required wherever NATS listens on the network |
| `NATS_SERVER_NAME` | hostname | Unique per broker (the pod name in a StatefulSet) |
| `NATS_CLUSTER_NAME`, `NATS_ROUTES` | empty | The broker cluster: `nats-route://host:6222` of every broker, itself included |
| `NATS_PORT`, `NATS_CLUSTER_PORT`, `NATS_MONITOR_PORT` | `4222`, `6222`, `8222` | Broker listeners: clients, peers, monitoring and health probes |
| `NATS_TLS_CERT_FILE`, `NATS_TLS_KEY_FILE` | empty (plaintext) | On `broker` replicas: PEM certificate and key served with TLS 1.2+ on the client and cluster ports, and presented to peers on routes; set both or neither. Covers the Service name clients use and every route host (e.g. `*.<broker-headless>.<namespace>.svc`), with both server and client auth usages. Re-read when the files change. The monitoring port stays plain HTTP |
| `NATS_TLS_CA_FILE` | empty (system roots) | On brokers: the CA route peers (and clients, with `NATS_TLS_VERIFY_CLIENTS`) must chain to; required on a TLS broker with routes. On `api` / `worker` / `querier`: setting it turns TLS on towards the brokers, verified against this CA. TLS brokers refuse plaintext clients and the other way round, so switch both together (see the [upgrade runbook](runbooks/upgrade.md)) |
| `NATS_TLS_VERIFY_CLIENTS` | `false` | On TLS brokers: clients must also present a certificate signed by `NATS_TLS_CA_FILE` (the token is still checked) |
| `NATS_TLS_CLIENT_CERT_FILE`, `NATS_TLS_CLIENT_KEY_FILE` | empty | On `api` / `worker` / `querier`: the client certificate for `NATS_TLS_VERIFY_CLIENTS` brokers; set both or neither. Re-read when the files change |
| `JETSTREAM_DIR` | `$LOGS_DATA_DIR/jetstream` | The broker's file store (a PVC) |
| `JETSTREAM_REPLICAS` | `3` with routes, else `1` | Ingest stream replicas |
| `INGEST_STREAM_MAX_BYTES` | 10 GiB | Each signal's buffer; when full, ingest answers `429` / `RESOURCE_EXHAUSTED`. The three must fit the broker volume. Compressed batches (`INGEST_COMPRESSION`) take about a fifth of the space, so the same buffer lasts several times longer; don't shrink it for that, plain JSON is published again whenever an older replica joins |
| `INGEST_L0_TARGET_BYTES` | 64 MiB | A worker writes a project's first-level segment once this much is buffered... |
| `INGEST_L0_MAX_AGE` | `10m` (at least `5m`; `1h` before 1.3.5) | ...or once the oldest batch is this old. Buffered rows are searchable meanwhile. Longer means fewer, larger first-level files for quiet projects, but rows held longer in worker memory and as unacked batches on the brokers. Alert rules see buffered rows too (before 1.3.11, not with separate `worker` pods) |
| `INGEST_BUFFER_MAX_BYTES` | an eighth of the worker's memory limit (at least 128 MB; 1 GB without a limit) | All batches one worker holds unwritten, over every project and signal; past it the project holding the most is written first. Negative: no cap |
| `INGEST_MAX_ACK_PENDING` | `50000` (at least `1000`) | Unacked batches per shard consumer; a worker writes a shard's largest project buffer once half of them are held, so the cap never stalls a shard. `-1`: no cap (before 1.3.5) |
| `INGEST_CONSUMER_REPLICAS` | `0` (follow `JETSTREAM_REPLICAS`) | Replicas of each shard consumer's state. Leave it empty: NATS takes no other count than the streams', and since 1.3.9 a replica with a different one refuses to start. Before, its worker consumed nothing and the buffer filled up |
| `INGEST_COMPACT_JSON_MESSAGES` | `true` (`false` before 1.3.5) | Stores a JSON message (object or array) as sent instead of re-indented with sorted keys: about a quarter fewer message bytes in storage and on the brokers, and less CPU on the api replicas (workers re-indent it to take its pattern). The log detail view and log context show it indented, and its pattern hash is the indented form's, so patterns, pattern sampling rules and pattern alerts are unchanged. Stored text follows the sender's spacing and key order, so a `message contains` filter that copied the indented form (`"status": 500`) may no longer match new logs from a sender that writes `"status":500`. `false`: re-indent as before |
| `INGEST_COMPRESSION` | `auto` | `auto`: receivers compress batches (zstd) before publishing them, about a fifth of the size for typical logs, on every hop: to the brokers, between them, to the workers and to the api replicas that are searched. It starts once every worker and api replica has been able to read compressed batches for 10 minutes (pods added later start at once, since v1.3.10) and stops within seconds when an older one joins (`obzly_ingest_compression_active`, `obzly_ingest_published_bytes_total`). `off`: publish plain JSON. **Before going back to a version older than 1.3.9**, set `off` on every pod and wait at least 15 minutes, until `obzly_jetstream_stream_oldest_batch_age_seconds` is lower, for every stream, than the time since the change: older workers drop compressed batches they still find in the buffer. Not used with the in-process broker |
| `INGEST_LANES` | `auto` | `auto`: a project busier than half a worker gets more lanes (its batches spread over up to `INGEST_MAX_LANES` shards, so several workers write it) and fewer once it quietens ([design](INGEST_LANES.md)); needs `INGEST_SHARD_BALANCE=load`. `off`: every project on one shard |
| `INGEST_MAX_LANES` | `8` | Most lanes one project gets per signal (1 to 64) |
| `INGEST_METRIC_SAMPLES_PER_SECOND` | `200000` | Per-project rate limit on metric samples (OTLP and remote write), bursts of 5x; over it OTLP answers `429` / `RESOURCE_EXHAUSTED` and remote write `503`, with `Retry-After`. Negative turns it off. Logs use each project's own logs-per-second limit |
| `INGEST_SPANS_PER_SECOND` | `50000` | The same for spans |
| `INGEST_SHARD_BALANCE` | `load` | How workers share the ingest shards: `load` spreads each signal's weighted bytes per second across workers in proportion to their CPU, moving busy shards to the workers with room ([design](INGEST_SHARD_BALANCING.md)); `count` gives each worker an even number of shards per signal, as before |

## Queries and executors

| Variable | Default | |
| --- | --- | --- |
| `QUERY_MAX_SCAN_GB` | `100` | Most stored data one user query may read (GiB); over it the query is refused before reading. `0` off |
| `SEARCH_COUNT_TIMEOUT_SECONDS` | `30` | How long a log search may spend counting all its matches. Past it the page is returned without a total (Logs shows "not counted"), instead of the whole search timing out |
| `PROMETHEUS_API_TIMEOUT_SECONDS` | `30` | How long one call to the Prometheus-compatible read API (`/api/v1/metrics/<project>/api/v1/...`, e.g. a Grafana data source) may run; past it the call answers `503` with `errorType: timeout`. A call whose client disconnects stops at once (1 to 300) |
| `PROMETHEUS_API_CONCURRENCY` | `6` | Prometheus API calls one reader (a user, or a read-scoped API key) runs at once over all api replicas; more wait up to 15 s for a slot, then answer `429` |
| `PROMETHEUS_API_REPLICA_CONCURRENCY` | `16` | Prometheus API calls one api replica runs at once for all readers together; more wait up to 15 s, then answer `429` |
| `QUERY_JOB_TIMEOUT_SECONDS` | `600` | How long a long-running query (MCP `search_logs`, `query_logs_sql` and the slow insight tools, see [MCP_ASYNC_QUERIES.md](MCP_ASYNC_QUERIES.md)) may run |
| `QUERY_JOBS_PER_USER` | `5` | Long-running queries one user may have queued or running at once, over all api replicas; another start is refused (`429`) |
| `QUERY_JOB_CONCURRENCY` | `4` | Long-running queries one api replica runs at once; more wait as queued for up to 2 minutes |
| `QUERY_JOB_RESULT_TTL_MINUTES` | `30` | How long a long-running query's rows are kept (under `query-results/` in the object storage bucket, or on local disk without one). A bucket lifecycle rule deleting `query-results/` after a day is a good backstop |
| `QUERY_JOB_RESULT_MAX_MB` | `64` | Most rows one long-running query keeps (MiB, as written); past it the query stops with `truncated: true` |
| `QUERY_JOB_RESULTS_PER_USER_MB` | `512` | Most kept results one user may have (MiB, over all api replicas, until they expire or are cancelled); at it new long-running queries are refused (`429`) |
| `QUERY_JOB_RESULTS_TOTAL_MB` | `4096` | Most kept results on one api replica's data volume (MiB, local copies included); at it new long-running queries on that replica are refused (`503`) |
| `QUERY_JOB_ORPHAN_SECONDS` | `120` | A long-running query nobody has read since its start (the MCP client gave up during its first 20 s wait, so it never got the queryId) is stopped this long after its start (at least 30 s) |
| `MCP_ACTIVITY_RETENTION_DAYS` | `90` | MCP activity entries in the audit log (one per tool call, resource read or write) older than this are deleted once a day (1 to 3650) |
| `AUDIT_LOG_RETENTION_DAYS` | `365` | Every other audit log entry older than this is deleted once a day, 5000 rows per statement. `0` keeps them forever: set it (or a longer period) before upgrading to 1.3.5 if a compliance rule needs older entries, since the first run deletes everything past a year (0 to 36500) |
| `QUERY_MEMORY_FRACTION` | `0.6` | Share of the container's memory limit that SQL-mode queries (and the AI usage pages and web analytics, which use the same sandbox) may use at once, beside what the long-lived handles use. A query gets what is free up to its cap and spills past it; with under 256 MB free it waits up to 10 s, then answers `429`. `0` off. See [MEMORY_AND_SIZING.md](MEMORY_AND_SIZING.md) |
| `GOMEMLIMIT` | managed | Go's soft memory limit. Unset, Obzly keeps it at 90% of the container minus what DuckDB holds (at least a quarter of the container; a worker's is at most 45%, or three times `INGEST_BUFFER_MAX_BYTES`); setting it turns that off |
| `QUERIER_TOKEN` | empty | Shared by `api` and `querier` replicas: signs query fragments (executors refuse unsigned ones), authenticates the executors' result listener, and executors prove with it that they hold it (api replicas use no executor that doesn't, and run its share in-process; querier replicas from before v1.2.5 are not used until upgraded) |
| `QUERIER_GRPC_ADDR` | `:4319` | An executor's result listener - internal only |
| `QUERIER_ADVERTISE_ADDR` | hostname + port | How `api` replicas reach it (the pod IP on Kubernetes) |
| `QUERY_RESULTS_TLS_CERT_FILE`, `QUERY_RESULTS_TLS_KEY_FILE` | empty (plaintext) | On `querier` replicas: PEM certificate and key the result listener serves TLS 1.2+ with; set both or neither. Re-read when the files change |
| `QUERY_RESULTS_TLS_CA_FILE` | empty (system roots) | On `api` replicas: the CA that signed the executors' certificate. Setting it, `QUERY_RESULTS_TLS_SERVER_NAME` or the cert/key turns TLS on for fetching results; an `api` replica with TLS on can't fetch from a plaintext executor (it then runs the query itself), so switch both tiers together. Read at startup |
| `QUERY_RESULTS_TLS_SERVER_NAME` | the dialled host | On `api` replicas: the name the executors' certificate is verified against. Executors advertise `QUERIER_ADVERTISE_ADDR`, the pod IP on Kubernetes, so without this the certificate needs that IP as a SAN; set it to a DNS name the certificate covers (e.g. `obzly-querier.<namespace>.svc`) |
| `QUERIER_CONCURRENCY` | the container's CPU limit | Fragments an executor runs at once. The default is Go's `GOMAXPROCS`: the CPU limit rounded up (at least 2), or the node's cores without a limit (up to v1.3.4 it was always the node's cores) |
| `QUERIER_THREADS` | the container's CPU limit | The executor DuckDB's threads, shared by the fragments it runs (up to v1.3.4 DuckDB's own default, the node's cores) |
| `QUERIER_SPILL_MAX_SIZE` | `8GB` | Most disk one DuckDB query handle's spill files may use: the executor's, and on `api`/`worker` replicas each stream's querier and each SQL-mode query (they share the data volume with segments and JetStream); a query that needs more fails instead of filling the disk. Leftover spill files are removed at start |
| `COMPACTION_THREADS` | the container's CPU limit, at most 4 | DuckDB threads of a sorting compaction merge (L0 to L1) on `worker`/`all` replicas; cold merges and other compaction statements keep one thread each, as they run several at once (up to v1.3.4 every merge ran on one thread) |
| `SPILL_DISK_BUDGET` | `12GB`, or 1.5 times `QUERIER_SPILL_MAX_SIZE` when that is more | Most disk all DuckDB handles of one replica spill together. Each stops at `QUERIER_SPILL_MAX_SIZE`. A short-lived one (a SQL-mode query, a SQL panel, an MCP query result) reserves at most half of what is left, and all of them together about three quarters of the budget; the long-lived ones (searches, merges, the executor) share what isn't reserved, checked four times a second. With the budget used up a new spill still gets 256 MB. Up to v1.3.7 it covered the short-lived ones only |
| `QUERIER_WARM_HOURS` | `24` | On start, an executor downloads its share of this many hours of segments into its cache (up to half of `COLD_CACHE_MAX_SIZE_MB`), and from then on each segment it owns as it is uploaded; `0` turns both off |
| `QUERIER_WARM_WAIT_SECONDS` | `300` | An executor that starts while others are running (a rolling update) warms its share before it takes fragments or opens its results port, for at most this long, so the rollout waits for it while the others serve; `0` joins at once |
| `QUERY_CACHE_TTL_HOURS` | `24` | Histograms, dashboard logs panels (series, stats and top N; counts, sums, minimums, maximums and averages) and log alert rules with windows over an hour keep each finished hour in Valkey this long, so asking again only scans what changed (30 minutes when the range asked for ended 1 to 20 hours ago, as rows that arrived late may still be on their way to storage). Dashboards marked *Keep fast* have their finished hours computed every 10 minutes. `0` turns both off |
| `LOG_CONTEXT_DEFAULT_FIELDS` | | Comma-separated fields added to "Show logs around"'s default scope (the log's cluster, namespace, deployment/statefulset/daemonset/job, container and service), e.g. `team` |
| `QUERY_PARTIAL_DOWNLOADS` | `true` | Read only the columns a query needs from a large cold segment (ranged reads into a sparse cache file) instead of downloading it whole |
| `QUERY_SQL_STREAMING` | `true` | SQL mode, SQL panels and SQL alert rules read the window's files through a view, so aggregates stream instead of the window being copied into memory first, and only the columns the SQL names are loaded. `false` copies the window into a table first, as before 1.3.5 |
| `QUERY_SQL_DISTRIBUTED` | `true` | With `querier` replicas, a SQL-mode query that only counts, sums, takes minimums, maximums or averages (grouped by columns, with `WHERE`, `HAVING`, `ORDER BY` and `LIMIT`) runs as fragments on the queriers, and the api replica merges their partial results instead of reading the window itself. Anything else (joins, subqueries, `DISTINCT`, window functions, percentiles) runs in the sandbox as before. `false` always uses the sandbox |
| `QUERY_FRAGMENT_MAX_MB` | `512` | Most stored data (MiB) one query fragment reads: a querier's share of a larger window is cut into fragments of about this size (and at most 6 hours each), and a fragment that runs out of memory is retried as two halves. Dashboard percentiles over windows larger than this are merged from sketches (within 1%) and marked approximate |
| `QUERY_RESULT_CACHE` | `true` | SQL, span and metric dashboard panels and Prometheus API range queries, and Synthetics' uptime and p95 over the range, keep their result in Valkey for one step of their window (10 s to 5 min, a day's window 5 min), shared by every api replica: the same panel asked again within the step (another viewer, a refresh) is answered without running, and replicas asking at once run it once. Panels' windows are widened to that step. Dashboards marked *Keep fast* have these panels computed after every 5-minute step, for at most 2.5 minutes over all dashboards, the quickest first and identical ones once; a panel that fails or doesn't finish is left out for 10 minutes, then twice as long each time, up to 6 hours. `false` runs every request |
| `QUERY_PROJECT_CONCURRENCY` | `24` | Log searches, histograms and insights one project runs at once over all api replicas (beside 3 per user); more answer `429` (1 to 1000) |
| `QUERY_SQL_PROJECT_CONCURRENCY` | `8` | SQL-mode queries and SQL panels one project runs at once over all api replicas; more wait up to 15 s (panels 30 s), then answer `429` (1 to 1000) |
| `QUERY_CACHE_DELAY_SECONDS` | `300` | Partitions ending within this many seconds of now are never cached - rows still arrive for them |
| `METRICS_PARTIALS_1M_DAYS` | `7` | Days of 1-minute metric partials the workers build and keep, which answer PromQL at a 1 m step (Grafana's usual step over a day) without reading samples; they hold about half the samples' rows. Older hours keep the 5-minute partials (any step that is a multiple of 5 m) and are read from samples at a 1 m step. `0` builds none and drops existing ones. Set it on `worker` and `api` replicas alike |

## Alerting

| Variable | Default | |
| --- | --- | --- |
| `ALERT_EVAL_SHARDS` | `1` | Rule evaluation split this many ways, each under its own leader lock. Since 1.3.11 a worker keeps the locks it has until it stops or can't reach the brokers, so one worker may hold them all |
| `INVENTORY_RETENTION_DAYS` | `30` | Infrastructure inventory: an asset not seen for this many days is dropped (terminated pods and containers after 24 hours, deleted workloads after 7 days; a Job or CronJob run's pod once it succeeds, or a day after it failed) |
| `SYNTHETICS_SCREENSHOT_RETENTION_DAYS` | `14` | Browser monitors' screenshots older than this are deleted, hourly; a project also keeps at most its newest 2000 of failed runs and 2000 of passed ones (1 to 365) |
| `INCIDENT_SESSION_RETENTION_DAYS` | `90` | Correlated sessions (incidents) that ended longer ago than this are deleted once a day with their signals; one that began earlier but went on keeps its signals from within this time; the logs and spans they point at follow their own retention. `0` keeps them (0 to 36500) |
| `CLOUD_COST_RETENTION_DAYS` | `1900` | Cloud cost daily rows older than this are deleted once a day; the default covers the longest range Cost Explorer offers. `0` keeps them (0 to 36500) |
| `COST_ANOMALY_RETENTION_DAYS` | `90` | Cost anomalies older than this are deleted once a day; the Anomalies page shows the last 90 days. `0` keeps them (0 to 36500) |
| `POSTURE_RESOLVED_RETENTION_DAYS` | `90` | Posture findings resolved longer ago than this are deleted once a day with their history; open and suppressed findings stay. Posture Trends counts opened and resolved findings from them, so periods older than this undercount; raise it (or `0`, keep) to keep long trends exact (0 to 36500) |
| `POSTURE_SCORE_RETENTION_DAYS` | `1900` | Daily posture scores older than this are deleted once a day; the default covers the longest Trends range. `0` keeps them (0 to 36500) |
| `INVENTORY_MAX_ASSETS_PER_PROJECT` | `50000` | Infrastructure inventory: past this many assets in a project the least recently seen are dropped, with a warning in the worker log |
| `WEB_ANALYTICS_GEOIP_DB` | `/app/geoip/dbip-country-lite.mmdb` | Web analytics: the country database visitor IPs are looked up in. The image bundles DB-IP Lite (CC BY 4.0; the report shows "IP geolocation by DB-IP"); any GeoIP2-Country compatible `.mmdb` (e.g. your own MaxMind GeoLite2-Country) works. A missing or unreadable file only leaves the Countries panel empty |
| `AI_USAGE_ROLLUPS` | `true` | AI Observability: the Claude Code usage overview and the LLM overview read each closed hour of their range from an hourly rollup a worker builds (for projects whose AI pages were opened in the last 14 days; their last 31 days first, kept for the project's logs retention for Claude Code and traces retention for LLM calls), and only the rest of the range raw: the partial first hour, the open hour and hours not built yet. An hour whose data changed since it was built (late rows, a compaction merge) is read raw until it is rebuilt. Totals, tokens, cost, counts and distinct sessions, users and services are the same as raw; percentiles are exact while a stored hour has up to 1024 values per group and within 0.5% beyond. Ranges without a whole hour or with chart buckets that are not whole 5-minute multiples, and the agents view, sessions, events and slowest/failed calls lists, always read raw. `false` reads every range raw and stops the builder |
| `ALERT_EGRESS_ALLOWLIST` | empty | CIDRs webhooks, and Synthetics Tests run from the control plane, may reach although not public (in-network receivers). Cloud metadata and credential endpoints (`169.254.169.254`, `169.254.170.2`, `169.254.170.23`, `fd00:ec2::254`, `fd20:ce::254`, `168.63.129.16`, `100.100.100.200` and others, and names such as `metadata.google.internal`) stay refused even when the list covers them |
| `ALERT_EGRESS_DENYLIST` | empty | CIDRs webhooks and control-plane Synthetics Tests may never reach (e.g. the cluster's service range) |

Retention jobs run on one replica at a time (a Valkey lock) and delete in batches of 5000 rows, so a first run after an upgrade with a large backlog doesn't hold long locks.

The audit log's Action search uses a trigram index (`pg_trgm`). The 1.3.5 migration creates it when the extension is available and `audit_logs` holds under 2 million rows; on a bigger table, or where the migration's role can't create the extension, create it by hand outside a transaction (per million rows it takes about 5 s to build and 50 MB):

```sql
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_audit_logs_message_trgm ON audit_logs USING gin (message gin_trgm_ops);
```

### Email and notification channels

Both are set up in **Obzly settings**, not the environment:

- **Email (SMTP):** host, port, STARTTLS or implicit TLS (never plaintext), username, password
  (stored encrypted, never shown again) and From address. Used by email channels and to send
  invites. **Send test email** checks it. Saving with the password left empty keeps the stored one
  only while host, port, TLS mode and username stay the same: a new server needs the password
  typed again.
- **Notification channels** (Slack, webhook, PagerDuty, email) are defined once and made available
  to every project or chosen ones; alert rules pick from them.
- **Multi-site:** on a control plane both are central. Each Site fetches them every 5 minutes as a
  document signed with the assertion keys and sealed to the Site's own key, keeps the last copy if
  the control plane is unreachable, and shows them read-only. The control plane reads the Site's
  key from its `/api/v1/site/info` once and pins it; the Site signs each request with that key
  (an HMAC under the X25519 key it and the control plane share), so only it can fetch its
  document, and reports the version it applied, which drives the sync status. If a Site later
  serves a different key (restored, rebuilt, or something else answering at its address), nothing
  is sealed to it until an admin compares the fingerprint (shown on the Site's own Notification
  channels page) and clicks **Key changed - accept?**. Removing a Site and registering its ID
  again is root admin only and keeps the removed Site's key pinned, so the same check applies to
  whatever answers at the new address. **Move Site's own here** (Settings → Sites)
  takes over a Site's existing channels under the same ids, so its rules keep working, plus its
  relay if the control plane has none; an id that belongs to a central channel reaching other
  Sites is refused.
- **Severity:** every alert rule has one (Critical, High, Medium, Low; set in the rule editor). It
  picks the emoji, Slack's side-bar colour and PagerDuty's severity (Critical → critical, High →
  error, Medium → warning, Low → info). Managed rules set their own: Synthetics down Critical,
  degraded and certificate Medium; AI budgets and posture findings High (or the finding's or
  threshold's own severity); cloud posture not read Medium; cost anomalies and budgets Medium; commitments ending Low.
- **Message templates** (Obzly settings › Notifications & alerting › Message templates): an
  organisation default per channel kind (email subject and body, Slack text, PagerDuty summary,
  webhook JSON: Obzly's fixed `obzly.alert/1` body or your own JSON template, checked to render
  valid JSON when saved), plus an optional override per channel (its Message template action,
  where its **Use emoji** switch also lives). Templates are Go `text/template` with string helpers
  only (`upper`, `lower`, `title`, `trim`, `truncate`, `join`, `default`, `contains`, `hasPrefix`,
  `hasSuffix`, `label`), at most 16 KB, rendered within 2 seconds to at most 64 KB; `define`,
  `template` calls and ranging over a number are refused. Variables include `.Emoji`, `.Status`,
  `.Severity`, `.Rule.Name`, `.Rule.Description` (the rule's runbook), `.Summary`, `.Value`,
  `.Comparison`, `.Threshold`, `.Labels`/`.SortedLabels`, `.StartsAt`, `.Duration`,
  `.Project.Name`, `.Site.Name`, `.Source`, `.Link` and, on incident notifications, `.Incident`
  (services, signal counts, top impacted services; `.Incident.Monitor` is the monitor's name when a
  synthetic monitor failed, else empty). Every value is escaped for its channel
  (Slack's `& < >`, JSON for webhooks, control characters dropped for email and PagerDuty), so
  text from telemetry can't add a mention or link or break the JSON. Emoji: Critical firing
  📣❗🔥, High 📣❗🚨, Medium 📣 🔔⚠️, Low 🔔🔔👀, resolved ✅️, tests 🧪. A template that fails at
  send time never drops the notification: the built-in template is sent, the worker logs it, and
  the channel or template shows **template error** on the deployment that sends (a Site, or a
  standalone install). Every template change is audit-logged. On a control plane templates are
  central and reach the Sites with the channels; an enrolled Site shows them read-only.
- **Links:** `.Link` opens the alert's or incident's page. It uses `PUBLIC_URL`; on a Site enrolled
  in a control plane, the control plane's address (`CONTROL_PLANE_ISSUER`) with the Site selected.
  Without either it is empty (the built-in templates then leave the link out).
- **Incident notifications** (Incidents › gear icon, project owners and admins): notify chosen
  channels when an incident opens, and optionally when it ends, once it holds at least N error
  signals or N services (default 3 or 2), at a chosen severity (default High). An incident goes on
  while its services keep logging errors or failing spans, and sessions that share a service within 15
  minutes count as one, so each incident notifies once when it opens and once when it ends (15
  minutes without a new signal). A failing synthetic monitor is an incident of its own, named after the
  monitor, with its failed runs as signals; it ends after twice the monitor's interval plus 5 minutes
  (15 minutes to 6 hours) without a failed run. While Obzly is still catching up on a project's
  errors, their endings come later by as much. Signals that arrive after the ending notification
  open the incident again once they reach the thresholds. They go through the same outbox (retries,
  circuit breaker) and carry the labels `alertname=Incident`, `obzly_kind=incident` and
  `severity`, so a silence matching those mutes them; silences on other labels (a service's
  alerts) don't, as an incident spans services.
- **Upgrading from `ALERT_SMTP_*`:** on first start of v0.55.0 the variables are imported once (a
  control plane's as its central relay, a Site's as its own) and then ignored; remove them.

## Integrity audit

A sample of uploaded segments checked against object storage ([backup-restore runbook](runbooks/backup-restore.md#integrity-audit)).

| Variable | Default | |
| --- | --- | --- |
| `INTEGRITY_AUDIT_HOURS` | `168` | How often; negative turns it off. Runs only with object storage |
| `INTEGRITY_AUDIT_PERCENT` | `1` | Share of uploaded segments sampled (at least one) |
| `INTEGRITY_AUDIT_MAX_SAMPLES` | `500` | Cap per audit |

## Sign-in

SSO connectors (OIDC), SSO group mappings, MFA policy and SCIM tokens are configured in the UI,
not here.

| Variable | Default | |
| --- | --- | --- |
| `GITHUB_CLIENT_ID`, `GITHUB_CLIENT_SECRET` | empty | GitHub sign-in |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | empty | Google sign-in |
| `SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS` | `30` | Personal access tokens and MCP app connections of an account that can sign in only through SSO (no password, no GitHub/Google) stop working when its last SSO sign-in is older than this, so someone removed at the identity provider loses them as soon as their sessions. Signing in through SSO again brings personal tokens back; apps connect again. `0` turns it off. Other accounts are not affected |

Browser sessions: the web UI keeps a 15-minute access token in memory only and renews it with a
refresh token in an HttpOnly, `SameSite=Strict` cookie (`obzly_session`, path
`/api/v1/users/session`, `Secure` over HTTPS). A session lasts 30 days from sign-in; each renewal
replaces the cookie, and a replaced one presented again ends the whole session. Signing out,
**Sign out everywhere** (Profile), a password change and an email change end sessions on every
replica (the account cache holds them at most 5 seconds on other replicas). API clients that sign
in without the UI's `X-Obzly-Session: cookie` header still get a 30-day bearer token. A browser
signed in before this kept its token in localStorage; its first page load exchanges it once for a
cookie session.

Lockouts: 10 wrong passwords for an email from one IP, or 50 from one IP, lock sign-in for 15
minutes; wrong passwords for an email from many IPs only slow its sign-ins down, so a stranger
can't lock the owner out. 5 wrong MFA codes lock MFA for 10 minutes, then 30 minutes, 2 hours and
24 hours on repeats within a day (each in the audit log). Admins end both with **Clear lockouts**
in Users.

## Multi-site

Control plane side:

| Variable | Default | |
| --- | --- | --- |
| `CONTROL_PLANE_EGRESS_ALLOWLIST` | any public address | CIDRs it may call Sites at |
| `SITE_ALLOW_INSECURE_URLS` | `false` | Allow `http://` Site URLs (local Compose only) |
| `INGEST_RELAY_MAX_MB` | `8` | Largest OTLP export the ingest relay (`/ingest/<siteId>/v1/...`) forwards; bigger ones get `413` |
| `INGEST_RELAY_REQUESTS_PER_SECOND` | `200` | Relayed exports per second from one client address (burst twice that); over it, `429` with `Retry-After` |

Site side:

| Variable | Default | |
| --- | --- | --- |
| `CONTROL_PLANE_ISSUER` | empty (standalone) | The control plane's `PUBLIC_URL`; enables token exchange |
| `SITE_ID` | **required** with an issuer | The Site's slug in the control plane |
| `SITE_NAME` | `SITE_ID` | Display name |
| `CONTROL_PLANE_JWKS_URL` | `<issuer>/.well-known/jwks.json` | Where to fetch signing keys, e.g. over an internal address. The Site fetches its organization plan next to it (`…/api/v1/site-plans/<SITE_ID>`) every 5 minutes |
| `CONTROL_PLANE_LINK_BY_EMAIL` | `true` | Attach a central user to an existing local account with the same email - only a password-less one (e.g. an invite); an account with a password, SSO identity or GitHub/Google login, or the root admin, is refused |
| `CONTROL_PLANE_EGRESS_CIDRS` | empty | Accept token exchange only from these CIDRs |

## Roles

`SERVICE_MODE` picks what a process does; the same image runs every role.

| Mode | Runs | Notes |
| --- | --- | --- |
| `all` | everything in one process | The single-container install |
| `api` | UI, REST, OTLP ingest, query coordination | Stateless; any number behind a load balancer |
| `worker` | Parquet writes from the buffer, compaction, retention, quotas, uploads, alert evaluation and delivery, integrity audit | No HTTP |
| `broker` | NATS JetStream only | 3 (one per zone) or 1 |
| `querier` | Query executors with a segment cache | Stateless |
| `control-plane` | Central sign-in, organizations, SCIM, Site registry and proxy | No signal data |

Per-project settings (retention, sampling, promoted fields, quotas, rate limits) are set in the
UI or API, not here.

## Synthetics probe (`obzly-probe`)

The probe is a separate binary and image ([SYNTHETICS.md](SYNTHETICS.md)); it reads only these:

| Variable | Default | |
| --- | --- | --- |
| `OBZLY_CONTROL_PLANE_URL` | required | The control plane as the probe reaches it |
| `OBZLY_PROBE_TOKEN` | required | The probe group's token, shown once when the group was added or its token replaced (Synthetics → Probe groups). Every instance of a group uses the same token; a replaced token keeps working for 24 h unless it was revoked on replacing |
| `OBZLY_PROBE_INSTANCE` | the host name | This instance's name within its probe group (`[A-Za-z0-9._-]`, up to 128). Each monitor and cloud connection runs on one live instance; the Helm chart sets it to the pod name |
| `OBZLY_PROBE_DATA_DIR` | `/var/lib/obzly-probe` | Where the last config is cached (secrets included, mode 0600) so checks keep running while the control plane is unreachable, and each cloud connection's latest inventory (`cloud/<id>.json`) so a restart doesn't rediscover early |
| `OBZLY_PROBE_MAX_CONCURRENCY` | `256` | Checks run at once (each waits on the network, so a mass outage of slow timeouts still fits) |
| `OBZLY_PROBE_TASK_WAIT` | `25s` | Long-poll for editor Test runs (1 to 55 s); keep it under the read timeout of any proxy in front of the control plane (CloudFront's default is 30 s) |
| `OBZLY_PROBE_DENY_CIDRS` | empty | CIDRs checks may never reach; loopback, link-local and the cloud metadata and credential addresses (`169.254.169.254`, `169.254.170.2`, `169.254.170.23`, `fd00:ec2::254`, `fd20:ce::254`, `168.63.129.16`, `100.100.100.200`, `192.0.0.192` and others) are always refused, also inside NAT64, 6to4 or IPv4-compatible IPv6. Cloud connection scans don't go through this policy: they call the AWS and Azure APIs, and Azure's instance metadata for a managed identity |
| `OBZLY_PROBE_ENV_ALLOW` | empty | Comma-separated environment variable names (a trailing `*` is a prefix, e.g. `TEAM_A_*`) that monitors' `${env:NAME}` placeholders may read, besides names starting with `OBZLY_SECRET_`. `OBZLY_PROBE_*`, `AWS_*`, `AZURE_*` and `GOOGLE_*` are never read, even when listed; a placeholder naming anything else fails the run |
| `OBZLY_PROBE_HEALTH_ADDR` | off | e.g. `:8080` serves `/healthz`: 200 once the probe has a config and the control plane answered recently |
| `OBZLY_PROBE_CHROMIUM_URL` | unset | The DevTools address of a browser beside the probe, for [browser monitors](SYNTHETICS.md#browser-checks-v131), e.g. `http://127.0.0.1:9223`. Loopback only; the Helm chart and Compose file set it |
| `OBZLY_PROBE_CHROMIUM_PATH` | unset | Instead of a URL: a Chromium, Chrome or Edge installed on the probe's host, which it starts for each run. With neither, the probe has no browser and isn't given any browser monitors |
| `OBZLY_PROBE_BROWSER_CONCURRENCY` | `1` | Pages open at once (1 to 16), up to about 1 GiB of memory each |
| `OBZLY_PROBE_BROWSER_SANDBOX` | `on` | Chromium's own sandbox. It needs unprivileged user namespaces ([the sandbox](SYNTHETICS.md#the-sandbox)); without it the probe reports that its browser doesn't work. `off` runs pages without it, or accepts a browser at `OBZLY_PROBE_CHROMIUM_URL` that was started without it: only for pages you trust |

Values for a monitor's `${env:NAME}` placeholders that aren't stored on the monitor are read from
the probe's own environment.
