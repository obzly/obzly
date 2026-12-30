# Upgrade

Releases roll forward one version at a time and may roll back one. Settings > Upgrade status (or
`GET /api/v1/system/upgrade-status`, admins) says whether it's safe to deploy the next version.

## Before

Open Upgrade status on each Site and the control plane. **Safe to upgrade** needs no blockers:

- **Schema pending:** migrations still running - wait.
- **Schema ahead by two or more releases:** this binary is older than the database by more than
  the supported boundary - deploy a newer version, don't roll back further. One release ahead is
  only a warning: a rollout in progress or a supported rollback. Each release records itself after
  migrating (`schema_releases`), which is how older binaries can tell.
- **Segments still being rewritten** to the current format, or **not yet uploaded** to object
  storage: wait for the worker; the counts fall on their own.

Warnings don't block: segments the rewrite skipped (unreadable - see the worker log), an ingest
buffer whose oldest batch waited over 15 minutes (workers are behind; the buffer is durable),
broker replicas behind (roll brokers one at a time), a failed integrity audit (run `reconcile`).

## Releases that need action

- **v0.41.0** - uploads carry object tags (for bucket lifecycle rules). On AWS S3 the role or
  user Obzly uploads with needs `s3:PutObjectTagging` on the bucket, else uploads fail and segments
  stay only on local disk (Upgrade status: segments not yet uploaded). Add it before upgrading.
- **v0.47.0** - first release published for `linux/amd64` as well as `linux/arm64`.
- **v0.50.0** (streamed, partitioned search) - multi-site: the control plane now waits 180 s for a
  Site and a Site's search deadline is 170 s, so set the idle timeout of the load balancers in
  front of both to at least 180 s (AWS ALB:
  `alb.ingress.kubernetes.io/load-balancer-attributes: idle_timeout.timeout_seconds=180`), else a
  slow search still ends in a 504 at 60 s. Upgrade the control plane too: older ones wait 60 s.
- **v0.55.0** (Synthetics, Infrastructure, shared notification channels and email, fixes) - upgrade
  Sites and the control plane; both run new migrations.
  - **Infrastructure** (every user; on a control plane across the Sites they can reach): an
    inventory of clusters, nodes, hosts, workloads, pods, containers and services with health,
    lifecycle and changes, built every 5 minutes on each Site from data the agents already send -
    see [INFRASTRUCTURE.md](../INFRASTRUCTURE.md). Nothing to set up; `INVENTORY_RETENTION_DAYS`
    (30) sets how long a gone asset is kept.
  - **Email and channels move to Obzly settings.** `ALERT_SMTP_*` is imported once on first start
    (the control plane's as the central relay, a Site's as its own) and then ignored; remove it from
    your environment, Helm values or configmaps. Channels are now defined in Settings and shared:
    existing project channels keep their ids, scoped to their project, so rules keep working. On a
    control plane, Settings → Sites → **Move Site's own here** takes a Site's channels over. Sites
    fetch the control plane's channels and relay every 5 minutes.
  - **Synthetics** (control plane): add a destination (a Site project and its ingest key), a probe,
    then monitors - see [SYNTHETICS.md](../SYNTHETICS.md). Probes are a separate image
    (`ghcr.io/obzly/obzly-probe`, distroless), Linux binaries with an `install.sh` attached to each
    release, and the `deploy/helm/obzly-probe` chart.
  - **Kubernetes onboarding manifest:** re-apply it from Data Sources. The collector now keeps file
    offsets in `/var/lib/otelcol` on the node (a small busybox init container makes it writable),
    so a restart neither skips nor re-sends lines. Pod metrics now carry their workload's name
    (Deployment, StatefulSet, ...), so each pod and container series starts afresh once after
    re-applying (dashboards are unaffected). A new one-replica **cluster agent** (read-only RBAC,
    on by default) adds pod phase, restarts, replica counts and node readiness, which
    Infrastructure's health uses. Set a cluster name when one project has several clusters.
  - **Helm chart 0.2.0:** pods get `fsGroup: 1000` by default (new broker and querier volumes are
    writable without overrides) and the api tier requests 500m CPU (the HPA flapped at 250m).
  - Queriers: leftover spill files are removed at start and spills are capped at
    `QUERIER_SPILL_MAX_SIZE` (8GB). A search whose executor disappears (a Spot interruption) is
    retried on another one within seconds instead of failing after 170 s.
  - Every role now waits up to 3 minutes for Valkey at start (and exits after that) instead of
    crashing, and a Valkey or database outage answers 503 to signed-in users instead of signing them
    out.
  - Users page: Last login and Last active columns. Lost the root admin's bootstrap token? Run
    `/app/main --reset-bootstrap-token` (only while that admin has no password).
- **v0.54.0** (fixes for v0.53.0, Find in logs around a result) - upgrade the Sites and the
  control plane (the UI changes are in the control plane; the first two fixes and 1000 lines of
  context are in the Sites).
  - Logs no longer go missing from searches for ~35 minutes at a time: a compaction pass's
    per-minute-count backfill ran before the pass uploaded its merges, so merged logs sat only on
    the worker's disk while it downloaded cold segments. Merges are now uploaded first and the
    backfill starts no new segment after a minute. Nothing was lost.
  - Dashboards with label filters (e.g. K8S Cluster Overview) load in about a second again: a
    filter's values (no time range) came from scanning every metrics segment, ~5 s each, slowing
    the panels beside them to ~15 s. They now come from the label index, so a value seen only
    before the index existed (v0.40.0) is no longer offered.
  - Logs page: "What changed?" is now "Anomalies" (drawer: "Log anomalies") and "Deploys" is "K8s
    Rollouts", off until turned on; rollout markers no longer take the pointer (the bar tooltip
    lists them), so click and drag to zoom work over them. Reset no longer leaves "Custom Range"
    without dates (which failed with "timeRange is required for pagination consistency" and left
    the sidebar loading), and its icon is an undo arrow.
  - Logs around a result: 200, 500 and 1000 lines each side (the Site serves up to 1000), and
    Find, which highlights a text in the loaded logs and steps through the matches.
- **v0.53.0** (stored patterns, per-minute counts, streamed panels, "what changed?", pattern
  alerts, deploy markers, column-only cold reads) - upgrade Sites before (or with) the control plane
  UI: the Logs page calls new Site routes (`/logs/query/changes`, `/logs/query/deploys`,
  `/projects/dashboards/{id}/query/stream`; panels fall back to the one-shot query on an older
  Site). Migrations add the `logs_1m` catalog partition and allow `log_patterns` alert rules.
  `QUERY_PARTIAL_DOWNLOADS` (default on) reads only the needed columns of large cold segments.
  Workers then build per-minute counts for compacted logs segments, up to 10 per project per
  compaction pass, downloading older segments one at a time (they're removed again after); the
  histogram gets faster as they fill in. Pattern hashes now cover a message's first 1,024
  characters: a longer message whose start matches another's now shares its pattern.
- **v0.52.1** (log context scope) - "Show logs around" now defaults to the log's workload (its
  deployment's replicas, not one pod; `host_name` only outside Kubernetes). Narrow to one replica
  with "+ Field" → `k8s_pod_name`. A Site still on v0.51.x shows "upgrade the Site" instead of
  "not found".
- **v0.52.0** (log context) - "Show logs around" calls the new `POST /logs/query/context` on the
  Site, so upgrade Sites before (or with) the control plane UI. Optional:
  `LOG_CONTEXT_DEFAULT_FIELDS` adds fields to the default scope.
- **v0.51.2** (sampled facets) - the Logs page's field facets call the new `POST
  /logs/query/field-values` on the Site, so upgrade Sites before (or with) the control plane UI.
  Time presets now stop at 72 hours; longer ranges use Custom Range. Check each querier's
  `COLD_CACHE_MAX_SIZE_MB` holds its share of the range people search: a full cache keeps
  evicting and re-downloading (raise it towards the volume size, leaving ~20% free).
  Optional: `querier.persistence` (keeps querier caches across restarts) and `querier.warmHours`.

- **v0.56.0** (cloud connections, probe groups, monitor folders, dependencies and alerts, tabbed
  Obzly settings, a NATS fix) - upgrade Sites and the control plane; both run new migrations.
  - **NATS ingest fix:** a Site with large log batches could stall searches ("query timed out
    after 30s") and hold batches unacked for an hour: workers pulled more than NATS's 64 MB
    slow-consumer limit at once. Reads are now capped at 12 MB; nothing to configure.
  - **Probes become probe groups.** Upgrade the probes too. A probe older than v0.56.0 keeps
    working as one instance named `default` of its group. The `obzly-probe` chart (0.2.0) now runs
    `replicas: 3` with a PodDisruptionBudget, spreads them across zones and nodes, names each
    instance after its pod, and creates a service account (`serviceAccount.annotations` for IRSA
    or Azure workload identity, `podLabels`). Set `replicas: 1` to keep one. **Rotate token** now
    keeps the old token working for 24 h, so update the instances within a day.
  - **Probe concurrency** defaults to 256 checks at once (was 16), so a mass outage of slow
    timeouts no longer drops runs; the chart's memory limit is now 512Mi (request 128Mi). Set
    `maxConcurrency` lower on a small host.
  - **Monitor alerts** are managed alert rules on the destination Site, read-only in Alerts; change
    them in the monitor's editor. They need the Site on v0.56.0.
  - **Cloud connections** (control plane, Settings → Cloud connections): optional. Federated
    connections need `PUBLIC_URL` on HTTPS and reachable from AWS or Azure (they read
    `/.well-known/openid-configuration` and `/.well-known/jwks.json`); the control plane creates its
    RSA federation key on first start. Each connection runs a full discovery every 4 hours and a
    health scan of what it found every 15 minutes (both adjustable in the wizard); calls are
    paced and stand down when AWS or Azure throttles. The AWS role template now also allows
    `ec2:DescribeInstanceStatus`: update the stack (or StackSet) if you deployed it from an earlier
    build.
  - **Settings** is now in tabs, and the Sites registry moved from the sidebar to Settings → Sites.
    Identity & access has **Require MFA for everyone** (off by default).
- **v0.56.1** (security and performance fixes) - upgrade every Site first, then the control plane,
  then the probes; Sites and the control plane run new migrations (token MFA flags, Site-key
  pinning, alerting and inventory indexes).
  - **Before upgrading:**
    - **Federated cloud connections:** the control plane's token subject changes from
      `probe:<group name>` to `probe:<group ID>`. Update each AWS role trust policy
      (`<issuer host>:sub`) and Azure federated credential subject first (the wizard shows the
      group ID), or their scans fail with "AssumeRoleWithWebIdentity denied".
    - **Probe `${env:NAME}` placeholders** now resolve only `OBZLY_SECRET_*` names and names in
      `OBZLY_PROBE_ENV_ALLOW` (Helm `envAllow`, or `/etc/obzly-probe.env`; a trailing `*` is a
      prefix). `AWS_*`, `AZURE_*`, `GOOGLE_*` and `OBZLY_PROBE_*` are always refused. Rename or
      allowlist the variables your monitors use; otherwise their runs fail with "can't be read
      from the probe's environment". Secrets stored on the monitor are unaffected.
    - **AWS role template:** update stacks deployed from v0.56.0 if you haven't (it adds
      `ec2:DescribeInstanceStatus`).
  - **Order matters:** a v0.56.0 Site can't fetch notification channels or SMTP from a v0.56.1
    control plane (it keeps its last copy and logs 401s every 5 minutes). Within a Site, roll api
    and workers before queriers (fragments are now signed with `QUERIER_TOKEN`; meanwhile they run
    in-process, slower but correct). Upgrade probes with the control plane: older probes don't
    redact secrets and can't run federated Test access.
  - **Helm chart (0.3.1):** the bundled Valkey now requires a generated password (Secret
    `<release>-valkey`; `secrets.valkeyPassword` is honoured; `valkey.auth.enabled=false` opts
    out). Valkey restarts and every pod rolls; expect brief Valkey auth errors until old pods are
    gone. New NetworkPolicies let only this release's pods reach Valkey (6379) and the brokers
    (4222/6222): set `valkey.networkPolicy` / `broker.networkPolicy` to false if anything else
    talks to them. Containers get a restricted `securityContext` (no privilege escalation, only
    CHOWN/DAC_OVERRIDE/SETUID/SETGID, seccomp RuntimeDefault); `/app` in the image is now
    root-owned.
  - **Sign-in and access:**
    - A Site no longer links a central user by email to a local account that has its own password,
      SSO or GitHub/Google sign-in (403 naming the reason): use another central email, or remove
      or rename the local account. Already-linked users are unaffected.
    - SSO connectors set to trust the identity provider's MFA skip Obzly's only when the ID token's
      `amr` shows a second factor (Entra v2, Cognito and Google often don't send it, so those admins
      are asked for Obzly TOTP). New connectors don't trust it by default.
    - Site admins reached through a control plane need MFA on the control plane.
    - Only the root admin can grant Site-wide ADMIN or map SSO groups to it; ADMIN team grants need
      an organization owner. Existing grants stay.
    - Changing a password or resetting MFA revokes that user's personal access tokens and OAuth app
      tokens; tokens older than the last password change stop working. Admins without local TOTP
      re-create their MCP token (or re-authorize the app) so MCP keeps working without a prompt.
    - Behind a reverse proxy without `PUBLIC_URL`, set `TRUSTED_PROXIES`: forwarded host and proto
      are honoured only from those peers (OAuth/MCP metadata, invite links).
    - Email changes need the MFA code when MFA is on; sign-ups are limited to 20 per IP per 15
      minutes and SSO callbacks to 120 per IP per minute. Sign-ins started before the upgrade fail
      once.
  - **Control plane and Sites:** the control plane pins each Site's shared-config key. A Site
    restored or rebuilt since v0.56.0 shows "Key changed - accept?" in Obzly settings →
    Notification channels: compare the fingerprint with the one on that Site's own page, then
    accept. Sync status now means "applied by the Site" (each Site shows "update pending" until its
    first signed poll, within 5 minutes). Changing a Site's API URL signs everyone out of that
    Site. Site URLs pointing at cloud metadata addresses (or such addresses wrapped in NAT64/6to4)
    are refused. A revoked grant takes effect within 3 seconds.
  - **Synthetics and cloud:** "Test from control plane" reaches public addresses only (test
    internal targets from a probe, or allow ranges with `ALERT_EGRESS_ALLOWLIST`). Non-admins see
    monitor summaries without headers, body or assertions, and cloud connections without role,
    external ID or tenant. Create role connections from a freshly opened wizard (external IDs are
    now issued and verified by the control plane). New limits: 1 MB request bodies (3 MB import),
    64 instances per probe group, 64 open Test long-polls per group per replica. "Replace token"
    can revoke the old one at once.
  - **Queries:** SQL mode needs `timeRange.from`, counts against `QUERY_MAX_SCAN_GB`, and refuses
    `E'...'` strings and `$` outside strings. `QUERIER_SPILL_MAX_SIZE` (default 8GB) now caps every
    query's spill. Logs and spans panel queries need a time range. A user running more than 12
    PromQL, 12 panel or 6 trace queries at once waits up to 30 s, then gets 429. Jaeger search
    returns at most 50 traces (last hour by default). `/logs/receiving` answers 413 above 20 MB, and
    other `/api/v1` bodies above `API_MAX_BODY_MB` (default 5). Watch the new
    `obzly_ingest_terminated_messages_total` (batches dropped after 50 deliveries over 24 h).
  - **Alerting and inventory:** rule preview needs project owner or admin; viewers no longer see
    where a channel sends. Sent and given-up notifications older than 7 days are deleted; a
    channel failing 5 times in a row is paused for a minute. Slack messages escape `&`, `<`, `>`.
    Background passes renew their lock (no more duplicate pages with two workers). Inventory keeps
    at most `INVENTORY_MAX_ASSETS_PER_PROJECT` (default 50000) assets per project.
  - **Kubernetes onboarding manifest:** `*_limit_utilization` metrics and the `nodes/proxy`
    permission are now opt-in ("Limit utilization metrics"), containers run read-only without
    capabilities, and with host networking OTLP listens on the pod IP. Re-applying is optional.
  - **Other:** the server sends an enforcing `Content-Security-Policy` (a reverse proxy that injects
    scripts into `index.html` will be blocked); the VM installer installs its own release's image
    tag and asks before opening firewall ports.
- **v0.57.0** (multi-step monitors, maintenance windows, AI budgets and LLM apps, delta metrics,
  language data sources, security and reliability fixes) - upgrade every Site first, then the
  control plane, then the probes. Sites and the control plane run two migrations
  (`synthetic_maintenance_windows` and `silences.managed_by`; `ai_budgets`, `ai_model_prices` and
  the `ai_cost` alert source).
  - **Before upgrading:**
    - **The image no longer carries a fallback database DSN.** Its baked `/app/.env` keeps only
      non-secret defaults, so `DATABASE_DSN` must come from the deployment (every chart, manifest,
      compose file and the installer already set it). A deployment that relied on the old
      `host=postgres` placeholder stops at start with "DATABASE_DSN is empty".
    - **Raw EKS manifests (`deploy/kubernetes/eks`):** Valkey now starts with `--requirepass`. Add
      `VALKEY_PASSWORD` (e.g. `openssl rand -hex 32`) to `obzly-secrets` and, for a control plane,
      `obzly-control-plane-secrets`; Valkey restarts and the app pods must roll to pick it up. New
      NetworkPolicies admit only Obzly's pods to Valkey (6379) and the brokers (4222/6222). The
      Helm chart already did this in 0.3.1.
  - **Order matters:**
    - Upgrade **probes** with the control plane: older probes report "unknown check type multi"
      for multi-step monitors.
    - A **Site replica still on an older version deletes AI budget rules** when it applies the
      control plane's shared config. A job re-creates them every 5 minutes, so finish the rollout
      promptly; budget alerts can be missing for a few minutes meanwhile.
    - On the first sync, each Synthetics alert rule gains a `check_id` label: alerts firing at that
      moment send one "resolved" and one new "firing" notification.
  - **Synthetics** (control plane; docs/SYNTHETICS.md "v0.57.0 additions"):
    - **Multi-step API monitors** (`type: multi`): up to 10 HTTP steps per run with `{{variables}}`,
      extraction (JSON path, header, status, regex, body; optionally secret), a per-run cookie jar
      and `continue_on_failure` clean-up steps. New metrics `synthetics_step_up` and
      `synthetics_step_duration_seconds`; the monitor detail adds a Steps panel.
    - **Maintenance windows** (one-off or recurring, any time zone): monitors keep running, show
      Maintenance, leave the window out of uptime, and their alerts are muted by read-only managed
      silences on the Site ("Synthetics maintenance" in Alerts → Silences). YAML import/export
      supports a top-level `maintenance:` list.
    - Any silence (not only maintenance) now holds a due notification and sends it at the first
      evaluation after the silence ends if the alert still fires.
  - **AI Observability** (docs/AI_OBSERVABILITY.md):
    - **Budgets:** daily, weekly or monthly limits per project, each user, each model, or one user
      or model, alerting through shared channels (80% warning, 100% critical by default; once per
      period). Budgets only alert; they can't stop spending. Closed days are cached in Valkey and
      every budget query is bounded by `QUERY_MAX_SCAN_GB`.
    - **LLM apps:** calls, tokens, errors, latency and estimated cost for apps instrumented with
      the OpenTelemetry `gen_ai.*` conventions, linked to traces. Prompts and completions are never
      shown. **Settings → Model prices** sets USD per million tokens (a dated starting list to
      review).
    - **Dashboard template "Claude Code usage"** (needs Claude Code's metrics exporter).
  - **Delta temporality:** the OTLP metrics receiver now accepts delta Sum and Histogram points
    and stores running totals (kept in Valkey for 24 hours after a series' last point). If Valkey
    is unreachable, requests carrying delta points get 503 / `UNAVAILABLE` so senders retry;
    cumulative-only requests are unaffected. New metric `obzly_otlp_delta_samples_total{result}`.
    `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=cumulative` is no longer needed.
  - **Data Sources:**
    - New **Languages** category: Java, .NET, Python, Node.js, browser JavaScript, Go, PHP, Ruby,
      Rust, C++, Erlang/Elixir, Swift, Kotlin and the OpenTelemetry Operator for Kubernetes. Browser
      and mobile apps send through a generated collector gateway, so they never hold an API key.
      Also **LLM app (OpenTelemetry)** under AI Tools.
    - Collector templates move to **OpenTelemetry Collector Contrib 0.162.0**, OBI is pinned to
      v0.14.0 and the JMX Scraper to 1.61.0 (Cassandra keeps its metric names).
    - Templates that tail logs remember their read position across restarts (host installs keep
      it in `/var/lib/otelcol/file_storage`, which must be writable by the collector).
    - Every collector gets a memory limiter and a health check on port 13133; the Kubernetes
      DaemonSet and cluster agent get liveness and readiness probes, so with "Use host network"
      port 13133 must be free on each node. The Kubernetes collector also detects GKE and AKS.
    - **Host templates now accept OTLP only from the same machine (127.0.0.1)** unless "Accept
      OTLP from other machines" is ticked. Regenerate and re-apply a template only if you want
      these changes; existing collectors keep working.
    - The Docker collector reports the Docker host's name and CPU, memory, disk and network
      (new read-only `/:/hostfs` mount).
  - **Logs:** the histogram follows the display time zone chosen in the results' settings.
  - **Optional TLS** (off by default): `OTLP_GRPC_TLS_CERT_FILE`/`_KEY_FILE` for the OTLP gRPC
    receiver, and `QUERY_RESULTS_TLS_*` for the executors' result port (switch api and querier
    together) - see [configuration.md](../configuration.md); Helm chart 0.4.0 adds
    `tls.otlpGrpc` / `tls.queryResults`. Certificates are re-read when their files change.
  - **Security and reliability:**
    - An organization admin adds team members only from the organization's members (add them to
      the organization first); the root admin still can add anyone.
    - "Move to central" refuses a channel id that a monitor alerting on another Site uses.
    - When the control plane can't exchange a token with a Site, the error says why (hostname
      doesn't resolve, connection refused or timed out, TLS failure, the Site rate limiting
      sign-ins, or its own error) instead of "site unreachable".
    - Compaction writes merged segments under a temporary name and renames them into place, so a
      crash never leaves a truncated segment. Without JetStream, a failed flush keeps its rows (up to
      4x the flush size) and retries them instead of dropping them.
- **v0.58.0** (log sources index) - upgrade Sites first. A new migration adds
  `log_source_index`: log ingest records each service, namespace, workload, container, pod, node,
  cluster and host with its first and last sighting, and the Logs sidebar's facets (and the search
  bar's suggestions) also offer values seen in the last 36 hours that didn't log in the search
  window. The index starts empty and fills as logs arrive, so older sources appear once they log
  again. It is pruned with log retention. Nothing changes for search, filters or sorting.
- **v0.58.1** (Synthetics accuracy) - no migration. Upgrade the Site, the control plane, **then
  the probes** (the probes call a new control-plane route when they stop).
  - Probes no longer split a monitor's results across series: `tls_verified` is now only on
    `synthetics_cert_expiry_seconds` and `synthetics_tls_info`, and the probe version is no longer a
    metric label. Failed runs send no durations, so p95 shows the response time of passing runs.
  - Monitors run at a fixed offset in each interval, shared by every member of a group, and a
    stopping probe leaves its group at once: handovers neither double nor skip runs.
  - Uptime, p95, status and strips are computed correctly when old data has several series per
    location; until older series age out of the range (up to 7 days), p95 can still include them.
  - Queries over many cold segments fetch them in parallel, and a query past its deadline fails
    instead of answering from part of the data.
  - Probe group members silent for an hour are forgotten (was a day), and Infrastructure removes
    replaced Kubernetes nodes and deleted or terminated cloud resources instead of keeping them for
    `INVENTORY_RETENTION_DAYS`; on the first build after the upgrade, ones already gone are removed.
- **v1.0.0** (first release from github.com/obzly/obzly) - no migration. Upgrade the Site, the
  control plane, then the probes, as for v0.58.1. The UI's static file handler cleans request
  paths before looking for a file, and alert mail refuses a From or recipient address that would
  add a header. The Helm charts, the Kubernetes manifests in `deploy/kubernetes` (until now
  `:latest`) and `install-obzly.sh` deploy `v1.0.0` by default, and the probe installer downloads
  from github.com/obzly/obzly releases.
- **v1.1.0** (cloud cost, security posture and recommendations - see
  [CLOUD_COST_POSTURE.md](../CLOUD_COST_POSTURE.md) and [the release notes](../releases/v1.1.0.md)).
  Upgrade the Sites, the control plane, **then the probes**: a probe older than v1.1.0 ignores the
  Cost and Security posture uses, so their sections stay empty until it's upgraded.
  - **Migrations:** three, all additive (cost, posture, recommendations), on Sites and the control
    plane. Rolling back to v1.0.0 works; until you upgrade again, the cost and posture alert rules a
    project turned on show "unknown rule source" in Alerts and don't fire.
  - **Network:** probes post to the destination Site's `/v1/cloud/cost`, `/v1/cloud/posture` and
    `/v1/cloud/advice`, beside `/v1/metrics`. If the Site's ingress only admits the control plane
    apart from ingest paths ([eks/README.md](../../deploy/kubernetes/eks/README.md)), add these.
  - **Permissions:** nothing changes for inventory-only connections. To turn on Cost or Security
    posture, edit the connection, tick the use and run the CloudFormation stack update, Bicep
    deployment or CLI script the wizard writes; **Test access** checks each use.
    - AWS cost: Cost Explorer, Compute Optimizer and EC2 describe calls, plus read access to the
      export prefix when you use an export. Compute Optimizer needs a one-time opt-in (free) for
      rightsizing; until then that part says "not enabled".
    - AWS posture: `SecurityAudit`, and `securityhub:DescribeHub`, `GetEnabledStandards` and
      `GetFindings`.
    - Azure cost: Cost Management Reader on the subscription or management group (no billing role)
      and Storage Blob Data Reader on the export's storage account.
      Existing reservations and savings plans also need **Reservations Reader** at
      `/providers/Microsoft.Capacity`, which only a tenant-level admin can assign; the script prints
      the command, and until then that part says "needs permission".
    - Azure posture: Security Reader, and Reader for the baseline checks.
  - **Charges in your cloud account:** recommendations make about 75 Cost Explorer calls a week
    (about $3.20 a month) per AWS billing connection, whatever the cost source; the API source adds
    its own calls (the wizard shows both). Security Hub and Defender CSPM bill as usual where you
    choose them; the Obzly baseline makes read-only calls only.
  - **Fixes:** `./main --email ...`, `--reset-mfa` and `--reset-bootstrap-token` now work in a
    running container (they used to exit because the server already held the metrics port). SSO
    connectors that share an identity provider discover it once. Incidents' service tags are
    readable.
- **v1.2.0** (UI v2, themes, Overview, Web analytics, log insights - see
  [the release notes](../releases/v1.2.0.md)). Upgrade the Sites, the control plane, then the
  probes.
  - **Migrations:** eight, all additive (alert rule activity, ingestion sources, audit log org,
    hourly inventory counts, theme preferences, web analytics, silence MCP client, notification
    templates). Rolling back to v1.1.0 works.
  - **Notifications:** alert rules gain a severity, set from each rule's `severity` label (critical
    → Critical; high or error → High; warning or medium → Medium; info or low → Low; none →
    Medium); check rules that relied on a missing label. Messages now start with a severity emoji
    and Slack messages use a coloured attachment; PagerDuty events carry the mapped severity
    instead of always `error`, and webhooks gain `kind`, `severity`, `description` and `link`
    fields. Turn emoji off per channel (Message template action) or edit the templates under
    Notifications & alerting › Message templates. Set `PUBLIC_URL` on standalone installs so
    messages link back to Obzly (enrolled Sites link through the control plane). Incident
    notifications are off until a project turns them on (Incidents › gear icon).
  - **MCP:** existing tokens and connected apps stay read-only. Write tools appear only for a token
    created with "Also allow changes" or an app granted `mcp:write` on the consent page, both from
    an MFA session. Tool results are now JSON objects with `structuredContent`; clients that read
    `truncated` on paged lists should use `nextCursor`.
  - **SQL mode:** queries using DuckDB introspection or file functions (`duckdb_*`, `pragma_*`,
    `current_setting`, `read_*`, `glob`, `query()`, ...) are now refused, in the Logs SQL mode too.
  - **Outbound call:** Settings › Updates asks `api.github.com` for the latest release (anonymous,
    cached 6 hours). Set `UPDATE_CHECK=false` on air-gapped deployments.
  - **Memory:** workers cap every DuckDB handle and log a "DuckDB memory budget" line at startup
    (a Warn if the caps exceed the container limit; workers below 4 GiB still warn). The
    `obzly_duckdb_memory_bytes` writer series are now one `handle="writer"`, and there's a new
    `obzly_duckdb_memory_limit_bytes`.
  - **Queriers:** API pods and queriers can run mixed versions during the roll: queriers advertise
    the new file-shipping capability, and older ones are simply not sent files.
  - **Web analytics** builds rollups for a project only after someone opens it, and reads the
    bundled DB-IP Lite country database (override with `WEB_ANALYTICS_GEOIP_DB`). Image builds
    download it (`GEOIP_MONTH` pins the month, `GEOIP_OPTIONAL=true` builds without it). The
    data-source modal gains an optional "Source name"; existing collector configs need no change.
  - **Dashboard imports:** Grafana gauge, bar gauge and donut panels and OpenObserve donut panels
    now import as the new gauge, ranked list and donut kinds; existing dashboards are unchanged.
  - **Verify:** worker working set stays under its limit, and
    `sum(increase(obzly_leader_task_runs_total{task="inventory-build",result="ok"}[1h]))` is about
    12 across all workers.
- **v1.2.1** (fixes, SQL panels and alerts, ingestion status tile - see
  [the release notes](../releases/v1.2.1.md)). Upgrade the Sites, the control plane, then the
  probes.
  - **Migration:** one, additive: `alert_rules` accepts the `logs_sql` source. Before rolling back
    to v1.2.0, delete Logs SQL alert rules and SQL dashboard panels (v1.2.0 doesn't know them).
  - **Worker memory:** no new settings. Web analytics now stages an hour's raw rows in its sandbox
    (spilling to the query spill directory past the cap) before shaping them, and the inventory
    reads series times and labels in two passes. Workers at 4 GiB or less can still run out on
    very large hours or series files.
  - **Verify:** no "inventory build failed" or "web analytics rollups failed" lines in the worker
    logs, and the inventory-build query above is about 12 again.
- **v1.2.2** - SSO connectors get a three-way MFA trust (`mfaTrust`: `off`, `amr`, `always`) in
  place of the on/off "Provider enforces MFA" switch.
  - **Migration:** one, additive: `oauth_connectors.mfa_trust` (default `off`); connectors that
    trusted the provider's MFA become `amr`, so sign-ins behave as before. `trust_idp_mfa` stays
    and is kept in step (`mfa_trust <> 'off'`), so a v1.2.1 pod mid-rollout or after a rollback
    treats an `always` connector as `amr` - stricter, never looser.
  - **API:** `trustIdpMfa` is still accepted and returned (`true` = `amr` on create; `true` keeps
    an existing `always`); prefer `mfaTrust`. An unknown `mfaTrust` is a 400.
  - **Infrastructure API:** `GET /inventory/assets` adds `offset`, `sort`, `order`, `parent`,
    `roots`, `childCounts` and `ancestors`; an unknown `sort` or `order` is now a 400, and `q` no
    longer matches attribute keys. A v1.2.2 control plane in front of a v1.2.1 Site still works, but
    that Site ignores paging and sorting (rows can repeat across pages) and its summary has no
    regions or clusters, so upgrade the Sites first as usual.
  - **Logs insights:** Patterns, Volume & noise, Health map, Explain and the Anomalies badge pick
    their top rows in the merge query. The new fragments travel in the existing wire format, but
    upgrade a Site's api and queriers together.
  - **Web analytics:** no new settings. Hours that failed before are built again on the next
    passes (oldest last); a failure now logs `web analytics hour failed` with the hour and slice.
  - **Verify:** no `web analytics rollups failed` or `web analytics hour failed` lines in the
    worker logs after an hour, and Logs › Patterns and Volume & noise answer without the API's
    memory jumping past its usual working set.
- **v1.2.3** - message patterns version 2, smaller log rollups, web analytics memory, safer
  API shutdown.
  - **Migrations:** two, additive. `log_pattern_versions` records when pattern version 2 started
    (only on a Site that already has logs; a new Site has no version 1 hashes). `stream_segments`
    gains list partitions for the new `logs_1m_pods` and `logs_1h_patterns` streams.
  - **Patterns version 2:** IDs, names, emails, Kubernetes pod suffixes, JSON string values and
    `key=value` values no longer make a pattern each, and long messages are masked before they are
    cut to 1,024 characters. A pattern the new rules don't change keeps its hash, so its history,
    sampling rules and saved filters carry on; logs stored before the upgrade keep their hashes.
    For 7 days, Patterns, Anomalies and log pattern alerts leave regrouped patterns out of *new*
    and *dropped* (Logs shows why), and the Anomalies badge counts spikes only while its baseline
    is from before the upgrade. Sampling rules saved with a version 1 pattern hash still match.
  - **Rollups:** each compacted segment's `logs_1m` is rolled up again into `logs_1m_pods` (per
    minute, no pattern) and `logs_1h_patterns` (per hour by level, service and pattern). Workers
    build them for existing segments in the background (50 segments per project per pass, from
    the `logs_1m` files, not the raw logs), so Volume & noise, Patterns and Health map get faster
    as the backfill finishes; until then they read `logs_1m` as before. Object storage grows by a
    few percent of `logs_1m`.
  - **Web analytics:** an hour build's DuckDB handle gets 3/16 of the worker's memory (512 MB to
    1 GB) and one thread instead of the worker's 256 MB search cap.
  - **Shutdown:** a stopping replica now stops accepting requests, gives ingest calls 10 s,
    flushes and uploads its buffered rows, and only then lets running queries finish, up to
    `SHUTDOWN_REQUEST_GRACE_SECONDS` (new, default 180; a Logs query runs up to 170 s). Before,
    queries got 10 s, so a rollout or an HPA scale-down cut them off (502 through the control
    plane). Live Tail streams end when the replica stops serving and reconnect elsewhere. Nothing
    to set, but a query only gets the time Kubernetes allows: set `terminationGracePeriodSeconds`
    to drain + 180 + 45 (chart 0.7.3 and the HA manifests use 240; with 60 a query gets about 45
    s). Chart 0.7.3 also waits 10 minutes before the API HPA removes a replica, one at a time;
    copy that `behavior` into your own chart if you have one.
  - **Request log:** successful OTLP ingest calls and health checks under a second log at debug;
    5xx responses log at warn.
  - **Verify:** no `web analytics hour failed` lines after an hour; `logs_1m_pods` and
    `logs_1h_patterns` segments appear (Settings › Storage) and Logs › Volume & noise answers in
    seconds once the backfill is done.
- **v1.2.4** - ingest stability (shard balancing, lanes, no loss or duplicates across broker,
  worker and Valkey failures), trace and metric views from rollups, MFA for every account, central
  sign-in for Members-page accounts, MCP write access off by default.
  - **Migrations:** nine, additive: pattern version 3's start time, `ingestion_refusals`,
    `ingest_lanes`, the span rollup streams (`spans_1m`, `spans_1h`, `spans_1m_edges`,
    `spans_1m_traces`, `spans_1h_traces`), the metric partial streams (`metrics_partials_5m`,
    `metrics_partials_1m`), `metric_series_coverage.backfillable` and `users.email_verified`.
  - **Upgrade the control plane right after the Sites.** In between, an upgraded Site refuses two
    things from the older control plane: Members without MFA (it asserts amr `pwd` for them, see
    below), and a first central sign-in that would link to or activate a local account with the
    same email (403): the older control plane doesn't send `email_verified`, and a missing claim
    counts as unverified.
  - **Verified emails:** the migration marks existing users verified only when they are the root
    admin, have no password, or their audit log shows a completed invite; new open sign-ups,
    member invites and self-service email changes start unverified. A central user whose email is
    unverified gets that 403 on a Site that already holds a local account with the email: a Site
    admin removes the local account, or a control-plane admin re-invites the email.
  - **MFA is required for every role** and can't be turned off: Settings → Identity & access shows
    it as a fixed statement instead of the **Require MFA for everyone** switch, and
    `PUT /users/settings` ignores `isMfaRequiredForEveryone` (responses still report `true`). Users
    without MFA set it up at their next sign-in; an existing session without MFA only reaches the
    MFA setup screen. Sign-ins through an SSO connector that trusts the provider's MFA, when the
    sign-in satisfies it, still don't ask. API keys are unaffected; MCP access tokens created by a
    Member without MFA work again once that Member has set it up. Tell users before upgrading.
  - **MCP write access is off by default** (`MCP_WRITE_ENABLED`, default `false`): tokens and
    connected apps that were granted write access keep working but are read-only, the write tools
    are no longer listed, and new tokens and app connections can't ask for it. Set
    `MCP_WRITE_ENABLED=true` on the server that serves `/mcp` to turn it back on; earlier grants
    then work again without being re-created.
  - **Members page on a control plane:** people first added from a project's Members page (local
    `INVITED` accounts) can now sign in centrally; their first central sign-in activates them.
    Adding an email the Site doesn't know is refused there with a pointer to inviting the person on
    the control plane (Users, then Sites → Access); people already on the Site are still added.
  - **Rollup backfill:** workers build the span rollups and the hourly metric partials for existing
    segments in the background, newest first. Until a segment has them, its queries read raw spans
    or samples as before, so a 30-day trace view (service errors, MCP `service_errors` and
    `trace_summary`, now up to 31 days) can answer 422 (`QUERY_MAX_SCAN_GB`) or 408 for the first
    hours. The 1-minute metric partials are about 75% of the raw samples' size and are kept
    `METRICS_PARTIALS_1M_DAYS` days (default 7; `0` never builds them): plan object storage for it.
  - **Brokers** request a full CPU (was 250m), wait up to `broker.startupSeconds` (default 1800)
    to rebuild a stream after an unclean stop, and spread one per node (`broker.hostSpread`,
    default on; `querier.hostSpread` prefers it for queriers). With your own manifests, copy the
    CPU request and the hostname spread from `deploy/kubernetes/eks/ha`. Queriers joining running
    ones warm their cache first (`QUERIER_WARM_WAIT_SECONDS`, default 300).
  - **Ingest:** shards are placed by load (`INGEST_SHARD_BALANCE=count` keeps the old split) and a
    busy project gets up to 8 lanes (`INGEST_LANES=off`, `INGEST_MAX_LANES`). Over its logs per
    second limit a whole batch now gets 429 with `Retry-After` instead of partial success, so
    senders retry rather than drop; new projects start at 5,000 lines/s (existing ones keep
    theirs: raise the limit of a project that recovers from outages slowly). An API key or project
    lookup that fails on a database error answers 503, which senders retry, instead of 401/400.
  - **Changed responses:** a Prometheus API timeout answers 503 (was 422); trace, metric and
    service-map views out of time answer 408 (was 400); storage errors in PromQL, panels and the
    Prometheus API are a generic 500. The service and operation pickers list services seen in the
    last 31 days. MCP `service_errors` reports `clamped` instead of `clampedTo7Days`. Sign-in audit
    entries read "User signed in: <email> (MFA verified | MFA set up)".
- **v1.2.5** - long-running MCP queries as query jobs, MCP improvements (token scope, toolsets,
  activity), fixes from a security review of the whole app, signed releases, SQL mode 60 s, Web
  analytics auto refresh opt-in.
  - **Migrations:** seven, run at startup: team grants of deleted Sites are removed, then
    `oauth_clients.used_at`, `users.deactivated_by`, `users.last_sso_login_at`, `master_keys`,
    `api_keys.scopes`, and the MCP token scope and audit log columns.
  - **Order:** upgrade the Sites, then the control plane, as usual; on each Site upgrade the querier
    pods right after the api pods (see below). Ingest keys stop reading metrics and traces (see
    "API key scopes"): give Grafana data sources that use one a read-scoped key first.
  - **MCP searches and SQL queries run as query jobs** on the Site (see
    [MCP_ASYNC_QUERIES.md](../MCP_ASYNC_QUERIES.md)). A query that takes longer than 20 s returns a
    `queryId` that the new `get_query_result` tool waits on, instead of failing at the time limit;
    `query_result_sql` runs SQL over a finished query's rows and `cancel_query` stops one. Kept rows
    go to `query-results/<project>/` in the Site's bucket (local disk without object storage) and
    are deleted after `QUERY_JOB_RESULT_TTL_MINUTES` (30); add a bucket lifecycle rule on that
    prefix as a backstop. Jobs on a stopping api replica get the shutdown grace, then report
    "interrupted by a server restart". New settings: `QUERY_JOB_TIMEOUT_SECONDS`,
    `QUERY_JOBS_PER_USER`, `QUERY_JOB_CONCURRENCY`, `QUERY_JOB_RESULT_TTL_MINUTES`.
  - **MCP `search_logs` no longer counts every match by default**: `totalMatches` is `null` unless
    the call passes `countTotal: true`. A search's total count (Logs page too) is skipped after
    `SEARCH_COUNT_TIMEOUT_SECONDS` (30) instead of failing the search.
  - **SQL mode** statements may run 60 s (was 15 s) in SQL mode and MCP; dashboard SQL panels and
    SQL alert rules keep 15 s. A whole SQL request ends by 170 s. DECIMAL values now come back as
    numbers and UUID values as text.
  - **Web analytics** no longer refreshes every 30 s on its own: auto refresh is off until a user
    turns it on and picks an interval.
  - **Brokers size their storage limit from their volume**, not from 75% of its free space at
    startup. A broker volume under 4/3 of the three `broker.streamMaxBytes`, or a disk shared with
    other data, could leave every api pod waiting on "insufficient storage resources available"
    after a restart. If the brokers still refuse an update to an existing stream for storage, api
    pods now start with the stream as it is and log "Kept an ingest stream as it is".
  - **The segment cache keeps files a running query reads.** Eviction used to delete them, failing
    the query with "Cannot open file ... No such file or directory" whenever its files didn't fit
    the cache. The cache (`COLD_CACHE_MAX_SIZE_MB`, `querier.cacheSizeMB`) can now stay above its
    size by what running queries read, within each query's scan budget; leave room for that in
    `api.dataSizeLimit` / `querier.dataSizeLimit`.
  - **Dependencies:** Node 26.14.0, goose 3.30.2, the AWS SDK and the non-major npm batch,
    `@vitejs/plugin-react` 6, `@trivago/prettier-plugin-sort-imports` 6 and TypeScript 7 for `tsc`
    (the `typescript` package name keeps the 6.0 API for typescript-eslint). The development-only
    Swagger UI now comes from `swaggo/files` v2 behind Obzly's own handler, under the app's
    Content-Security-Policy; its API description, broken since multi-step synthetics, loads again.
  - **Docker Compose and VM installs (`install-obzly.sh`):** the image now chowns only
    `LOGS_DATA_DIR` at start, not its parent. Older images re-owned everything in `./obzly-data`,
    which held `pgdata` and `valkey-data` in the standalone layout: on Linux, Postgres then failed
    with "Permission denied" until it was restarted. New installs and the Compose example keep
    `./pgdata` and `./valkey-data` beside `./obzly-data`. An existing install keeps working where
    it is; re-running the installer restarts Postgres and Valkey once (with obzly stopped) so their
    entrypoints take their files back. With a hand-made Compose file, after upgrading run
    `docker compose restart postgres valkey` once. Moving the directories out is optional; back up
    Postgres first (`docker compose exec postgres pg_dumpall -U postgres > obzly.sql`), then from the
    directory holding `docker-compose.yml`:
    ```bash
    docker compose down
    mv obzly-data/pgdata pgdata && mv obzly-data/valkey-data valkey-data
    # docker-compose.yml: ./obzly-data/pgdata -> ./pgdata, ./obzly-data/valkey-data -> ./valkey-data
    docker compose up -d
    ```
  - **VM installer ports:** with ufw active and not opened, a new install now binds 4005 and 4317 to
    `127.0.0.1` (Docker's published ports bypass ufw, so they were reachable from every network
    before). Existing `docker-compose.yml` files are not changed; the installer now says when their
    ports are published on every interface. To keep one local, prefix the ports with `127.0.0.1:`.
  - **Probe `install.sh`** now checks `obzly-probe.service` against the release's `checksums.txt`
    too, and installs neither file on a mismatch.
  - **Helm chart and raw manifests, bundled Valkey:** runs as the image's non-root user (uid 999,
    gid 1000) with a read-only root filesystem, no capabilities and seccomp `RuntimeDefault`, and
    reads its password from a config file written at start instead of `--requirepass` on the
    command line. `/data` is an `emptyDir` (it was the container's own layer; nothing is
    persisted, as before). The pod restarts once on upgrade. Override `valkey.podSecurityContext`
    where a platform assigns its own uids (OpenShift).
  - **AWS cloud connection template:** with `Cost=true` and an `ExportBucket`, `ExportPrefix` is
    now required (an empty one gave read access to the whole bucket). Updating a stack deployed
    with an export but no prefix fails until you set the export's prefix. The docs now say what
    `ViewOnlyAccess` and `SecurityAudit` can read: configuration such as Lambda environment
    variables, EC2 user data and CloudFormation parameters.
  - **Build:** base images are pinned by digest (Renovate keeps them current), the bundled DB-IP
    GeoIP database is pinned to a month and checked against a SHA-256 (`GEOIP_MONTH`,
    `GEOIP_SHA256` in the `Dockerfile`; DB-IP keeps only two months online, so bump them at least
    every other month), and CI's goose is pinned to v3.30.2.
  - **Upgrade querier pods right after the api pods.** Coordinators now use only query executors
    that prove they hold `QUERIER_TOKEN`; querier pods from older releases are skipped (queries run
    in the api process, slower) until they are upgraded.
  - **Query job limits:** `QUERY_JOBS_PER_USER` now counts queued jobs too and refuses a start with
    429 instead of queueing it. New caps: `QUERY_JOB_RESULT_MAX_MB` (64, a job keeps what fits and
    is marked truncated), `QUERY_JOB_RESULTS_PER_USER_MB` (512, 429) and
    `QUERY_JOB_RESULTS_TOTAL_MB` (4096 per replica, 503). Synchronous SQL results stop at 16 MB and
    values over 1 MB are cut. SQL mode can no longer read DuckDB's catalog views.
  - **MCP:** every tool call writes an audit log entry (tool, project, a digest of the arguments,
    outcome; never the argument values). With `MCP_WRITE_ENABLED` on, confirming a write needs the
    `confirmToken` its preview returned.
  - **Ingest:** logs dated before 1700 or from 2200 on are refused per item (`INVALID_TIMESTAMP`);
    such spans and samples are dropped and counted the same way (they used to block the project's
    writes). OTLP and remote write check the API key before reading the body (a bad key on a
    malformed body now gets 401/Unauthenticated, not 400). New per-project limits for metric samples
    (`INGEST_METRIC_SAMPLES_PER_SECOND`, 200,000) and spans (`INGEST_SPANS_PER_SECOND`, 50,000);
    OTLP answers 429 / RESOURCE_EXHAUSTED, remote write 503. The metric label index keeps at most
    2,000,000 rows and the name index 100,000 per project. Cloud cost, advice and posture receivers
    may answer 429. Very deep or very wide JSON log messages are stored as sent instead of
    pretty-printed. A failed multi-step monitor step's body is scrubbed of credentials.
  - **API key scopes** (migration `add_api_keys_scopes`): ingest keys only send data. Anything
    reading metrics or traces with an ingest key (a Grafana Prometheus or Jaeger data source, a
    script) gets 401 after the upgrade: tick **Read metrics and traces** on a dedicated key in the
    project's API keys (the only option on a Site behind a control plane), or use a personal access
    token. Cloud cost, advice and posture batches need the **Cloud data** scope: keys that exist at
    the upgrade keep it, so deployed probes keep working, and new keys get it only when ticked.
    Untick it on collector keys that aren't probe keys.
  - **MCP** (migration `add_mcp_token_scope_and_activity`; see [MCP_ACCESS.md](../MCP_ACCESS.md) and
    [MCP_ASYNC_QUERIES.md](../MCP_ASYNC_QUERIES.md)). Upgrade Sites before the control plane as usual:
    a newer control plane falls back to the synchronous routes on an older Site.
    - **Tokens and toolsets:** tokens and connected apps created before this release keep every tool
      and no site or project limit. New ones get the core tools (logs, traces, metrics, alerts, query
      jobs, whoami) unless more toolsets are picked; agents using cost, posture, inventory,
      synthetics, dashboards, incidents, AI usage or web analytics tools need a token with that
      toolset. A token can be limited to sites and projects (Profile -> AI assistant access), which
      also limits it on the Prometheus- and Jaeger-compatible read APIs; `?toolsets=` on the `/mcp`
      URL narrows one connection.
    - **Activity:** every MCP call is listed per token on the user's profile and, for admins, under
      Settings -> Audit logs -> "Only MCP activity". Entries older than `MCP_ACTIVITY_RETENTION_DAYS`
      (90) are deleted daily.
    - **Slow tools are jobs:** log_patterns, log_pattern_trends, explain_logs, log_volume,
      log_health_map, trace_summary, service_errors, service_map, query_metrics and
      web_analytics_report may return `status: running` with a short `queryId` (old long ids are still
      accepted). A repeated identical query returns the running one; a query nobody read is stopped
      after `QUERY_JOB_ORPHAN_SECONDS` (120). Disconnecting cancels a call on every protocol version,
      parallel log tools wait up to 10 s for a query slot, and clients that send a progressToken get
      progress notifications (an SSE response).
    - **Contract:** lists that were cut now page (`limit`, `cursor`, `nextCursor`) and filter;
      `list_traces` returns `{window, traces, returned, nextCursor}`; `get_trace` leaves attributes and
      events out unless `detail: "full"` and pages spans; `get_correlation_session` always returns
      `{session, signals, uiUrl}`; `service_errors` refuses windows over 31 days. Arguments were
      renamed consistently (`projectId`, `logId`, `assetId`, `since`, `monitorId`), with the old names
      still accepted in this release. New tools: `metric_labels`, `list_saved_queries`,
      `run_saved_query`, `whoami`. Results link into the UI (`uiUrl`) when `PUBLIC_URL` is set.
  - **Accounts and sessions:** an MFA reset or a deactivation signs the user out everywhere and
    revokes their tokens. Setting up MFA from Settings needs a sign-in within the last 10 minutes.
    SCIM can re-activate only accounts SCIM deactivated (accounts already inactive before the
    upgrade need an admin). Change-password and change-email lock after 10 wrong current passwords
    in 15 minutes. Sign-up gives one generic error for invited, existing and unknown emails.
  - **Roles:** only the root admin can give a team Site-wide ADMIN or change a Site's address.
    Organization owners and admins can no longer add new people to an organization (global admins
    or SCIM do). Cost budgets, cost alerts and posture alerts need project admin; so does the
    project audit log. `/disk/usage` is admin only. Non-admins see a monitor's address only for
    monitors in projects they can read.
  - **OAuth (MCP clients):** dynamically registered clients never used within a day are deleted, and
    `/oauth/token` and `/oauth/register` answer 503 while Valkey is down instead of running without
    a rate limit.
  - **Egress:** an SMTP relay on loopback needs `ALERT_EGRESS_ALLOWLIST`; SSO discovery no longer
    reaches link-local or metadata addresses; Azure's 168.63.129.16 counts as non-public
    everywhere.
  - **Control plane:** a Site's redirects come back as 502 and only content headers from Sites pass
    through the proxy; `Upgrade` requests get 400; proxied request bodies are capped (40 MiB per
    user, 256 MiB in total at once). **Invite emails need `PUBLIC_URL`**: without it no invite email
    is sent (the inviter still gets the link to copy). API responses carry `Cache-Control:
    no-store`, the CSP adds `form-action 'self'`, and the UI's fonts are self-hosted (Google
    Fonts is no longer loaded).
  - **AWS inventory permissions:** the role template (and the wizard's CLI script) no longer
    attaches the AWS managed `ViewOnlyAccess` policy: inventory gets exactly the calls discovery
    and health scans make, listed in [INFRASTRUCTURE.md](../INFRASTRUCTURE.md#permissions-per-use),
    plus `organizations:ListAccounts` for Organizations. Existing stacks keep `ViewOnlyAccess`
    until updated, and keep working: to narrow them, edit the connection, take the template step's
    stack update (or StackSet update for an Organization) and run it, then **Test access**. A role
    made with the CLI script keeps `ViewOnlyAccess` until you run the new script's
    `aws iam put-role-policy` line (it replaces the `obzly-readonly-extra` inline policy) and then
    detach it: `aws iam detach-role-policy --role-name obzly-readonly --policy-arn
    arn:aws:iam::aws:policy/job-function/ViewOnlyAccess`. Posture still uses `SecurityAudit`; cost
    is unchanged.
  - **Cost export prefix:** wherever an AWS export bucket is set, the prefix is now required by the
    wizard, its CLI scripts and probe policies, and the control plane (the CloudFormation template
    already refused an empty one). A connection saved with a bucket but no prefix keeps scanning,
    but saving it again needs the export's prefix; if its role was made with the CLI script, run the
    new script's `aws iam put-role-policy` line so the read access covers the prefix only, not the
    whole bucket.
  - **Helm chart:** secrets and service accounts per tier, optional broker TLS (chart
    [README](../../deploy/helm/obzly/README.md#secrets-per-tier)). `helm upgrade` from the previous
    chart needs no manual step:
    - **Chart-created secrets:** each ha tier now reads its own Secret (`<release>-api-secrets`,
      `-worker-secrets`, `-querier-secrets`, `-broker-secrets`) with only the keys it uses; brokers get
      `NATS_TOKEN` (and the Valkey password) but no longer `DATABASE_DSN`, OAuth or object storage
      keys. The values are copied from `<release>-secrets`, which stays and keeps the generated
      tokens, so old and new pods share the same tokens through the rollout. `secrets.extra` keys go
      to api, worker and querier (no longer brokers); narrow them with `secrets.extraTiers`.
    - **`secrets.existingSecret`:** works as before for api, worker and querier; brokers read only
      `NATS_TOKEN` (and `VALKEY_PASSWORD` for an external Valkey) from it. `secrets.existingSecretPerTier` names a Secret per tier instead.
    - **Service accounts:** brokers run as a new `<release>-broker` account without annotations; the
      other tiers keep `<release>` (or `serviceAccount.name`), so IRSA and Pod Identity trust policies
      still match. `serviceAccount.perTier: true` moves api, worker and querier to their own accounts:
      update the trust policy first. No pod mounts a Kubernetes API token any more (Obzly never used
      it; IRSA mounts its own); set `serviceAccount.automountToken: true` for a sidecar that needs one.
    - **Image:** brokers start without `DATABASE_DSN` from v1.2.5 on. Don't pin `image.tag` to an
      older release with this chart: its brokers would exit on the missing DSN.
    - **Broker TLS** (`tls.broker.secretName`, `NATS_TLS_*`) is off by default and changes nothing
      until set. Turning it on for a running Site restarts all brokers together and pauses ingest for
      a minute or two (collectors retry; acknowledged batches stay on the broker volumes): TLS and
      plaintext brokers can't route to each other. Do it after the v1.2.5 upgrade has finished, as
      its own step - see the chart README's "Broker TLS". Raw manifests: set `NATS_TLS_CERT_FILE`,
      `NATS_TLS_KEY_FILE` and `NATS_TLS_CA_FILE` on brokers and `NATS_TLS_CA_FILE` on api, worker and
      querier ([configuration](../configuration.md#ingest-buffer-jetstream-and-brokers)).
  - **Master key rotation** (migration `add_master_keys`): the key that encrypts stored secrets and
    signs sessions can now live outside the database (`OBZLY_MASTER_KEY` /
    `OBZLY_MASTER_KEY_FILE`) and be rotated with `./main rotate-master-secret` (`--status`,
    `--retire`); see [master-key-rotation.md](master-key-rotation.md). Nothing to do on upgrade: the
    existing key is imported on first start and keeps writing the old formats, so pods on the
    previous release read everything during the rollout. Rolling back below this release is safe
    until the first rotation, not after. Startup now refuses to run when the active key comes from
    the environment and the pod doesn't have it.
  - **SSO-only accounts' access tokens follow their SSO sign-ins** (migration
    `add_users_last_sso_login_at`): personal access tokens and MCP app connections of an account
    that can sign in only through SSO stop working when its last SSO sign-in is older than
    `SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS` (30; `0` turns it off), so removal at the identity provider
    ends them. Existing SSO accounts count from the upgrade, so nothing stops working before 30
    days; a user whose tokens stopped signs in through SSO once (personal tokens work again; apps
    connect again). Accounts with a password or GitHub/Google sign-in are not affected.
  - **Organization admins on a standalone install** may give a team a role only on projects they
    manage themselves (project admin or owner), and no longer a site-wide team role (every local
    project); global admins keep full reach. Existing team grants stay.
- **v1.2.6** - broker and API memory, newest rows counted once, logs no longer refused for an odd
  level, size or timestamp, fields from log messages, the Synthetics availability timeline by
  uptime.
  - **Migrations:** two, both quick: `20261204090000` adds the nullable columns
    `stream_segments.ingest_seqs` and `acked_at`; `20261204120000` adds
    `projects.parse_json_messages` and `parse_kv_messages` (`BOOLEAN NOT NULL DEFAULT FALSE`).
  - **Order:** the Sites, then the control plane, as usual. Each node needs room for a 4Gi broker
    (below).
  - **Brokers default to a 4Gi memory limit** (was 2Gi; `broker.resources.limits.memory`, and
    `deploy/kubernetes/eks/ha/broker.yaml`). A broker replays its streams' Raft logs into memory when
    it starts, and one that runs out of memory before the replay ends crash-loops; a 2 GB log needed
    3.5 GiB. The upgrade restarts the brokers one at a time anyway; each node then needs room for a
    4Gi broker. Keep your own value if you set one. New metrics `obzly_broker_raft_log_bytes` (per
    stream) and `obzly_broker_memory_limit_bytes`, a startup warning when a log is large for the
    limit, and the shipped alert `ObzlyBrokerRaftLogLarge` (30% of the limit); see
    [broker-memory.md](broker-memory.md) for a broker stuck in an OOM loop.
  - **API replicas read the newest rows in pages.** A query's tail (the batches still in the brokers)
    is now read 32 MB at a time and decoded in chunks of at most 8 MB, instead of reading up to 256 MB
    and decoding a quarter of it per writer at once, which OOM-killed a fresh 4 GiB API replica on its
    first query (often a Web analytics report) when the pending backlog was large. Nothing to do.
  - **The newest rows are no longer counted twice.** A worker's segment becomes readable before
    the brokers confirm its batches' acks, and a query in between got those rows from both the
    segment and its tail: for milliseconds normally, for minutes while acks failed. Segments now
    record their batches until the acks are confirmed, and the tail leaves those out. Compaction
    waits for that too (at most 15 minutes). Workers and API replicas still on the old version
    during the roll behave as before. Nothing to do.
  - **Logs are no longer refused for an odd level, size or timestamp.** A log with an unknown
    level, a message over the project's size limit, or a timestamp more than 5 minutes ahead or
    outside the storable range used to be refused on its own inside an accepted batch, and senders
    never retry those, so it was lost. Now it is kept: the level becomes `info` (the original in
    `obzly_original_level`), a long message is cut to the limit (its original size in
    `obzly_truncated_bytes`), and a bad timestamp becomes the arrival time (the original in
    `obzly_original_timestamp`). A log with an empty message is still refused (`MESSAGE_EMPTY`), as
    before. A batch can still be refused as a whole (API key, domain or IP filter, batch size, rate
    limit, full ingest buffer).
  - **The Kubernetes agent config takes only level names as levels.** Its severity guess used any
    `level=<word>` or JSON `level`/`severity` value, so `level=GOLD` or `"severity": "HIGH"` became
    a level Obzly refused (see above). Regenerate the agent config from Data sources to pick it up;
    the old one keeps working.
  - **Fields from log messages, per project.** Project settings → Log parsing has two switches,
    off by default: JSON messages and key=value messages into fields
    ([LOG_FIELDS.md](../LOG_FIELDS.md)). JSON messages also keep long numbers exactly now (a 19-digit
    id was rounded when the message was indented), and an OTLP body that is a map or list is
    stored as JSON instead of Go's `map[...]` text.
  - **MCP `ingestion_status` reports refused records** (`refused`, by signal and reason, and
    `refusedWindowHours`), as the Ingestion status page already did.
- **v1.2.7** - metric label lookups no longer miss values once a project's label index is full;
  synthetics retry a failed run and record why runs fail.
  - **Migrations:** two.
    - `20261205090000` adds the nullable columns `metric_series_coverage.label_index_gap_from` and
      `label_index_gap_to`, and an index on `metric_label_index (project_id, last_seen)`. Building
      the index takes a few seconds on a label index at its 2,000,000-row cap and holds its writes
      meanwhile; nothing else waits.
    - `20261205100000` adds the table `ingestion_refusal_sources` (refused records per source,
      with a few samples; kept a week). Quick.
  - **Order:** the Sites, then the control plane, then the probes.
  - **Label values past the label index cap show again.** A project whose label index reached
    2,000,000 rows (short-lived pods such as CronJob runs add a row per metric and pod label every
    run) left new values out, and label value lookups (dashboard filters, Explore, MCP
    `metric_label_values`) answered from the index anyway, so new pods were missing. Lookups over
    a time span with left-out values now read the series stream instead; the worker warning
    "metric index is at its cap" and `obzly_metric_label_index_skipped_total` still count them.
  - **The label index keeps a value 7 days after it was last seen** (was: as long as rollups).
    Label lookups starting earlier read the series stream; a lookup without a start (a dashboard
    filter) offers values seen in the last 7 days. The first retention pass after the upgrade
    deletes the older rows.
  - **Synthetics retry a failed run before it counts.** A monitor's failed run is tried again 5 s
    later (`retries`, default 1, at most 2; multi-step monitors default to 0 since their steps may
    change data), so one slow or dropped request no longer turns a location red or fires a Down
    alert that clears on the next run. Set `retries: 0` (editor or YAML) to keep the old behaviour.
    Upgrade the probes to get it (`obzly-probe` chart or image); older probes ignore the setting.
  - **Synthetics runs record why they failed.** Each failed or degraded run has a reason (DNS,
    connect timeout, TLS, response timeout, body timeout, status code, assertion, ...) in its log
    line (`reason`), and a timeout names the phase it hit and how long the earlier phases took.
    A monitor's Recent runs can be filtered by location, result (passed on retry included),
    status code and reason, and sorted by time, code or duration. Runs from older probes show the
    reason guessed from their error text.
  - **Refused logs say who sent them.** Ingestion status lists the sources of records refused one
    by one (`MESSAGE_EMPTY`), and a click on a reason opens what it means and how to stop it, its
    sources, and samples of the newest refused records with a link to Logs around each. The same
    sources are in MCP `ingestion_status` (`refused[].sources`). Samples keep up to 20 fields of
    a refused record; anyone with access to the project can see them, as with its logs.
  - **The Kubernetes and Docker collector configs drop blank log lines** (`filter/blank_lines`),
    which Obzly refuses as `MESSAGE_EMPTY` (an empty or whitespace-only message, usually between
    the parts of a stack trace). Regenerate the config from Data sources to get it; the old one
    keeps working and its blank lines stay refused.
  - **`obzly_broker_memory_limit_bytes` is exported by brokers only.** Every other pod exported it
    as 0. Nothing to do.

- **v1.3.0** - telemetry for private Sites through the control plane. Upgrade Sites, then the
  control plane; both run a new migration (`sites.ingest_relay_enabled`, off).
  - **Ingest relay, opt-in per Site.** Settings → Sites → edit → *Accept telemetry through the
    control plane*. Senders use `https://<control plane>/ingest/<siteId>` (OTLP over HTTP only),
    and their key needs the new **Send via control plane** (`relay`) scope. Data Sources → Claude
    Code and LLM app set both up. Existing keys and direct ingest are unchanged. See
    [AI_OBSERVABILITY.md](../AI_OBSERVABILITY.md#private-sites-sending-through-the-control-plane).
  - The control plane's ingress (and any WAF bot rule) must allow `POST /ingest/*` for Sites that
    use it. Limits: `INGEST_RELAY_MAX_MB` (8), `INGEST_RELAY_REQUESTS_PER_SECOND` (200).
  - A Site older than v1.3.0 ignores the relay signature and checks only the key, so upgrade
    Sites before turning the relay on.
  - **Logs sent without a level take the level in their JSON message** (`level`, `severity`,
    `loglevel`, `log_level`, `levelname`, `log.level`; pino's 10-60 too) when the project parses JSON
    messages. A level the sender set still wins. Nothing to do.
- **v1.3.1** - queries no longer lose rows to compaction running under them. Upgrade Sites (they
  run new migrations); nothing to configure, but see the two alerting changes below.
  - Compaction and retention delete merged-away and expired segment objects 15 minutes after their
    catalog rows, so queries already reading them finish. Expect object storage to hold up to about
    15 minutes of retired segments at any time.
  - A query fragment that can't fetch a segment now fails and is retried on another executor,
    instead of answering without that segment's rows. Watch `obzly_query_stale_fragments_total` and
    `obzly_promql_replans_total`; both should stay near zero.
  - During the rollout, executors still on v1.3.0 behave as before until they are replaced.
  - **Obzly alerts on its own health, on by default.** Each Site checks itself (replicas killed or
    gone, lost rows, stuck uploads, full disks, failing queries and more) and notifies **every
    channel open to all projects** when a check fails for 5 minutes. To choose other channels or
    none: Settings → Health → *Show everything*. Open it once after the upgrade: a check that is
    already failing will notify.
  - **Alerts that fire together arrive as one message** by email, Slack and webhooks whose
    template uses `.Alerts` or `.AlertCount`. PagerDuty, webhooks without a custom body and other
    custom templates still get one message per alert; add `{{range .Alerts}}` to a custom template
    to group it. To turn grouping off for a rule, clear *Send alerts that fire together as one
    message* in its editor.
  - `UPDATE_CHECK`, `QUERY_PARTIAL_DOWNLOADS` and `CONTROL_PLANE_LINK_BY_EMAIL` can be set again:
    any value stopped Obzly from starting.
  - Queriers use `DATABASE_DSN` (the Helm chart already sets it) to tell a replaced segment from
    a lost one; without it they warn at startup and answer as before.
  - **Browser monitors** (opt-in): upgrade Sites, the control plane, then probes; each Site and the
    control plane run a migration (`synthetic_screenshots`, `synthetic_probe_members`). They run
    only on probes with a browser (chart: `browsers.chromium.enabled=true`): a container from
    `docker.io/chromedp/headless-shell`, which the cluster must be able to pull, and whose sandbox
    needs a seccomp setting; see [SYNTHETICS.md](../SYNTHETICS.md#browser-checks-v131). For
    failure screenshots the Site's ingress must admit `POST /v1/synthetics/screenshots` from probes,
    beside `/v1/metrics`.
- **v1.3.2** - AWS data sources: CloudWatch, CloudTrail, Application Load Balancer, WAF, S3 access
  logs, S3 files and Data Firehose. Nothing to do on upgrade.
  - Collector templates move to **OpenTelemetry Collector Contrib 0.166.0**. Collectors you already
    run keep working; regenerate a config to move it.
  - SQL Server: on 0.166.0, `sqlserver.database.backup_or_restore.rate` is reported per database, so
    sum it in charts and alerts that expect one series.
  - **A log field sent without a value** (an empty OTLP attribute or JSON `null`) is no longer stored
    as the text `<nil>`; the log is stored without that field. Logs already stored keep the text.
  - **The Compaction health check no longer raises a false alarm on JetStream.** In v1.3.1 it turned
    to a warning after 1 hour and critical after 6 although compaction ran. It clears once the workers
    are upgraded, and now names the worker whose passes fail.
- **v1.3.3** - Fewer alerts about Obzly's own health, faster dashboards and steadier disks. Upgrade
  Sites, then the control plane (both run a migration); nothing to configure.
  - **The Site health alert skips problems that went away by themselves**, such as a lost Spot
    instance or a short blip. Settings → Health still shows them, marked *Not alerting*. It no longer
    alerts on a replica killed without shutting down when another of its role takes over within about
    10 minutes, or on a single restart. Valkey, failed queries, refused ingest and object storage
    errors alert only when they happened in at least 3 of the last 10 minutes, so a real outage
    alerts about 2 minutes later than before. Unchanged: no worker running, a replica restarting
    twice in an hour, three restarts in an hour over all replicas, lost rows, stuck uploads, and the
    disk, memory, compaction and other checks.
  - **Send Obzly health alerts**, a new checkbox on each notification channel, on for every channel.
    Clear it and no Site sends its health alert there, even if Settings → Health picks that channel.
    Set it on the control plane for all Sites, after they run v1.3.3; it takes up to 10 minutes.
  - **CloudWatch log groups encrypted with your own KMS key**: the AWS WAF, CloudTrail and CloudWatch
    data sources now take the key's ARN and add `kms:Decrypt` for it to the generated IAM policy. If a
    collector from v1.3.2 logs `AccessDenied` for such a group, regenerate and attach the policy.
  - **AWS WAF dashboard preset** (Dashboards → Dashboard Presets → AWS WAF): requests, blocks,
    rules, client IPs, countries, URIs, fingerprints, labels and count-mode matches. Its charts read
    fields the collector copies from each WAF record; v1.3.3 copies six more (`httpRequest_httpVersion`,
    `httpRequest_scheme`, `ja3Fingerprint`, `ja4Fingerprint`, `requestBodySize`, `oversizeFields`).
    Regenerate the AWS WAF collector config to fill those charts; the rest work with a v1.3.2
    collector. Its *Rule details* tab reads the full record with SQL: keep it to short ranges.
  - **Export and import Obzly dashboards**: Export downloads a dashboard as JSON, and Import with
    Source *Obzly dashboard JSON* brings it into any project with its queries. Grafana and
    OpenObserve imports still bring the layout only.
  - **Dashboards with several SQL panels no longer fail with "too little memory is free"**: the
    browser runs two SQL panels at a time and retries one the Site turns away for lack of memory.
  - **Faster dashboards**: stats, top N lists and donuts, and sums, minimums, maximums and averages,
    now reuse each finished hour from the query cache, as charts over time already did. Distinct
    counts and percentiles still read their whole range.
  - **Keep fast**, a new button on each dashboard: the Site computes its logs panels for each hour
    as it ends, so the last day opens from the cache. It costs a little background work every 10
    minutes and some Valkey memory per panel; the AWS WAF preset turns it on.
  - **SQL panels take a filter** (*Read only logs matching*): the SQL then loads only those logs, not
    the whole project. The AWS WAF preset's SQL panels set it. An AWS WAF dashboard created before
    v1.3.3 doesn't have it: create the preset again, or add `service_name = aws-waf` to each SQL
    panel's filter.
  - **Queriers no longer run out of disk**: the query cache takes at most 70% of its volume, whatever
    `COLD_CACHE_MAX_SIZE_MB` says, a download that would leave less than 10% free evicts older
    files first, and a querier trims its cache before warming it after a restart. With a 32 GiB
    cache on a 40 GiB volume, searches failed with "no space left on device".
  - **API pods are no longer evicted for scratch disk**: SQL-mode queries, SQL panels and MCP query
    results now share one spill budget per pod (`SPILL_DISK_BUDGET`, 12 GB), where each could spill
    8 GB before. Keep the `api` scratch volume above the budget plus `COLD_CACHE_MAX_SIZE_MB`.
  - **The newest log lines load again under load**: merging the last minutes ran out of its fixed
    256 MB about 80 times a day on a busy Site. It now gets an eighth of the container (256 MB to
    1 GB).
  - **Web analytics no longer fails an hour on a plain-text line** ("Malformed JSON").
  - **Quieter, clearer logs**: the control plane logs a request the browser cancelled as 499, not
    502, so a 502 is a Site failing; a log stream the browser leaves no longer logs a crash with its
    request headers; load balancer checks of `/` log at Debug; a failed MCP tool call logs why
    (`failure`, `reason`), without the values it was given.

- **v1.3.4** - Nothing to configure. One migration (`ai_project_settings`, a cache-write price, two
  budget options) runs on start. Upgrade the Sites first: the new AI Observability views call routes
  an older Site doesn't have.
  - **SQL mode, SQL panels, SQL alert rules and the MCP SQL tools accept `WITH` queries (CTEs).**
    Before, any query not starting with `SELECT` was refused with "query must be a single SELECT
    statement"; a query that starts with anything else now says it must start with SELECT or WITH.
  - **Prompts and responses are removed at ingest unless a project keeps them.** Message content on
    GenAI spans (`gen_ai.input.messages`, `gen_ai.output.messages`, `gen_ai.prompt.*`,
    `gen_ai.completion.*`, OpenInference and OpenLLMetry inputs and outputs, `gen_ai.*.message`
    events) and the prompt fields of Codex CLI and Gemini CLI events are no longer stored with the
    span or log. Spans that kept them before still have them until retention. To keep them, turn on
    **AI Observability → Settings → Keep prompts and responses**: they then go, redacted by default,
    to a separate `ai_content` stream that only project owners and admins can read (1-30 days,
    default 7). Claude Code events are unchanged: they carry prompts only with
    `OTEL_LOG_USER_PROMPTS=1`.
  - **LLM apps counts model calls only.** `invoke_agent`, `execute_tool` and other GenAI spans that
    aren't model calls moved to the new Agents view, so an agent app shows fewer calls and fewer
    tokens than before (agent spans repeated their children's usage). The budget spend cache moved to
    new keys for the same reason: the first evaluation after the upgrade queries each budget's whole
    period once.
  - **Codex CLI and Gemini CLI events** go to the AI stream like Claude Code's, with the event name
    as their message (the old message is kept in the `body` field).
  - **OTLP log events without a body are stored**, with their event name as the message. Before, a
    record with an empty body was refused (`rejectedLogRecords`), which dropped most OpenTelemetry
    events, such as `gen_ai.evaluation.result`.
  - **Data Sources**: Codex CLI, Gemini CLI, LiteLLM proxy, Amazon Bedrock and Azure OpenAI. The
    Bedrock and Azure collectors use the same collector image (0.166.0); Azure needs a service
    principal or managed identity with Monitoring Reader.
  - **Web analytics builds the hours of very busy projects.** An hour whose whole read timed out (2
    minutes, `web analytics hour failed ... context deadline exceeded` every few minutes) is now read
    in halves down to 5 minutes, as one that ran out of memory already was, and the project's next
    hours start at that slice for a day. An hour gets 20 minutes in all. Missing hours of the last 7
    days fill in over the following passes.
  - **Workers no longer deadlock on the log source index** (`failed to update the log source index:
    deadlock detected`): workers flushing the same project write its sources in one order.
  - **No more `Skipped validation of multipart checksum` warnings** from the AWS SDK on cold-tier
    reads of segments uploaded in parts.
  - **MCP and SQL errors say more**: a window whose start isn't before its end names both times (and
    says when the start is in the future), and DuckDB's `Malformed JSON` error suggests
    `json_valid(...)` or `TRY_CAST(... AS JSON)`.

- **v1.3.5** - Security and performance release. Nine migrations (`users.sessions_valid_after`,
  session refresh tokens, a saved-view organization, `oauth_clients.registered_from`,
  `deleted_sites`, segment-catalog indexes, `inventory_asset_metrics`, an audit-log search index,
  AI usage rollups) run on start. Upgrade the Sites first, then the control plane, then probes.
  - **Segment-catalog indexes** are built without `CONCURRENTLY`, so ingest uploads pause while
    they build on a large catalog (seconds to a few minutes). The audit-log search index is skipped
    above 2M rows; build it by hand as `docs/configuration.md` shows.
  - **Retention now runs once a day** on tables that grew forever: audit entries other than MCP
    activity after 365 days (`AUDIT_LOG_RETENTION_DAYS`), incident sessions and cost anomalies
    after 90, resolved posture findings after 90 (Posture Trends older than that count fewer
    resolved findings), cloud cost and posture scores after 1900. `0` keeps a table forever; set
    `AUDIT_LOG_RETENTION_DAYS=0` **before** upgrading if every audit entry must stay.
  - **Upgrade the Helm chart and the image together.** Pods now run as user 1000 with all
    capabilities dropped and a read-only root filesystem (`fsGroup: 1000`,
    `fsGroupChangePolicy: OnRootMismatch`). The UI's `runtime-config.js` is written to
    `RUNTIME_CONFIG_FILE` (`/tmp/obzly/runtime-config.js` in the manifests), which an older image
    can't do. Data written by Obzly is already owned by 1000; files copied into a volume by hand as
    root need a `chown 1000:1000`. Docker Compose still starts as root and drops to 1000.
  - **Browser sessions**: the UI keeps a 15-minute access token in memory and renews it with an
    HttpOnly cookie (`obzly_session`, path `/api/v1/users/session`). Browsers already signed in
    stay signed in. API, MCP and CLI bearer tokens are unchanged. Profile has **Sign out
    everywhere**; changing an email or password signs out the user's other sessions.
  - **Your authenticator code is asked for** when creating an API key or changing its status or
    scopes, changing a user's role, resetting MFA, setting a password, saving an SSO connector and
    approving an AI app (OAuth consent). SSO users without local MFA need a sign-in from the last 10
    minutes for these.
  - **Sign-in lockouts** count per email and client IP (10 failures), so failures from other
    addresses only slow an account down. Repeated MFA lockouts grow from 10 minutes to 24 hours;
    **Users → Clear lockouts** ends them. Behind a load balancer set `TRUSTED_PROXIES`: Site health
    now warns ("Client IPs") when `X-Forwarded-For` comes from a peer it doesn't trust.
  - **Bootstrap token**: valid for 24 hours. A root admin with no password gets a new token logged
    at each start (or with `./main --reset-bootstrap-token`).
  - **Root admin only**: removing a Site, re-registering a removed Site id, switching the
    control-plane relay, and adding members to a team that holds Site-wide Admin (SCIM can't add
    them either). A re-registered Site keeps its old shared-config key pinned.
  - **Visibility**: shared saved views are shared with one organization (existing ones move to their
    owner's). Users who aren't admins see only the monitors, maintenance windows and cloud
    connections of projects they can read. MCP tokens limited to some Sites or projects can't read
    saved views.
  - **SMTP**: changing the host, port or TLS mode needs the password typed again.
  - **SQL mode** reads the window's files directly instead of copying them into memory first, and
    loads only the columns the query uses. `QUERY_SQL_STREAMING=false` restores the old way. Only
    these table functions are allowed in user SQL: `range`, `generate_series`, `unnest`,
    `json_each`, `json_tree`, `repeat`, `repeat_row`, `pg_timezone_names`, `icu_calendar_names`.
  - **Prometheus-compatible API**: 30 s timeout (`PROMETHEUS_API_TIMEOUT_SECONDS`), 6 queries at
    once per reader (`PROMETHEUS_API_CONCURRENCY`), 16 per api replica
    (`PROMETHEUS_API_REPLICA_CONCURRENCY`); more get 429.
  - **Queriers** size their slots and DuckDB threads from the pod's CPU limit, not the node's cores,
    so a querier with a CPU limit runs fewer fragments at once. Set `querier.concurrency` /
    `querier.threads` to keep the old numbers.
  - **Postgres**: statements are cancelled after 5 minutes (`DATABASE_STATEMENT_TIMEOUT_SECONDS`,
    0 = off; migrations are exempt). Pool sizes and lifetimes are settable per tier (Helm
    `database:` block).
  - **Bundled Valkey** gets `maxmemory 384mb` (`volatile-lru`), a 512Mi limit and no snapshots.
    **Workers** get 180 s to shut down. The probe installer refuses to install without cosign
    unless `OBZLY_PROBE_SKIP_SIGNATURE=1`. A new Compose install needs its passwords set in `.env`.
  - **Live Tail** stops when access to the project is removed and reconnects every 4 hours. Overly
    complex log filters are refused when a panel or alert rule is saved.
  - **Workers** hold at most an eighth of their memory limit in unwritten rows
    (`INGEST_BUFFER_MAX_BYTES`) and write them after 10 minutes instead of an hour, so expect more,
    smaller first-level segments. Shard consumers hold at most 50,000 unacked batches
    (`INGEST_MAX_ACK_PENDING`). The chart's worker memory request now equals its limit.
    JSON log messages are stored as sent rather than re-indented (`INGEST_COMPACT_JSON_MESSAGES`,
    on; `false` restores the old behaviour): the log detail view shows them indented and their
    patterns don't change, but a `message contains` filter written with the indented spacing
    (`"status": 500`) may stop matching new logs whose sender writes `"status":500`. For the minutes
    that workers still run 1.3.4 beside 1.3.5 api replicas, the JSON logs they write get a pattern
    of their own.
  - **Queries**: aggregate SQL runs on the queriers (`QUERY_SQL_DISTRIBUTED`), large queries run in
    pieces of at most `QUERY_FRAGMENT_MAX_MB` (512), and dashboard SQL, span and metric panels and
    Grafana range queries are shared across viewers for one step (`QUERY_RESULT_CACHE`), so a panel
    can be up to one step (at most 5 minutes) behind. Each project runs at most 24 log queries
    (`QUERY_PROJECT_CONCURRENCY`) and 8 SQL queries (`QUERY_SQL_PROJECT_CONCURRENCY`) at once; a
    panel over the limit waits 30 s, then gets 429. Percentiles over windows larger than one piece
    are approximate (within 1%) and say so.
  - **Compaction** sorts with up to 4 threads (`COMPACTION_THREADS`) and takes the busiest projects
    first; new log and trace files are ordered in 10-minute blocks.
  - **MCP query results** are uploaded in the background; during a rolling upgrade another replica
    answers 503 while an upload is pending and 410 if it failed (run the query again).
  - **Sites** download shared config only when it changed (`If-None-Match`); older Sites keep
    downloading it every time. The audit log list counts to 10,000 ("10,000+") and pages by cursor.
    Long traces and the Infrastructure tree scroll in their own box, and dashboards run 4 panel
    queries at once, the visible ones first.
  - **AI usage**: a worker builds hourly rollups for projects whose AI usage or LLM page was opened
    in the last 14 days (backfilling 31 days), and the overviews read closed hours from them.
    `AI_USAGE_ROLLUPS=false` reads raw rows as before.
  - **Trace filters**: new log, AI log and span segments get a trace-id filter file beside the
    segment (`<key>.traces`), and existing ones get it gradually, 20 segments per reconcile pass.
    Opening a trace or its logs reads only the segments that can hold it.
  - **Synthetics** shows uptime first and loads p95 on its own. Uptime and p95 over a day or a week
    are shared across viewers for up to 5 minutes (`QUERY_RESULT_CACHE`).
  - **Querier cache**: on a disk below its free-space reserve, a download no longer evicts files
    another download of the same query just fetched (queries failed with "No files found").

- **v1.3.6** - Google Cloud Storage and Azure Blob as object storage, and fixes. No migrations and
  nothing to configure. Upgrade the Sites first, then the control plane, then probes.
  - **"Filter by domain" accepts OTLP logs without an `Origin` header** (collectors, server SDKs)
    with a valid API key; before, it refused all of them. A request with an `Origin` or `Referer`
    must come from an allowed domain, and the HTTP log API still refuses requests without either.
    A control plane older than v1.3.6 doesn't pass `Origin` through its ingest relay, so an upgraded
    Site accepts relayed browser logs from any domain until the control plane is upgraded too.
  - **`gs://` and `azblob://`** work in `OBJECT_STORAGE_URL`, with GKE and AKS workload identity
    (see [configuration.md](../configuration.md#object-storage)). A URL with an unsupported
    scheme stops the process at start. Changing the URL doesn't move existing segments.
  - **`reconcile`** stops without changing anything when the bucket is missing or can't be listed.
    `--apply` also stops when more than half of the segments are missing, unless `--force` is given.
  - **A missing S3 bucket** now fails queries and deletes, where it used to count as missing or
    already deleted objects.
  - **Deletions the store refuses** (legal hold, retention lock) are retried hourly and no longer
    hold up the rest of the queue.
  - **Deletes with `?prefix=` in an `s3://` URL** use the prefix. Objects that earlier versions
    failed to delete stay in the bucket.
- **v1.3.7** - real user monitoring (RUM), see [RUM.md](../RUM.md), and fixes. Nothing is collected
  until a project admin adds a web app. Sites and the control plane run new migrations.
  - **Order:** in each Site the workers first, then the api, then the control plane, then the probes,
    and only then add a web app. A worker older than v1.3.7 files visitor events under logs. For the
    same reason, turn web apps off and let the ingest buffer drain before you roll back.
  - **Before a rollback**, also take the RUM host name off the public load balancer. v1.3.6 ignores
    `RUM_PUBLIC_HOSTS` and would serve the sign-in page, the UI and the API on it. Publish the name only
    after the upgrade.
  - **After a rollback:** while a Site runs v1.3.6, stored visitor data doesn't expire, and deleting a
    project there leaves its visitor events behind. Both are cleaned up after you upgrade again. If you
    will stay on v1.3.6, turn the web apps off and wait 14 days before rolling back (90 for the
    summaries, or delete the web apps to remove those at once).
  - **Storage:** visitor events have the same quotas as the project's logs, counted beside them, so a
    project with web apps can store up to twice as much.
  - **What to publish**, only if you use RUM: `/rum/v1/*` and, on a control plane,
    `/ingest/<siteId>/v1/rum` and `/ingest/<siteId>/v1/rum/config`; on a single install, `/v1/rum`
    and `/v1/rum/config`. Use a separate host name, set it in `RUM_PUBLIC_HOSTS`, and route only
    that host name from the public load balancer. Don't publish the rest of `/ingest/`. The Sites
    stay private.
  - **On a control plane**, the root admin turns on **Visitor data (RUM)** for each Site that may
    receive it. It is off by default.
  - **`TRUSTED_PROXIES`** must list the load balancer in front of the RUM paths, or all visitors share
    one address's limits.
  - **MCP:** tokens and connected apps that still have every toolset (from before v1.2.5) gain the
    RUM tools and can read visitor sessions. Edit the tokens to leave `rum` out; disconnect the apps
    and connect them again. All others need it turned on.
  - **Invalid relay tokens** on a Site's OTLP endpoints now get 503 instead of 401, so the sender
    tries again and the control plane doesn't remember a good key as refused. Either side can be
    upgraded first.
  - **Merges given up on** after 3 failed tries are tried again, spread over the first day after the
    upgrade, so expect more compaction work that day. A merge that took a worker down before may do
    so once more; it then waits days. From now on a merge that failed 3 times waits an hour, doubling
    to a day (a day, doubling to a week, if it took the worker down). From the second retry on it is
    halved each time, to leave the damaged file behind.
  - **Browser monitors** can keep a screenshot of every run. It is off until you choose it in a
    monitor, and needs the Site, the control plane and the probe on v1.3.7. Passed runs' screenshots
    are kept beside the failed ones, at most 2000 more per project
    ([SYNTHETICS.md](../SYNTHETICS.md#screenshots)).
- **v1.3.8** - pods stay within their data volume, and DuckDB recovers by itself. Sites
  and the control plane run one new migration, which adds a column.
  - **Own charts and manifests:** set `SCRATCH_DISK_LIMIT` on api, worker and querier pods to the
    `sizeLimit` of the `emptyDir` behind `/obzly-data` (e.g. `40Gi`). A pod can't see that limit, and
    without the variable it can still be evicted for passing it. The Helm chart and the manifests in
    `deploy/kubernetes/eks/ha` set it. Leave it empty where the volume holds the only copy of the
    segments (no object storage).
  - **Node disk:** the chart's `worker.dataSizeLimit` is now `20Gi` (was `10Gi`) and
    `querier.dataSizeLimit` `28Gi` (was `20Gi`). Values you set yourself stay; compare them with the
    split in [MEMORY_AND_SIZING.md](../MEMORY_AND_SIZING.md). On a worker below 20 GiB large merges may
    wait: raise it when the log says "A merge waits" again and again.
  - **Cache on api pods:** with the chart's `20Gi` the segment cache takes at most 7 GiB, so more
    segments may be read from object storage again. `api.dataSizeLimit: 40Gi` fits the defaults of
    cache, spill files and query results.
  - **Workers** delete local copies of uploaded segments when their part of the volume is full. Before,
    a worker's volume filled over days until the pod was evicted.
  - **Queries:** one that needs more disk than the pod has ends with 422 and asks for a narrower time
    range. Clients of the query APIs shouldn't retry it unchanged.
  - **`SPILL_DISK_BUDGET`** now covers all DuckDB handles of a replica, searches and merges included.
    If you lowered it for SQL queries, raise it again.
  - **Keep fast** computes SQL, span and metric panels for at most 2.5 of every 5 minutes, the quickest
    first. Slower ones run when someone opens the dashboard
    (`obzly_dashboard_warm_panels_total{result="skipped"}`).
  - **Watch** `obzly_scratch_disk_used_bytes` against `obzly_scratch_disk_limit_bytes`, and
    `obzly_duckdb_reopened_total`: if that keeps rising, one query keeps breaking DuckDB.
- **v1.3.9** - broker restarts keep the batches workers hold, and brokers send less traffic between zones.
  No migration.
  - **`INGEST_CONSUMER_REPLICAS`:** remove it, or set it to the value of `JETSTREAM_REPLICAS`. With any
    other value the pods now refuse to start; before, workers consumed nothing.
  - **Broker restarts on the old version:** if one restarted recently, wait until the workers have
    written what they hold (`INGEST_L0_MAX_AGE`, 10 minutes by default) before you upgrade. Until then
    a worker restart can still lose batches. Brokers on v1.3.9 don't have this problem.
  - **Compression** starts by itself once every worker and api replica has been able to read compressed
    batches for 10 minutes (`obzly_ingest_compression_active` turns 1), so not while old and new pods run
    side by side. Going back to an older version needs a step first: see [Rolling back](#rolling-back).
  - **Zones:** the Helm chart makes api and worker pods use the broker in their own zone, with three
    brokers on Kubernetes 1.31 or later (`broker.followZone: false` turns it off). With your own
    manifests, set `trafficDistribution: PreferClose` on the brokers' Service and `NATS_FOLLOW_ZONE=true`
    on api and worker pods; the manifests in `deploy/kubernetes/eks/ha` do. On an older Kubernetes,
    remove `trafficDistribution` from them. It only helps pods in a zone that has a broker. An open live
    tail can miss lines for the milliseconds of a move (`obzly_broker_zone_moves_total`).
  - **Collectors** keep working unchanged. To give them the disk buffer, generate their configs again in
    Data Sources and apply them. Each of logs, traces and metrics can use 1 GiB per machine (2 GiB on
    Windows; the **Disk buffer** field on Kubernetes), so check the free disk first.
  - **API keys:** switch collectors to the new key, wait until they have restarted and sent what waits on
    disk, and only then delete the old key. Data sent with a deleted key is dropped.
  - **Late rows:** queries over a range that ended over an hour before the oldest waiting batch arrived no
    longer read the brokers. Rows that arrive more than an hour late show there once a worker has written
    them.
  - **Postgres connections:** with `sslmode=verify-ca` and no root certificate (`sslrootcert`), the driver
    now also checks the host name in the server's certificate, for the app and the migrations. Before, any
    publicly trusted certificate was accepted. Set `sslrootcert` to your database's CA certificate; other
    `sslmode` values are unchanged. The driver no longer supports Postgres 14: use 15 or later.
  - **Valkey:** the bundled one restarts for a refreshed image (still 9.2.2). Ingest rides that out;
    sign-in and live tail wait for it.
  - **OBI** (optional eBPF bundle) is now v0.15.2. Obzly's upgrade doesn't touch a running one. With
    application traces on, applying the new manifests renames spans (gRPC, database, GraphQL, AI calls)
    and drops the port from `server_address`, so Service Map nodes named `host:port` become `host`.
    Try it on one cluster first. The network flow metrics keep their names.
  - **Watch** `obzly_jetstream_stream_oldest_batch_age_seconds`: up to `INGEST_L0_MAX_AGE` is normal. The
    `ObzlyIngestBufferBehind` alert in `deploy/observability/prometheus` warns at 45 minutes; raise it if
    you raised `INGEST_L0_MAX_AGE`.
- **v1.3.10** - collector options for Karpenter and full nodes, an Endpoints page, and one incident per outage.
  - **Migrations:** two, additive (incident columns, then indexes). The indexes are built without locking, so
    the previous version keeps working while the pods roll. The first new pod waits for them: about a second
    per million stored incident signals, more on a small database. Count them first:

    ```sql
    SELECT reltuples::bigint FROM pg_class WHERE relname = 'incident_session_signals';
    ```

    Above 50 million, build the large one by hand before you upgrade, or the startup probe may stop the pod
    before it is done; the migration keeps an index that is there. Let it finish before the upgrade:

    ```sql
    CREATE INDEX CONCURRENTLY idx_incident_session_signals_session_occurred
        ON incident_session_signals (session_id, occurred_at);
    ```

    Don't upgrade while `pg_dump` or another long transaction runs: building an index waits for it.
    Incidents pages may show an error once or twice until all `api` pods are replaced.
  - **Incidents:** an outage is now one incident that grows, not one per minute, and a failing synthetic
    monitor's incident is named after the monitor instead of `obzly-probe`. Older incidents stay as they
    were. Upgrade the probes too: they now send how often a monitor runs, which keeps the incident of
    one that runs less than every 15 minutes together. `INCIDENT_SESSION_RETENTION_DAYS` now counts from
    an incident's end, not its start.
  - **Collectors** keep working unchanged. To get the cluster agent's longer retries or the new options,
    generate the Kubernetes config again in Data sources and apply it.
  - **Karpenter:** a newly generated config also runs the collector on nodes Karpenter is removing, until
    the machine stops. Before, a collector that restarted there could not come back, and the last logs of
    that node were lost. Without Karpenter nothing changes.
  - **New nodes:** a newly generated config also sends what pods log before the collector starts on their
    node. Before, about the first 15 seconds were lost. Nodes that already run the collector go on where they
    were and send nothing twice. A first install on nodes in use also sends the logs their containers' files
    already hold (usually up to 10 MiB a container). To skip those, change `start_at` to `end` before the
    first apply. Once every collector is ready, change it back and apply again.
  - **Collector warnings:** a newly generated config no longer logs a warning for every log line that starts
    with `{` but isn't JSON (`error_mode: silent`). The logs that arrive are the same.
  - **Compression:** from 10 minutes after the last pod is upgraded, pods added later compress batches at
    once instead of after 10 minutes of their own.
  - **Ingestion status:** the runs of a CronJob are one source, also when the collector sends only the Job's
    name. Single runs stored before go a day after they were last seen; a CronJob that runs less often is
    listed again from its next run. The list holds up to 200 sources of each state (sending, quiet, stopped)
    instead of 200 in all, and the API's `totals` counts them all.
  - **CPU of `api` and `all` pods:** large queries (searches, SQL mode, traces, metrics) now follow the pod's
    CPU limit instead of using a thread for every core of the machine, which made uploads wait. From a 3 CPU
    limit on they also leave one CPU to incoming data. Quick text searches took about 20% longer
    with 4 CPUs in our tests, large SQL queries about half as long. Give `api` more CPU if queries feel slow.
    If you set `GOMAXPROCS` yourself below the CPUs a pod may use, queries now keep to it: remove it. SQL panels
    of dashboards marked *Keep fast* are refreshed on one thread.
  - **Memory limit larger than the machine:** such a pod now sizes itself for the machine (its memory less a
    quarter, at most 4 GiB), warns at startup and shows it in Settings → Health. SQL queries on it get less
    memory and spill or answer `429` earlier. Set the memory request equal to the limit.
  - **If you added tolerations by hand**, set **Tainted nodes** to match before you generate: applying a
    config without them removes the collectors from tainted nodes. `operator: Exists` without a key is
    **Run on every node, whatever its taints**.
  - **`/api/v1/system/health` now fails (503) while Postgres doesn't answer.** Before, it never asked. Before
    you upgrade, move everything that restarts Obzly or takes it out of traffic to another path, or a
    database outage hits every replica at once:
    - liveness probes, Swarm, autoheal: `/api/v1/system/live`;
    - load balancers and readiness probes: `/api/v1/system/ready` (disk and shutdown, not the database).
      On a `RUM_PUBLIC_HOSTS` name only `/system/health` answers, so check by the instance's address.

    The Helm chart and the Kubernetes manifests already do this. The image's own health check and the
    Compose examples now use `/system/ready`; change it in your copy of the Compose file. Keep uptime
    monitors on `/system/health`. The control plane shows a Site whose database is down as degraded.
  - **Obzly's own log lines** now have their level, and the time as RFC3339 in UTC:
    `time=2026-01-02T03:04:05.006Z level=INFO msg=...` instead of `time="2026/01/02 03:04:05" msg=...`.
    Change any parser you wrote for them. Routine requests of relayed ingest, probes and Sites are no
    longer logged when they succeed in time, and "Retention cleanup completed" only shows when segments
    were deleted (`segmentsDeleted` replaces `projectsCleaned`). The startup line about DuckDB memory is a
    warning only when `QUERY_MEMORY_FRACTION` is 0 or above 0.75.
  - **MCP:** search text that Obzly used to misread without saying so, such as `level = error` or
    `level IN (error, fatal)`, is now refused with the right form; put double quotes around plain text that
    looks like it. A slow query waits up to 45 seconds for clients that show progress. Failed calls are
    logged and audited with a more exact reason, so filters on the failure kind `refused` need the new names
    ([MCP_ACCESS.md](../MCP_ACCESS.md)).
  - **SQL mode errors** show the place in the statement and a hint, and no longer quote stored values.
    Not-a-number and infinite results, such as a rate over zero logs, are empty instead of failing the query.
  - **Very large values in SQL** are refused: numbers written in a query may ask for one text of at most
    1,000,000 characters (`repeat('a', 1500000000)`), and for at most 20,000,000 characters and list entries in
    all. DuckDB computes those before the time limit applies. This counts for saved panels and alert rules too;
    sizes that come from your logs aren't limited.
  - **Trace and span ids** sent as OTLP/HTTP with JSON are stored as sent. Before, they were stored as other,
    longer ids. Logs and traces stored before the upgrade keep those. Protobuf and gRPC were right.
  - **Alert rules on installs with separate `worker` pods** (not new): a log or metric rule reads what is
    already stored, and a quiet project's data can take `INGEST_L0_MAX_AGE` (10 minutes) to get there. Give
    such rules a window of 15 minutes or more. Fixed in v1.3.11.
- **v1.3.11** - alert rules see data that isn't stored yet, rows stored twice are merged into one, and many
  fixes in log patterns, web analytics, infrastructure, cloud cost and cloud posture. Migrations run by
  themselves; some collector files should be created again.
  - **Upgrade in this order: Sites, then the control plane, then the probes.** The cloud fixes need v1.3.11
    probes, and new probes keep working with an older Site. Roll back the other way round. The migrations only
    add columns and tables, are quick, and can stay after a rollback. Finish the worker rollout quickly: while
    v1.3.10 workers still run, they can send a false or extra log pattern alert.
  - Don't upgrade while `pg_dump` or another long transaction runs: the migrations wait for it, and what reads
    or writes the same tables (web analytics, cloud cost and posture) waits behind them.
  - **After a rollback of the probes**, each one reads its cost history once more, as in the first refresh
    below: v1.3.10 can't use the progress that v1.3.11 saved. AWS charges for those requests again.
  - **After a rollback of the workers** the old alert problem is back: within about 5 minutes, v1.3.10 can fire
    "no data" and "fewer than N" alerts for projects that do send data. Silence those before you roll back. If a
    backlog is waiting, let it go down first or give the workers more memory: in one of two tests a v1.3.10
    worker with 3 GiB was killed for memory right after the rollback. It restarts, and no data is lost.
  - **Do these once after upgrading:**
    - Create the Kubernetes collector file again in Data Sources and apply it, to store a stack trace as one
      log and to give plain-text errors the level error. Existing files keep working. You then get fewer and
      larger logs, a second or two of extra delay, and more logs with the level error: check alerts that count
      lines or errors. **Join stack traces** turns it off. The collector warns once at start about batching
      twice; that is expected.
    - Copy the new collector configuration for Nginx, Apache, HAProxy, Traefik, Envoy, IIS and MongoDB. The
      old ones store every line with the level info, also failed requests, and the old HAProxy one sent no
      request details. With the new ones 5xx lines are errors and 4xx lines warnings: check alerts that count
      errors. For response times add `$request_length $request_time` to the end of the Nginx log format, or
      `%D` to Apache's.
    - Check **Project settings > Retention & sampling**: a rule marked "Broad" matches every message with the
      same JSON keys. Delete it and add narrower rules on **Logs > Volume & noise**.
    - If a firewall or ingress limits methods on a Site, allow GET and PUT next to POST on `/v1/cloud/cost`, and
      GET next to POST on `/v1/cloud/posture`. While it answers the GET for cost with 403, cost isn't refreshed.
    - Create the AWS WAF collector file again and apply it: it replaces the values of the headers
      authorization, cookie, x-api-key, x-obzly-key and proxy-authorization with REDACTED (logs already stored
      keep them). When several accounts or regions send to one project, give each its own **Service name**.
      Then create the **AWS WAF** dashboard preset again: it asks for the service and has a dropdown for the
      web ACL. Existing dashboards stay as they are, and a Site before v1.3.11 gets no dropdown.
    - Look at dashboards with variables: in a log filter, a variable without a value now means all logs, as in
      PromQL. Such panels were empty until someone chose a value.
    - If a load balancer and the server behind it both send access logs, turn off **Count in totals** for one
      of them in the Web analytics settings.
  - **Log patterns** are grouped by new rules (version 4): addresses, dates, URLs and colour codes no longer
    make a pattern each, JSON logs are told apart by their message, and health checks have their own pattern.
    - For 7 days, New and Dropping leave out patterns that only changed their grouping. The change itself
      starts no alerts; a spike in a regrouped pattern may be missed for about 30 minutes.
    - Saved searches, dashboards and alerts on an older pattern keep working. Hashes written by hand in SQL
      don't: update them.
    - Pattern alerts fire less often: small changes and lines that come at the same time on other days are
      ignored, one incident is one alert, and a project with little history shows "waiting". A silence made
      on a pattern alert now holds when the pattern goes from new to spiking.
  - **Log sampling** never drops lines with a status of 500 or more, with panic, fatal, traceback or
    exception, or AI events, so some projects store more. Rules can cover logs without a service; after a
    rollback those rules match nothing and the logs are kept.
  - **Volume & noise:** "Lines / day" is the last 24 hours, not a weekly average. The comparison with a usual
    day is missing for about 7 days.
  - **Web analytics** numbers change from the upgrade on: monitors, load tests and more AI agents count as
    crawlers, Requested URLs lists only GET requests that answered, and visitors behind a private load
    balancer are told apart. Stored hours keep their old numbers. Changes in percent now compare the same
    hours of the period before, and the page names both periods; an older control plane shows no change for 7
    and 30 days. Hourly summaries run only for projects whose report was opened in the last 30 days, can be
    switched off in its settings, and count late logs again.
  - **A request whose handler crashes** now gets a 500 instead of an empty 200, so 5xx rates can rise although
    nothing new is broken. Crashes in background work are logged as "Background work panicked" instead of
    restarting the pod: consider an alert on that text.
  - **Infrastructure:** deleted cloud resources and replaced nodes leave with a Terminated entry and a reason.
    Resources of a deleted or paused connection leave after about half an hour. Some health colours change
    (databases in maintenance are green, full ones red). What the probe can't read any more shows as not
    reporting, and the connection as "Partly scanned". An AWS connection whose role is in another account shows
    an error but keeps sending.
  - **AWS cost export role:** the template now allows `<prefix>/` only. If the stack's ExportPrefix starts or
    ends with a slash, enter it without, or CloudFormation refuses the update. Deployed stacks keep the wider
    access until you update them.
  - **Cost:** the first refresh reads history once more (up to 90 days from the billing API, 13 months from an
    export; AWS charges $0.01 per Cost Explorer request). Later the probes share their progress on the Site.
    - Totals can change: late taxes, fees and corrections are included, "This account only" leaves out other
      accounts, gaps show as missing, and last month is final from the 6th at the earliest.
    - Projections can rise and budgets can alert that didn't before. Budgets on a tag or region without the
      data say "not available" instead of 0. Some service names from the billing API change, mainly EC2.
    - Connections deleted before v1.3.11 count until an admin uses **Remove data** in the cost data status.
  - **Cloud posture:** some findings resolve once at the first refresh, and new ones can open where Security
    Hub is on but evaluates nothing, or had more than 20,000 results in a region. Scores can move one step.
    Suppressions in Security Hub are followed. Projects with posture alerts get a second one, "Cloud posture
    not read". A connection with more findings than a Site can store (about 170,000 or more) now says so.
  - **AWS regions blocked by the Organization** (a service control policy) are left out. The connection's
    status and the posture Coverage tab name them, and the connection no longer shows "needs permission" because of them. Until the probes run v1.3.11,
    "Cloud posture not read" can fire for these regions.
  - **Azure recommendations** failed with an error 400 in earlier versions. They appear at the first refresh.
  - **Azure without the Reader role:** what isn't found any more counts as deleted, done or fixed only where
    the identity can read those resources. Before, taking Reader away or narrowing it marked disk and public
    IP recommendations as done, closed the baseline's posture findings and removed resources from the
    inventory. The inventory (when nothing is found), the idle checks and posture now name the missing
    "Reader role": assign it again. A resource group's Reader isn't enough for the idle checks and posture.
  - **Alert rules on installs with separate `worker` pods:** log, trace and metric rules now count every row
    Obzly has accepted, also those still in the ingest buffer. Before, a short window could miss a quiet
    project's data, or fire because "nothing arrived". Once **all** workers run v1.3.11, rules no longer need a
    window of 15 minutes or more. Until then keep it: a v1.3.10 worker may still evaluate them. A v1.3.11
    worker keeps the rules it has while it reaches the brokers, so old and new workers don't take turns. If the
    brokers restart meanwhile, a v1.3.10 worker can take rules over for a short time, and an alert may fire or
    resolve and change back: let the broker rollout finish before the workers roll. `SERVICE_MODE=all` saw
    these rows already.
  - A worker may judge a rule as of up to a minute ago (never more than the rule's interval), so an alert
    can come that much later. In a logs SQL rule `now()` and the like are that time too. When it can't read
    what is waiting (the brokers don't answer or are slow, or there is more than about 64 MB a project), the
    rule keeps its state or is judged as of an earlier time, and its last error on the Alerts page says so.
    A new or changed rule first waits up to 2 minutes for the newest rows, shown as "waiting".
    A very busy project whose data several workers store can have more than that waiting in normal operation,
    as each of them holds up to 64 MB: its rules can then be a few minutes late.
  - **Limits that remain:** (1) a rule whose window is no longer than its interval can miss up to about a
    minute of data now and then, so make the window at least a minute longer than the interval. (2) After a
    broker outage, "fewer than N" rules can fire until senders have delivered what they queued: give them a
    hold time (**For**) of a few minutes. (3) Data that senders deliver after its own time has left the window
    is still not seen. (4) Incidents: when workers were down for about 14 minutes or more, some errors from
    that time never get into an incident, as before. They are stored, and alert rules and searches see them.
  - **Workers** now read waiting rows from the brokers for alert rules, one project at a time. In our tests
    with about 50 rules they used up to about 450 MB more memory while catching up after an outage (290 MB on
    average, before the memory changes below), 12 to 20% more CPU in normal operation, and some disk under
    `LOGS_DATA_DIR/tail`. Watch worker memory if its limit is 3 GiB or less.
  - **Alert rules of other projects** no longer wait for one that is far behind: its rules are evaluated on the
    side, and the rest go on every 10 seconds. Its own rules catch up within about a minute of the workers.
  - **Logs SQL:** `WHERE timestamp > now() - INTERVAL 5 MINUTE` now works in SQL mode, panels, alert rules and
    the MCP tools. It failed before with an error about types. The time is UTC, and in an alert rule it is the
    time the rule is judged at. Queries that already worked give the same results.
  - **Worker memory after an outage:** workers could be killed for memory when they came back to a long
    backlog. They now give freed memory back, keep room for merges, and size merges by the pod. A merge pass
    may wait up to 2 minutes while memory is short. Workers under 2.5 GB do one merge at a time, and look for
    incidents between merges, so the merges after midnight UTC take longer there. Nothing to configure. If you
    set `GOMEMLIMIT` on workers, remove it, or they don't keep that room. Give a worker 2 GiB or more (the
    chart's default is 3 GiB): at 1 GiB a busy one has almost no memory to spare.
  - **"duplicate message id is in process" (503):** after an overload or a broker change, senders could be
    refused for up to 10 minutes. The API now waits a moment and asks again, and if the broker has lost the
    batch it asks the brokers for another leader (a warning in the API log). Senders see no change.
  - **Fewer rows stored twice:** a worker no longer writes a batch again that a broker sent it a second time.
  - **`ALERT_EVAL_SHARDS` above 1** (the default is 1): a worker now keeps the shards it has, so the one that
    starts first can hold them all and do all the rule work until it stops. Size every worker for that.
  - **Flush metrics** (`obzly_segment_flush*`, `obzly_writer_*`) no longer count the temporary files that
    queries and alert rules read waiting rows from, so `api` pods show far fewer flushes than before.
  - **Watch** `obzly_alert_evaluations_total`: `read="postponed"` or `read="behind"` rising for long means workers
    are behind or can't reach the brokers.
  - **Rows stored twice:** a worker that dies right after storing a batch makes another one store it again.
    The final merge of a day now also keeps only one of the two; before, only the first merges did. Rows
    are never dropped without a stored copy. `obzly_compaction_repeated_rows_total` counts the copies left
    out, and those logs, spans and samples are counted once from then on.
  - **What stays twice:** copies in files that were already final before the upgrade, and copies that end in
    two final files, until retention deletes them. The second happens mostly to projects that store more
    than about 10 GB of logs, spans or metrics a day (compressed).
  - **Workers** spend a little more CPU on the final merges: about 10% for logs and up to half for metrics,
    in our tests.

## Order

1. **Each Site first**, then the control plane last: the control plane ships the UI and must not
   be newer than the Sites it proxies by more than one version.
2. Within a Site: brokers one at a time (the PodDisruptionBudget allows one), then workers, then
   api and queriers. Migrations run at startup, under a lock, on whichever pod starts first;
   the others wait. Startup probes allow 10 minutes for them and for the brokers to accept the
   ingest streams (a broker rebuilding a full stream can take that long).
3. After each Site: Upgrade status shows the new version, schema up to date.

With Helm: `helm upgrade obzly deploy/helm/obzly -n obzly -f values.yaml --set image.tag=vX.Y.Z`.
The chart rolls brokers one pod at a time and keeps generated tokens.

## Rolling back

To the previous release only. Its pods see the newer schema as one release ahead (a warning) and
keep working: migrations are additive (expand first, contract a release later). Rolling back two
releases is refused by Upgrade status as a blocker; restore Postgres instead
([backup-restore.md](backup-restore.md)) if you must.

From v1.3.9 to an older version, first set `INGEST_COMPRESSION=off` on every pod and check that
`obzly_ingest_compression_active` is 0. Then wait at least 15 minutes, until
`obzly_jetstream_stream_oldest_batch_age_seconds` is lower, for every stream, than the time since the last
pod changed: older workers drop compressed batches they still find in the buffer.

## After

Watch for 20 minutes: worker memory and restarts, the ingest buffer draining, query latency
(`deploy/observability/`). Then the next Site.
