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

## After

Watch for 20 minutes: worker memory and restarts, the ingest buffer draining, query latency
(`deploy/observability/`). Then the next Site.
