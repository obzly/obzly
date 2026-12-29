# Long-running MCP queries

Status: agreed 2026-12-02, building for v1.2.5. Extended 2026-12-03 to every slow tool, with
de-duplication, orphan cancel, short ids and progress notifications (all in v1.2.5).

## Why

An MCP tool call has to answer within one HTTP request, and every hop on the way has a limit:

- the tool's own 175 s timeout;
- the Site's 170 s query deadline;
- the control plane proxy's 180 s;
- on some installs, a CDN or load balancer in front of the control plane, which can be as short
  as 60 s.

Large projects hit these limits:

- A log search over a busy day can need longer than any of them.
- When a call times out, the agent gets an error with no results and usually repeats the same call,
  which fails the same way. One production user saw this as searches "hanging" for 15-20 minutes:
  a loop of 170 s timeouts.
- Agents also can't work with more than a page of rows (`search_logs` returns at most 200,
  `query_logs_sql` 200 of its 10,000), so questions over many rows turn into many slow calls.

Goal: an agent can run a query that takes minutes and fetch the result in pieces. It can also run
further SQL over a large result without scanning the logs again. Quick queries keep answering in
one call, as they do today.

## What the agent sees

`search_logs` and `query_logs_sql` keep their arguments. So do the other tools that can run long,
which are jobs too (see "Insight jobs"): `log_patterns`, `log_pattern_trends`, `explain_logs`,
`log_volume`, `log_health_map`, `trace_summary`, `service_errors`, `service_map`, `query_metrics` and
`web_analytics_report`.

- **Quick queries:** each call starts the query and waits up to 20 s (45 s for a client that shows
  progress, see below). A query that finishes in time answers exactly as today.
- **Slower queries:** the call returns a handle instead of failing:

  ```json
  {
    "status": "running",
    "queryId": "q_7Hk2Lm9Qx3Za",
    "progress": { "phase": "searching", "searchedThrough": "2026-12-01T14:00:00Z", "rows": 3120 },
    "retryAfterSeconds": 10,
    "note": "Still running. Call get_query_result with this queryId in about 10 s; don't start the same query again."
  }
  ```

Three new read-only tools:

| Tool | What it does |
| --- | --- |
| `get_query_result(queryId, cursor?, limit?)` | Waits up to 20 s (45 s with progress) for the query to finish. Then returns one of: <br>• its status and progress, if it is still running; <br>• a page of rows with a `nextCursor`, once a search or SQL query is done; <br>• any other tool's result, as that tool returns it; <br>• the error, if it failed. <br>Pages read the stored result, not the logs. |
| `query_result_sql(queryId, sql)` | Runs a read-only DuckDB `SELECT` over the finished result as table `result`: counts, group-bys, top-N, joins with `generate_series`. Results are capped like `query_logs_sql`. It sees only the kept rows: totals of a result that was cut need a new `query_logs_sql`. |
| `cancel_query(queryId)` | Stops a running query and deletes its result. |

Large results are the point of these tools, so a query started through MCP may collect more rows
than one page:

- `search_logs` gains `maxRows`: default 200 (today's page), up to 100,000.
- `query_logs_sql` returns up to 100,000 rows into the result. Its first page is still 200 rows.

Paging uses the existing opaque cursor. `query_result_sql` lets an agent pull 50,000 error lines
once and then ask several questions of them, each answered in milliseconds.

The `queryId` is short and opaque: `q_` and 12 random characters (models copy long strings badly).
It names a handle kept in the MCP server's Valkey for its user (`mcp:query:<user>:<id>`, until the
job's result expires): the Site, project, job, kind, and what the tool needs to render the result
(window, order, fields, its arguments). So a poll through the control plane reaches the right Site
without a `site` argument. Another user's id resolves to nothing, and ownership is still checked on the
Site, so the id grants nothing by itself. A cursor into kept rows is the queryId and the next row,
`q_7Hk2Lm9Qx3Za.200`; `search_logs` checks that a cursor's call repeats the search it came from.

The first form, `q_` plus base64url JSON of the handle, is still read for one release, and issued
when Valkey can't keep a handle.

**Progress:** a client that sends a `progressToken` with the call gets `notifications/progress`
while the tool waits: the wait is split into polls of 4 s, each after one notification
("running (searching), 3120 rows found, searched through 2026-12-01T14:00:00Z"). Such a call is
answered as an SSE stream, since a JSON response can't carry notifications; every other call stays
a single JSON response. Its messages show that the call is alive, so it waits up to 45 s in all, still
under the common 60 s client limit. If a poll fails on the Site's side (5xx, for example while it
restarts), the answer is the last known state with the queryId, not the error.

## Search no longer fails on its total count

This is the fix for the production case. It applies to every search, whether it is a job or not.

Today `search_logs` always asks for the total number of matches and counts it before reading a
page, with its own 170 s. A count that times out fails the whole call, even though the page
would have been quick.

After this change:

- **MCP doesn't count unless asked:** a new `countTotal` argument, default `false`. `totalMatches`
  is `null` with "not counted", and `hasMore` says whether another page exists.
- **A count that runs out of time is skipped:** after 30 s (`SEARCH_COUNT_TIMEOUT_SECONDS`), the
  page comes back with "total not counted", the way an over-budget count already does. The Logs
  page in the browser gets this too.

## Insight jobs

The other slow tools are jobs of a *document kind*. The Site runs the same service call as the
tool's REST route, under the job's deadline instead of the request's, and keeps its JSON answer as
one document (`query-results/<project>/<job>.json`, at most 16 MiB and `QUERY_JOB_RESULT_MAX_MB`)
next to the row results, with the same quota, expiry and cleanup.

| Tool | Kind | Route it replaces |
| --- | --- | --- |
| `log_patterns` | `patterns` | `POST /logs/query/patterns/{project}` |
| `log_pattern_trends` | `pattern_trends` | `POST /logs/query/pattern-trends/{project}` |
| `explain_logs` | `explain` | `POST /logs/query/explain/{project}` |
| `log_volume` | `volume` | `POST /logs/query/volume/{project}` |
| `log_health_map` | `health_map` | `POST /logs/query/health-map/{project}` |
| `trace_summary` | `trace_summary` | `POST /traces/query/summary/{project}` |
| `service_errors` | `service_errors` | `POST /traces/query/service-errors/{project}` |
| `service_map` | `service_map` | `GET /service-map/{project}` (request `{from, to}`) |
| `query_metrics` | `promql` | `POST /metrics/query/promql/{project}` |
| `web_analytics_report` | `web_analytics` | `GET /projects/{project}/web-analytics/report` (request `{from, to, sources, host}`) |

- The job's `request` is the route's body. A done job's state carries the answer as `result`.
- The tool renders it exactly as before, inline or later through `get_query_result`.
- `query_result_sql` refuses a document (400).
- A log insight run by a job takes none of the user's 3 log query slots.
- The browser keeps calling the routes synchronously; nothing changes there.
- A Site without the kind (404, or 400 naming the kind) gets the route called directly, as before.

Not jobs: `monitor_status` (one PromQL call per destination Site), `query_dashboard_panel`,
`get_trace`, the `rum_*` tools (summaries, or raw events of one web app read for at most 30 s) and
the list tools. They stay one request.

## The same query twice

Agents repeat a call that seemed slow, and a client that times out during the 20 s wait never gets
the queryId. So a start is de-duplicated on the Site:

- A job is keyed by a hash of (user, project, kind, key). The MCP tool sends the key: the tool and
  its arguments as given, so `since: 1h` stays relative. Without a key, the request itself is the key.
- A start while the job for that key is queued or running returns that job (`reused: true`), on any
  replica, and the MCP tool returns the queryId it already handed out.
- A finished job is reused for `reuseSeconds`: the whole result TTL for a window that ended over a
  minute ago, 60 s for one ending now. Failed and cancelled jobs are never reused.
- The key is claimed atomically in Valkey (`queryjobs:dedup:<hash>`), so two parallel identical
  starts make one job.

**Orphans:** a job whose start answer never reached its caller, and that nobody has polled, is
stopped `QUERY_JOB_ORPHAN_SECONDS` (default 120) after its start, as failed: "nobody read this query
within 120 s of its start". An answer delivered, or any poll, marks the job read
(`queryjob:<id>:seen`). A repeated start re-attaches through de-duplication and counts as a read.

## Abandoned calls and query slots

- **Disconnects:** the Go SDK ties a tool call to its HTTP request only on protocol 2026-07-28.
  Every tool call is now cancelled when its HTTP request ends, whatever the protocol, so a client
  that gives up (or a CDN that cuts the connection) stops the query and frees its slot at once.
- **Parallel calls:** the 3 log query slots per user stay fail-fast for the browser. On the MCP path
  a call refused for a slot (`TOO_MANY_CONCURRENT_QUERIES`) is retried for up to 10 s, then fails
  with "retry in a few seconds, or run these tools one at a time". Jobs don't use these slots.
- **Refused starts:** a start refused because the user has `QUERY_JOBS_PER_USER` jobs queued or running
  (`TOO_MANY_QUERY_JOBS`) is retried for up to 10 s too. On a control plane, one refused by a Site
  server that is restarting (`SERVER_RESTARTING`) is retried for up to 5 s, to reach another replica.
  Full kept results (`QUERY_RESULT_QUOTA`) are answered at once. Nothing is recorded for a refused
  start, so repeating it is safe; an older Site sends no code and is never asked twice.

## On the Site: query jobs

A new Site-side feature, `logs/queryjobs`. MCP is its first user. SQL mode in the browser can use it
later; it's not part of this release.

### API

All routes are under `/api/v1/logs/query/jobs/{project}`. They pass through the control plane's
existing `/logs/query` proxy rule and are added to the MCP allowlist.

| Route | Request | Answer |
| --- | --- | --- |
| `POST` | `{kind, search \| sql \| request, maxRows, waitSeconds, limit, dedupKey, reuseSeconds}` | the job's state (below), after waiting up to `waitSeconds` (at most 20) |
| `GET /{job}?cursor=&limit=&waitSeconds=` | | the state, plus a page of rows once the job is done |
| `POST /{job}/sql` | `{sql}` | the SQL result over the stored rows |
| `DELETE /{job}` | | cancels the job and deletes its result |

**State:**

- `id`, `kind`
- `status`: `queued` / `running` / `done` / `failed` / `cancelled`
- `progress`
- `rows`, `truncated`
- `error`
- `createdAt`, `expiresAt`
- `result` (a done document job), `reused` (a start that returned an existing job)

### Running a job

**Who runs it:** the api replica that received the `POST`. It runs the same querier code as today,
under a context of its own instead of the request's:

- a deadline of `QUERY_JOB_TIMEOUT_SECONDS` (default 600);
- the scan budget (`QUERY_MAX_SCAN_GB`) and the memory gate, as for any query;
- for SQL, a statement limit of 300 s instead of 60 s.

Every step may use the job's whole time: the query fragments on queriers (170 s otherwise, sent
with each fragment so the querier keeps to it) and building the SQL table (120 s otherwise). A
search stops 15 s before the deadline and keeps what it found (`truncated: true`). Only a job whose
own deadline passed reports "ran past its 600 s limit"; any other timeout says a step timed out,
and the cause is in the api log ("Query job failed").

Files a query has resolved stay in the replica's segment cache until the query ends: a 6-hour SQL
table on the lab needed more than the whole 2 GB cache, and the 10-minute eviction pass deleted
files the table hadn't read yet.

**Search jobs:**

- They walk the window newest first, as the page search does.
- They write matching rows to the result until `maxRows`, then stop with `truncated: true`.
- Progress is the time searched through and the rows found so far.

**SQL jobs:**

- Same sandbox as SQL mode: single `SELECT`, no external access, the project's "logs" table
  only.
- Progress is `loading` (building the table) then `running`.

**Limits:**

- At most 5 queued or running jobs per user (`QUERY_JOBS_PER_USER`), over all replicas, counted
  atomically in Valkey when the job starts. Another start is refused with 429 instead of waiting.
  Jobs have their own per-user count, so
  they don't take the 3 query slots the browser and quick MCP calls use.
- At most 4 per replica (`QUERY_JOB_CONCURRENCY`).
- A job over the replica limit waits as `queued` for up to 2 minutes, instead of failing with 429.
- When the memory gate is busy, the job waits as `queued` too.
- A job keeps at most `QUERY_JOB_RESULT_MAX_MB` (64 MiB) of rows. A SQL job's rows are counted as
  they are read, so a few very wide values can't fill the api pod's memory; any value over 1 MB is
  cut. Past the budget the job ends `done` with `truncated: true`: a search reports how far it got
  (`searchedThrough`), without a `continueCursor`.
- Kept results count against their user until they expire or are cancelled: at
  `QUERY_JOB_RESULTS_PER_USER_MB` (512 MiB) a new job is refused with 429. One replica refuses new
  jobs with 503 while its result directory holds `QUERY_JOB_RESULTS_TOTAL_MB` (4 GiB).

**State storage:**

- Each job's state is a Valkey key, `queryjob:<id>`, with a 30-minute TTL.
- The running replica updates it at every progress step, and at least every 5 s as a heartbeat,
  while the job waits, runs and saves its rows (a save can outlast the job's own deadline).
- A poll that finds the heartbeat more than 30 s old reports `failed`: "the server running this
  query stopped; run it again".

**Cancelling:** `DELETE` sets the state to `cancelled`. The running replica checks for it at each
heartbeat and cancels its context, which already stops queries on queriers over NATS.

### Results

A finished job's rows are one Parquet file. It is written with DuckDB `COPY` and has the result's
own columns: search rows as `timestamp, level, message, fields…`, SQL rows as selected.

**Where the file goes:**

- **With object storage:** `query-results/<project>/<job>.parquet` in the Site's bucket.
  - Any api replica can read it.
  - The upload runs after the job is reported done, so the answer doesn't wait for object
    storage. Until it ends, another replica asked for the result waits for it (up to 30 s, then
    503 "still being saved"); a failed upload leaves the result on the replica that ran the job
    (410 elsewhere).
  - Reconcile and the orphan check list only stream prefixes, so they never see it.
- **Without object storage:** the replica's data directory. A single-replica install has only that
  one, so that's enough.

**Reading:**

- The replica that ran a job keeps its first rows (up to 1,000 rows or 1 MiB) in memory for 2
  minutes: the answer that waited for the job, and the next pages, come from there.
- Other pages and `query_result_sql` read the file, or the cached local copy if this replica
  already downloaded it. Object storage is read at most once per replica.
- A wait for a job running on the same replica ends as soon as the job does; a job on another
  replica is checked every 500 ms.
- They hold no query slot: they are bounded by the result's size, at most 100,000 rows, about
  50-200 MB.

**Expiry:**

- Results expire after `QUERY_JOB_RESULT_TTL_MINUTES` (default 30).
- A leader-locked task deletes expired files every 5 minutes, and a replica removes its local
  copies on startup.
- We recommend a bucket lifecycle rule on `query-results/` (1 day) as a backstop.

### Access and safety

- **Ownership:** only the user who started a job can read, query or cancel it. Each read also
  checks project access again, so a user removed from the project loses access to their results.
- **Ids:** 128 random bits.
- **The data itself:**
  - Results are log rows the user could already read through search.
  - They never leave the Site, and sit in the same bucket as the logs they came from.
  - Results expire after 30 minutes; logs follow the project's retention.
- **SQL over results:** the same validation and sandbox as SQL mode.
  - The file is loaded into a temp table before external access is switched off.
  - The statement limit is 60 s; the 10,000-row and 16 MB caps apply, and MCP returns pages of 200.
  - The statement may read only table `result` (and its own CTEs): catalog views such as
    `pg_settings` are refused, as in SQL mode.
- **Rate limits:** polls count against the existing MCP per-user rate limit.
  - `retryAfterSeconds` grows as 2, 5, 10, then 15 s.
  - Because `get_query_result` waits up to 20 s itself (45 s with progress), a 3-minute query takes about 9
    calls (4 with progress).
- **Audit:** every MCP tool call and resource read writes an audit log entry (the user's own audit
  log and the global one): tool, token or app, site and project, a SHA-256 digest of the arguments
  (never their values), the result's size and the outcome.

### Restarts and rollouts

A job lives in its api replica's process.

- On `SIGTERM` the replica stops taking new jobs: its readiness probe fails, so new `POST`s go to
  other replicas.
- Running jobs continue during the shutdown grace already given to requests
  (`SHUTDOWN_REQUEST_GRACE_SECONDS`, default 180).
- Jobs still running when the grace ends are marked `failed`: "interrupted by a server restart; run
  it again".

Resuming a job on another replica is left for later (see below): an agent can simply run the query
again.

## What changes where

- **Site:**
  - `logs/queryjobs`: service, controller, Valkey state, result store and cleanup task.
  - Querier hooks: search into a result writer with progress; SQL into a file. The count fix.
- **MCP:**
  - `search_logs` and `query_logs_sql` start jobs and wait for them (20 s, 45 s with progress).
  - The three new tools, with their output schemas.
  - The tool descriptions explain polling, and that a timed-out query must be narrowed rather than
    repeated.
- **Control plane:** nothing new. Jobs are Site routes behind the existing proxy rule.
- **Config:** `QUERY_JOB_TIMEOUT_SECONDS`, `QUERY_JOBS_PER_USER`, `QUERY_JOB_CONCURRENCY`, `QUERY_JOB_RESULT_TTL_MINUTES`,
  `QUERY_JOB_ORPHAN_SECONDS`, `SEARCH_COUNT_TIMEOUT_SECONDS`. The chart passes them through; the defaults need nothing set.
- **Demo:** no UI change in this release, so no demo handlers.

## Tests

- **Jobs over HTTP**, against real Postgres, Valkey and MinIO:
  - start, then poll to done, then page through every row with no duplicates and none missing;
  - `query_result_sql` over the result;
  - cancel;
  - expiry and cleanup;
  - another user gets 404;
  - a user removed from the project gets 403;
  - a stale heartbeat reports `failed`;
  - a poll served by a second "replica" (another service instance sharing Valkey and the bucket);
  - the queue limits.
- **MCP:**
  - a quick query answers inline;
  - a slow one returns a `queryId` and finishes through `get_query_result`;
  - the cursor survives;
  - a cursor from another job is refused;
  - `countTotal` is off by default;
  - short queryIds and cursors, another user's id is unknown, a repeated start re-attaches;
  - an insight that runs past 20 s finishes through `get_query_result`; a Site without the kind gets
    the route;
  - progress notifications with a `progressToken`;
  - a client on 2025-06-18 or 2025-11-25 that cancels stops the query;
  - parallel calls wait for a log query slot.
- **De-duplication and orphans** over HTTP: the same request on another replica returns the job;
  a finished one only within `reuseSeconds`; a cancelled one starts again; a job nobody read is
  stopped.
- **The count fix:** a count that runs out of time still returns the page.
- **Chaos lab:** a rollout during long jobs. Jobs still running at the end of the grace are failed
  cleanly, never left `running`.

## Later, not in this release

- The browser's SQL mode on jobs, with a progress bar and cancel.
- Resumable jobs: a search runs as time chunks recorded in the job state, so a restart loses only
  the chunk in progress.
- MCP's own tasks extension, once clients support it. The Go SDK has no tasks yet, and the spec
  moved them into an extension in 2026-07-28. The tool-based design works with every client today.
- Estimating a query before running it (segments and GB planned from the catalog), so an agent can
  narrow the window before starting.
