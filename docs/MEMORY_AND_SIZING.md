# Memory, pod sizing and large queries

How an Obzly replica uses memory, what protects it from being OOM-killed, the caveats, recommended
pod sizes, and what to do when users often run large queries.

## How a replica uses memory

A replica's memory is Go's heap plus a set of DuckDB databases ("handles"). Each handle has its own
`memory_limit` and spills to disk past it (up to `QUERIER_SPILL_MAX_SIZE` per handle and
`SPILL_DISK_BUDGET` over all of them, on the data volume):

| Handle | Where | Cap |
| --- | --- | --- |
| Search handles, one per signal (`querier_logs`, `querier_spans`, ...) | `api`, `all` | 40% of the container each |
| Search handles | `worker` | 1/16 of the container each, 256 to 512 MB; 64 MB for visitor data (`querier_rum`) and kept AI content (`querier_ai_content`), which a worker doesn't search |
| Executor | `querier` | 60% of the container |
| SQL mode, one per running query (`logs_sql_sandbox`); also the AI usage pages, web analytics and [RUM](RUM.md) reports | `api`, `all`; `worker` for web analytics and RUM summaries | the search cap (web analytics and RUM summaries: their own budgets), or less from the memory gate |
| Writer, tail mergers, token and trace filters, compactor | every storage replica | fixed: 1 GB (compactor), 384 MB, 256 MB |

The caps add up to more than the container, deliberately: handles rarely fill their caps at the same
time, and capping each one lower would make every query spill and slow down. At startup each replica
logs `DuckDB memory budget` with every cap. It is a warning only when the sum is over the container
limit and the memory gate (below) is off or set above `0.75`.

**A limit larger than the machine.** When the container's memory limit is more than the machine has,
the replica sizes everything here for the machine instead: its memory less a quarter, at most 4 GiB,
for the system and other pods (a 4 GiB machine counts as 3 GiB). It warns at startup, and Settings →
Health shows it under Memory.

**CPU.** On `api` and `all` replicas each search handle and each SQL-mode query runs on as many
threads as the CPU limit allows, less one from 3 CPU on, which leaves a CPU for the data the replica
receives: two threads with the chart's 2 CPU, three with 4 CPU. Without a CPU limit it is the machine's
cores less one. The SQL panels of a *Keep fast* pass always run on one thread. Give `api` more CPU
when SQL mode is slow.

The handle that can multiply is SQL mode's: each query opens a new DuckDB. Before 1.3.5 it
**copied the whole time window into it** before running the statement, so its memory followed the
window, not the query: in the lab a 30-minute window of about 6.5 million lines (3,600 lines per
second) took an API pod from 0.3 GB to 2.7 GB, about 350 bytes per line, before spilling. Before the
memory gate, one such query beside ingest traffic OOM-killed a 4 GiB API pod, and every request on it
failed. Since 1.3.5 (`QUERY_SQL_STREAMING`, default on) `logs` is a view over the window's files
that reads only the columns the SQL names, so a count or group-by streams through the window and
its memory follows the query (its groups, sorts and joins) instead. A streamed query that still
runs out of memory is run again over a copied table, which can spill. On 3.7 million synthetic lines
under a 1 GB limit, a group-by went from 1.2 GB and 1.4 s to 70 MB and 40 ms.

## What protects a replica

**The memory gate (`QUERY_MEMORY_FRACTION`, default `0.6`).** SQL-mode queries are admitted within
that share of the container:

- The long-lived handles count at what they actually use (re-read every 2 s), so ordinary searches,
  Volume, Patterns, the health map, traces and metrics are never held back.
- A new SQL-mode query gets what is free, up to its usual cap. When less than its cap is free it runs
  with less and spills more (slower, but the pod stays up).
- With less than 256 MB free it waits up to 10 s for other SQL queries to finish, then answers
  `429` (`TOO_MANY_CONCURRENT_QUERIES`, "try again in a moment"). One SQL query is always admitted
  when none is running.
- `QUERY_MEMORY_FRACTION=0` turns the gate off (every SQL query gets its full cap, as before).

**Go's soft memory limit.** Unless you set `GOMEMLIMIT` yourself, Obzly keeps it at 90% of the
container minus what DuckDB holds, and never below a quarter of the container. So Go collects garbage
harder exactly while DuckDB is busy. Since v1.3.11 "what DuckDB holds" is measured from the process (all
its memory outside Go), not only what DuckDB counts itself, which was several hundred MB less. A `worker`
also keeps Go under 45% of its container while DuckDB is idle (or three times `INGEST_BUFFER_MAX_BYTES`, if
that is more), so merges find their memory free when they start. Setting `GOMEMLIMIT` turns this off. A `broker` keeps it at
90% of its container: recovering a full ingest stream after a restart reads it block by block, and
without a limit Go let the heap reach twice what was live (in the lab all three brokers, 2 GiB each,
were OOM-killed on every restart with 5.6 GB pending).

**Freed memory goes back.** DuckDB hands memory it freed back to the system on background threads. Every
newly opened DuckDB database used to turn that off for the whole process, so workers kept 300 to 700 MB of
freed memory for minutes; since v1.3.11 it is turned on again every 2 seconds.

**Merges.** A merge may use a fifth of the container, 200 MB to 1 GB (1 GB always before v1.3.11, which could
not fit a 1 GiB pod). On pods under 5 GiB it also reads less at a time, writes smaller row groups below 3 GiB
and sorts on one thread below 2 GiB. A merge that needs more is tried on one thread, then in halves. Merges
of finished days run side by side: 4 from 5 GB, 2 from 2.5 GB, one at a time below that. A log or
span rollup that needs more is built in parts by time. While
the container has no room for one, a merge pass waits, at most 2 minutes, then runs anyway.

**Errors that say what to do.** A SQL-mode query that needs more memory than it can get even
spilling answers `422 QUERY_NEEDS_MORE_MEMORY` ("narrow the time range"). A mistake in the SQL
itself (an unknown column, a syntax error, a failed cast) answers `400` with the place in the statement
and how to fix it, never with the stored value. Neither is a `500` any more. A window over
`QUERY_MAX_SCAN_GB` answers `422` with a start time that would fit.

**Measured in the lab** (4 GiB `api` pod, a project ingesting 3,600 lines per second, 30-minute
SQL windows over cold segments):

| | No gate | Gate `0.75`, chunks read into memory | Gate `0.75`, chunks streamed | Gate `0.6`, chunks streamed (default) |
| --- | --- | --- | --- | --- |
| Queries at once | 1 | 3 | 3 | 3 |
| Outcome | pod OOM-killed | pod OOM-killed | 1 full, 1 reduced, 1 `429` | 1 full, 1 reduced, 1 `429` |
| Peak non-reclaimable memory | over 4 GiB | over 4 GiB | 3.9 GB | 3.2 GB |
| Peak Go heap | - | 1.7 GB | 0.5 GB | 0.5-0.75 GB |

Go's heap had been the hidden part: fetching only the needed columns of a large cold segment read
each column chunk (up to hundreds of MB) into memory, eight at a time per query. Those chunks now
stream straight into the cache file.

## Caveats

- **The gate covers SQL mode, not everything.** Search handles are bounded by their own caps, which
  are larger than an even share. A replica can still run out of memory when several search handles
  fill their caps at once beside Go; it is much less likely, and the startup budget line tells you
  how far over the container the caps are. Settings → Health warns when a replica really uses 90%.
- **Reduced SQL queries are slower.** Under memory pressure a SQL query runs with less memory and
  spills to the data volume. All handles of a replica spill at most `SPILL_DISK_BUDGET` (default
  `12GB`) together, and a query that needs more fails: watch `obzly_spill_disk_used_bytes` against
  `obzly_spill_disk_budget_bytes`.
- **The window is copied, then queried.** Filtering in the `WHERE` clause doesn't shrink what is
  copied: only the time range does. Copying may take up to 120 s and the statement itself 15 s;
  past that the query answers `408`.
- **Page cache counts in the pod's memory usage** but is reclaimed before an OOM kill. Watch the
  container's working set (`container_memory_working_set_bytes`), not `container_memory_usage_bytes`.
- **Requests below limits overcommit the node.** When pods' requests are far below their limits, a
  node can run out of memory while every pod is under its limit, and the kernel kills one anyway (the
  lab's k3s node did this at 8 GB). With requests equal to limits a pod only lands on a node that has
  the memory.
- **The AI usage pages and web analytics use the same sandbox,** admitted by the same gate (web
  analytics on the `worker`, against the worker's memory). Under contention they also answer `429`.
- **The newest rows are decoded in Go.** A query reaching the last minutes also reads the batches
  still in the brokers (the tail) and turns them into a file on the replica that serves it: 32 MB of
  pending payload at a time, in chunks of at most 8 MB on four writers, so about 150 MB of Go heap
  per signal at the peak, more on a replica that hasn't served a query since the project's last
  upload. Before the next release after v1.2.5 it read up to 256 MB at once and could OOM-kill a
  fresh `api` replica.

## Recommended pod sizes

The chart's defaults suit a small Site. Size up when Settings → Health warns about a replica's
memory, when `obzly_query_memory_admissions_total{outcome="reduced"}` or `"refused"` grows, or
when a pod is OOM-killed.

| Tier | Chart default (limit) | Frequent SQL mode or large windows | Notes |
| --- | --- | --- | --- |
| `api` | 2 GiB, 2 CPU | 4-8 GiB, 2-4 CPU, requests = limits | SQL mode runs on the `api` replica that receives the request; more memory buys bigger windows before spilling |
| `querier` | 2 GiB, 2 CPU | 4 GiB, 2-4 CPU | Runs search fragments; scale out with `querier.autoscaling` |
| `worker` | 3 GiB, 1 CPU | 4-6 GiB, 2+ CPU | Ingest, compaction, rollups and web analytics; at least 2 CPU for a busy project |
| `broker` | 4 GiB, 1 CPU request | 4 GiB or more, 1-2 CPU, requests = limits | Memory follows the ingest buffer and the streams' Raft logs, not queries: a broker replays its Raft logs into memory when it starts (keep `obzly_broker_raft_log_bytes` under a third of the limit, see [broker-memory.md](runbooks/broker-memory.md)). A starved broker misses heartbeats and stream leaders move while ingest stalls: give brokers Guaranteed QoS on busy nodes |

A rough guide for SQL mode with `QUERY_SQL_STREAMING=false`, or a query run again over a table:
about 350 bytes per line in the window before it spills. A one-hour window of a project ingesting
3,600 lines per second (13 million lines) needs about 4.5 GB to run without spilling: give `api`
8 GiB, or expect that query to spill and take longer. Streamed queries need far less for counts and
groups, but still read every file of the window, so long windows stay slower.

Give the data volume (`emptyDir.sizeLimit` or the PVC) room for the cache plus `SPILL_DISK_BUDGET`,
and prefer local NVMe for it. A pod can't see its `emptyDir`'s `sizeLimit` and is evicted for passing
it, so the chart sets `SCRATCH_DISK_LIMIT` to each pod's `dataSizeLimit` and the pod keeps to it. With
your own manifests, set it to the `sizeLimit` yourself. What the limit is split into:

| Tier | Chart default | Split |
| --- | --- | --- |
| `api` | `20Gi` | 7 GiB each of cache and spill files, 4 GiB of query results; `40Gi` fits the defaults of all three |
| `querier` | `28Gi` | the 16 GiB cache (`querier.cacheSizeMB`) and 8 GB of spill files; with less, the cache shrinks first |
| `worker` | `20Gi` | 10 GiB for segments being written, uploaded and merged, 5 GiB each of cache and spill files |

A `worker` merges files of up to 1 GB, and needs about twice that free for each of the three signals.
If its log says "A merge waits" again and again, raise `worker.dataSizeLimit`.

## When users often run large queries

- **Use the built-in views for counts over days.** Volume & noise, Patterns, the health map and
  dashboards read hourly and per-minute rollups and cached partitions; SQL mode reads raw logs.
- **Keep SQL windows short and aggregate.** Pick the range you need (the window is what is read),
  return counts and groups rather than rows (results are capped at 10,000 rows), and move repeated
  questions to a dashboard panel, whose finished hours are cached (`QUERY_CACHE_TTL_HOURS`).
- **Give SQL panels a filter.** A SQL panel's *Read only logs matching* filter loads only those logs
  into its table, instead of the project's whole range.
- **Mark busy dashboards Keep fast.** Their finished hours are computed every 10 minutes, so opening
  them over the last day reads only the current hour. Each kept panel holds about a day of hourly
  results in Valkey: a top N over a high-cardinality field (client IPs, URIs) up to 20,000 groups an
  hour, so watch Valkey memory when many dashboards are kept fast. SQL, span and metric panels are
  computed every 5 minutes for at most 2.5 minutes, the quickest first; one that takes longer runs
  when someone opens it (`obzly_dashboard_warm_panels_total{result="skipped"}`). A filter
  on a slow SQL panel can make it fit.
- **Give `api` replicas the memory, with requests equal to limits,** on nodes with headroom, and
  scale out with `api.autoscaling`: each replica has its own gate, so more replicas run more SQL
  queries at once.
- **Cap the scan:** `QUERY_MAX_SCAN_GB` refuses a query over that much stored data before it reads
  anything.
- **Watch the gate:**
  - `obzly_query_memory_admissions_total{outcome}`: `full` is healthy; a growing share of `reduced`
    means SQL queries spill (add memory); any `refused` means users got a `429`.
  - `obzly_query_memory_sandbox_bytes` and `obzly_duckdb_memory_bytes{handle="logs_sql_sandbox"}`:
    what SQL mode holds now.
  - `obzly_duckdb_memory_bytes` by handle and `go_memstats_heap_inuse_bytes`: where the rest goes.
- **Watch for DuckDB crashes:** `obzly_duckdb_reopened_total{handle}` counts databases replaced after
  an internal DuckDB error. Obzly recovers by itself; if it keeps rising, one query keeps breaking
  DuckDB. The log line "DuckDB invalidated a database" has the original error.
- **Tune `QUERY_MEMORY_FRACTION`** only with those numbers. DuckDB overshoots its memory limits by
  about 10% and Go needs about 0.5 GB on a busy `api` replica, so the default leaves room for both.
  Raise it towards `0.7` on large pods (8 GiB and up) whose Go heap stays small when SQL queries
  are often reduced; lower it when a replica is still OOM-killed.
