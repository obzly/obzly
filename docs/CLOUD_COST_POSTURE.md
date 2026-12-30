# Cloud cost and security posture

Status: approved 2026-11-09 with its UI mock; built and shipped in v1.1.0, in three milestones (see
[Build phases](#build-phases)). It adds the **cost** and **posture** uses to the cloud connections
from [`INFRASTRUCTURE.md`](INFRASTRUCTURE.md).

## Goal

For the AWS accounts and Azure subscriptions Obzly already reads for inventory:

- **Cost:** what each account, service, region, resource and team spends, by day, month, quarter or
  year; forecasts, budgets and anomalies.
- **Posture:** misconfigurations measured against CIS, AWS Foundational Security Best Practices
  (FSBP) and the Microsoft cloud security benchmark (MCSB), with history and coverage.
- **Recommendations:** savings from rightsizing, idle resources and commitments (Savings Plans,
  Reserved Instances, Azure reservations and savings plans), and a ranked plan to improve posture.

Obzly stays read-only: it never changes a resource and never buys a commitment.

## Rules that keep cost, inventory and posture consistent

1. **One registry, one identity.**
   - Cloud connections are the only list of accounts and subscriptions; there is no separate
     "billing accounts" list.
   - Every cloud resource has one key: its AWS ARN, or its Azure resource ID lowercased at ingest.
   - The same key joins the inventory asset, its cost rows (FOCUS `ResourceId`) and its findings
     (OCSF `resources[].uid`, Defender `resourceId`). The asset drawer shows all three.
2. **Cost is read once per billing scope.**
   - A connection to an AWS management account or an Azure management group reads the billing data
     for all its members.
   - A member account's connection shows "Cost via Contoso-Payer" and never reads cost itself, so
     nothing is counted twice.
3. **One source per day, and the source is always shown.**
   - For each connection and day, cost comes from either the export or the API, never both. In
     Automatic mode, export rows replace API rows for every day the export covers.
   - API rows are mapped into the same FOCUS columns, so screens don't change with the source.
   - Every figure carries:
     - Billed or Effective (amortized);
     - its currency: totals are never added across currencies, never converted, and shown per
       currency;
     - its source;
     - its freshness. Days the provider hasn't finalised are marked estimated.
4. **One posture source per connection, region and standard:** native (Security Hub or Defender for
   Cloud), the Obzly baseline, or "not covered". A finding never appears twice. The Coverage view
   says why each fallback happened.
5. **Unknown is never zero or pass.**
   - Each use and section reports OK, Stale, Throttled, Needs permission (naming the missing
     action) or Not enabled.
   - A failed section keeps its last good data and is marked stale.
   - Periods a source can't provide show "n/a", never 0:
     - cost older than the API keeps;
     - single-resource cost older than 14 days;
     - posture before it was turned on.
   - Findings resolve only in scopes that were scanned successfully.
6. **Findings have a lifecycle:** open → resolved → reopened. Suppressing one needs a reason and can
   have an expiry date, after which it reopens. Every change is kept as history.

## Where things run

| Part | Runs on | Does |
| --- | --- | --- |
| Cloud connection, wizard, templates | Control plane | Uses, data-source choices, permissions per use, Test access per use |
| Collection | `obzly-probe` (the connection's probe group) | Reads exports and APIs with the connection's identity, runs baseline checks, sends results |
| Storage, lifecycle, recommendations | The Site that owns the connection's destination project | Builds tables from the probe's batches, runs anomalies and recommendations, evaluates budgets |
| Cost and Posture tabs | Control plane | Fan out to Sites through the proxy, like Infrastructure; merge per currency |
| Saved views | Control plane | Per user, optionally shared with one of the owner's organizations |

- **Delivery:** the probe posts each batch to the destination Site's `POST /v1/cloud/cost`
  (gzip JSON), authenticated with the destination project's API key like its other ingest. The
  key needs the **Cloud data** scope (`cloud`), since a batch replaces stored days: a plain ingest
  key, the kind every collector holds, is refused with a 403 that names the scope. New keys get
  the scope only when the creator ticks it (Site → project → API keys, or the destination drawer
  when it creates the key); an admin can turn it on or off for an existing key there, and keys
  created before v1.2.5 have it. Advice (`POST /v1/cloud/advice`) and posture use the same
  check. It goes straight to the Site, never through the control plane. Inventory keeps sending metrics;
  cost rows aren't telemetry, so they get their own receiver rather than riding on log records.
- **Batches:** each delivery is a batch with an ID, the days it covers and chunks of at most
  20,000 rows, each numbered `seq` of `total`. The Site stages chunks and applies a batch only
  once all of them have arrived, replacing that connection's and source's rows for those days in
  one transaction. A half-delivered batch changes nothing, and resending a chunk is harmless.
  For a day an export covers, the export's rows replace the API's.
  - The batch is applied outside the probe's request, one chunk in memory at a time, one batch per
    kind and pod at a time. The last chunk is answered `applied: true`, or `applying: true` when it
    takes longer than 15 seconds: the probe then sends that chunk again until the batch is applied.
    A batch whose pod went away is applied by another replica within minutes.
  - The Site remembers the IDs of applied batches for two days, so a chunk sent again after a lost
    answer is recognised. An incomplete batch is dropped after an hour without a new chunk.
  - A project may have 2 GiB of cost, 128 MiB of posture and 64 MiB of advice waiting (uncompressed);
    beyond that the Site answers 429 and the probe tries again later. A batch that alone is larger
    is refused with a 413 and its chunks are dropped, so other connections don't wait for them.
  - The probe tries each chunk up to five times. When a refresh still doesn't arrive, the next one
    comes after 15 minutes, then after twice as long each time, up to the usual interval.
- **Progress:** how far a connection's cost was read (days, export files, when recommendations were
  read) is kept on its Site: `GET` and `PUT /v1/cloud/cost`, same key and scope. Whichever probe
  instance reads the connection next goes on from there, also after a restart with an empty disk,
  instead of paying for the same Cost Explorer calls again. The probe asks for it first, so while a
  Site is unreachable nothing is read. With a Site before v1.3.11 the probe keeps it on its own disk.
- **Data volume:** daily cost rows at resource level for a few thousand resources are a few
  million rows a year. That fits Postgres with monthly partitions. Moving them to the segment store
  is an open question for very large estates.

## Cost

### Data source, chosen per connection

| | Automatic (default) | Export only | API only |
| --- | --- | --- | --- |
| How | FOCUS export once it lands; the billing API fills in until then, and if the export stops | FOCUS export | AWS Cost Explorer API / Azure Cost Management query API |
| Cost to you | Export storage, plus a few API calls at the start | Export storage, usually cents a month | AWS: $0.01 per request (each page counts), plus a per-usage-record charge for hourly or resource-level data. Azure: free, but throttled per tenant |
| Resource level | Yes | Yes | No: Obzly reads the APIs by account, service and region (AWS has resource level for 14 days only, as a paid opt-in) |
| Amortized (effective) cost | Yes | Yes | AWS: `AmortizedCost` metric. Azure: `AmortizedCost` type |
| History | From the export's start; AWS and Azure can backfill | Same | AWS: 13 months (38 months at monthly granularity with multi-year data on). Azure: per query range |
| Setup | Bucket or storage account, and the export | Same | None beyond the role |

The wizard shows these as cards with a live monthly estimate. For Cost Explorer it's the refresh
rate times one request per account in scope plus one forecast, at $0.01 each, with the one-off
90-day backfill noted beside it. Obzly reads Cost Explorer by account, service and region only, so
it never turns on (or pays for) resource-level API data; single resources come from the export.

The source can be changed later without losing history.

### FOCUS as the one schema

- **AWS:** Data Exports with the **FOCUS 1.2** table. FOCUS 1.0 is hourly only; 1.2 adds daily and
  monthly granularity. Daily is the default; hourly only where the commitment planner needs it (see
  below). Parquet to S3, delivered daily.
- **Azure:** Cost Management exports of type `FocusCost` ("Cost and usage details (FOCUS)") to a
  storage account, daily, Parquet. Backfill: up to 13 months from the portal, longer through the
  REST API.
- **Columns kept:**
  - when and who: `ChargePeriodStart`, `BillingAccountId`, `SubAccountId`;
  - what: `ServiceName`, `RegionId`, `ResourceId`, `ChargeCategory`, `PricingCategory`;
  - money: `BillingCurrency`, `BilledCost`, `EffectiveCost`, `ListCost`;
  - commitments: `CommitmentDiscountId`;
  - tags: only the tracked tag keys, never all of them.
- **Grain:** the probe aggregates the export to one row per day and per those dimensions before
  sending. Raw line items stay in the customer's bucket.
- **API mapping:**
  - Cost Explorer `UnblendedCost` → BilledCost, `AmortizedCost` → EffectiveCost;
  - `LINKED_ACCOUNT` → SubAccountId;
  - Azure `ActualCost` / `AmortizedCost` → the same.

### Collection

- **Exports:**
  - The probe lists the export prefix and reads each billing period's files.
  - A provider rewrites a month's files when it restates them, so a new file set for a period
    replaces that period's rows. A month whose files didn't change isn't read again.
  - "This account only" keeps an AWS export's rows of the connection's own account; the scan reports
    how many other accounts were left out.
  - A line dated outside its billing month (late usage, a fee) is counted on the month's nearest
    day, so the bill adds up; the scan reports how many lines and how much.
  - Files don't say when a month is closed, so last month isn't shown as final before the 6th.
- **API:**
  - the first refresh reads 90 days; in Automatic mode that includes the days before the export's
    first one;
  - later ones go on from the last day that arrived, at least the last 5 days, so an outage leaves
    no hole (up to 90 days);
  - once a day the whole open month is reread, and last month until the provider has closed it:
    taxes, support fees and credits are booked on its first day and change until then. AWS marks
    such days as estimated; Azure doesn't, so there last month counts as open until the 5th. After
    a long outage it goes back to the first month that wasn't read since it closed;
  - payer accounts are filtered by `LINKED_ACCOUNT` per member;
  - Cost Explorer's `End` date is exclusive;
  - forecast = the provider's, for the day it is read and the rest of the month. The Site adds the
    cost before that day (see Budgets and anomalies).
- **Rate limits:**
  - one cost refresh at a time per payer or tenant, because limits are shared there;
  - provider retry-after headers are obeyed;
  - Azure POST queries need retries switched on per request;
  - a 429 marks the section Throttled, never "0 rows".
- **Recommendations, commitments and purchase options** are read weekly, after a cost refresh, by
  the connection that reads cost, to keep API charges down:
  - AWS: about 75 Cost Explorer requests a week (about $3.20 a month, shown in the wizard), plus
    Compute Optimizer and EC2 describe calls, which are free;
  - Azure: Advisor, reservation and savings plan recommendations, free but throttled.
  - They go to the Site's own `POST /v1/cloud/advice`, chunked like cost and posture batches.
  - Each part (rightsizing, Obzly checks, commitments, planner) reports ok, not enabled, needs
    permission or error. A part that isn't ok keeps its last good data on the Site.
  - The refresh says which accounts and regions each part read in full. Only those are replaced, so
    an account that couldn't be read loses nothing and its recommendations don't count as done.
  - A part that failed is read again at the next cost refresh, then once a day, only where it
    failed. Cost Explorer is left for the next weekly refresh once it was called: each call costs.
  - A refresh that a restart or a config change cuts off after its paid calls is still sent, and
    only the free rest is read again.
  - Data of an account or region the connection no longer covers is removed. That needs a complete
    account or region list; a list that failed or was cut short removes nothing.

### On the Site

- **Tables:**
  - `cloud_cost_daily`: partitioned by month. Keys: connection, source, day, billing account,
    sub-account, service, region, resource key, charge and pricing category, currency. Amounts:
    billed, effective, list. Also tracked tags and an `estimated` flag.
  - `cloud_cost_sources`: per connection, source and period: last file or call, rows, final or
    estimated, the ranges of days that arrived (a gap between them isn't covered), and section status.
- **Money:** stored as `NUMERIC(20,6)`, never floating point.
- **Tracked tags:** the keys to group and budget by. They are set on the control plane and sent to
  probes in the connection config.
- **Names:** the billing API and the export name some things differently. When a connection has an
  export, EC2 rows of the API take the export's service name; Azure regions and subscription IDs
  are written one way, whatever the source.

### Connections that go away

When a connection is deleted, reads its cost through another one from now on, or sends to another
destination, its stored cost would be counted next to the one that replaces it.

- The control plane keeps the change for 90 days (`cloud_cost_retirements`) and gives it to the
  probe group (`retiredCost` in its config), which tells the Site.
  When that group is deleted too, only groups that already use the destination get it: anything else
  would hand them its API key. Without such a group, use **Remove data**.
- The Site then removes an account's day only where another connection has the same account and day:
  one of the project that still reads cost, or the same connection in the project it moved to. Days
  nobody else has stay as history. Its forecasts and recommendations go. A connection that delivers
  again is an ordinary one again.
- It is compared again after a delivery of days it still has cost on (`asked`), and marked done
  (`cleaned_at`) only once its rows are gone, so a pass that is cut short is picked up again.
- In the Overview's Data status it shows "No longer connected". **Remove data** (admins) deletes all
  that is left, for good; that is also the way to clean up connections removed before v1.3.11, or
  moved to another Site.
- A move to another destination of the same project (a new API key, say) changes nothing. Neither does
  a move to or from a destination that doesn't say its Site and project: it may be the same one, so
  use **Remove data** if it isn't.
- A disabled connection keeps everything. Two connections that both read the same account are not
  touched: nothing says which one is meant.

### Views

- **Overview:**
  - month to date, forecast and last month, each per currency;
  - pace against last month: both months up to the last day that is complete for every connection,
    so days still on their way don't read as savings; no comparison when either month has a gap;
  - budget status;
  - daily trend with estimated days dashed and anomalies marked;
  - top services, accounts and tags;
  - a data-status strip (source, freshness, stale sections).
- **Explorer:**
  - **Range:** presets (this month, last 30 days, last month, this quarter, last quarter, last 6
    months, year to date, last 12 months, last year, all history) or custom dates.
  - **Period:** daily (ranges up to 92 days), monthly, quarterly or yearly. Cut-short periods are
    labelled "to date" or with their dates.
  - **Filters:** provider, account, region, service, resource, tracked tags. Each is a multi-select
    that only offers values matching the other filters, so picking Azure leaves only Azure values,
    with "For Azure · Show all providers" to lift it. Selections that stop matching are removed, with
    a note.
  - **Group by:** any filter dimension, or charge category.
  - **Display:** a stacked chart (top 7 + Other) and a table with one column per period, a total and
    a share, one per currency.
  - **Drill-down:** click a row to filter to it and go one level deeper; resource rows open the
    asset. Copy as CSV.
- **Saved views** (Explorer and Posture Trends):
  - named, private or shared with one of the owner's organizations (a user in none counts as the
    Default organization's), read-only to its other members, who can save a copy;
  - preset ranges stay relative; custom ranges keep their dates;
  - "Edited" shows with Update and Revert; one view per tab can be the user's default.

### Budgets and anomalies

- **Budgets:**
  - monthly, per provider, account, region, service or tracked tag, in one currency;
  - checked against the month-end projection, worked out per connection as on the Overview: what it
    cost before its provider's forecast starts plus that forecast. Without a forecast read in the
    last 3 days, it is the cost of its complete days plus their average over the last 7 for every
    day after them. The answer says which (`forecast`, `run-rate` or `mixed`); a filtered budget always uses the average;
  - a connection that stopped reading cost counts with what it spent;
  - tags and single resources exist only in exports, and the Azure query API has no regions for a
    management group. Cost without them isn't counted as untagged or as zero: the budget's
    `coverage` is `none` (shown as n/a) or `partial`;
  - alerts at a threshold and when over, through managed Site alert rules (as AI budgets do) to
    shared channels;
  - an alert fires when the status changes, not on every refresh.
- **Anomalies:**
  - per service and per account total;
  - each day is compared with the median of the same weekday over the previous 8 weeks, using a
    robust z-score (median absolute deviation);
  - at least 4 of those weeks must have been delivered. With cost in fewer than 4 of them, delivered
    weeks without any count as zero, so a service that starts is flagged as new spend: once, on its
    first day, and not again unless it doubles;
  - a service with cost every week that then has none is flagged once, on the first day without,
    once that day is final and a later one has arrived;
  - flagged when z ≥ 3.5 **and** the change is at least 10% **and** at least 50 in the account's
    currency;
  - a drop on an estimated day is never flagged;
  - recomputed only when the cost section refreshed successfully;
  - each alert says why it was flagged.

## Posture

### Source, chosen per connection

| | Automatic (default) | Native only | Obzly baseline only |
| --- | --- | --- | --- |
| How | Native where it is on and readable, the baseline elsewhere | Security Hub / Defender for Cloud | Obzly's own checks |
| Cost to you | Native charges where native is used | AWS: about $0.001 per check (cheaper per check above 100,000 checks), plus AWS Config. Azure: foundational CSPM is free; the Defender CSPM plan is billed per server, storage account, database and serverless resource | No service charge; read-only API calls |
| Coverage | Full where native, baseline elsewhere | Regions or subscriptions without it are not covered | The baseline set, smaller than native |

### Native findings

- **AWS Security Hub:**
  - read with `GetFindings` (ASFF, generally available) per region: `DescribeHub` says whether it's
    on, `GetEnabledStandards` which standards are; `GetFindingsV2` (OCSF) stays an option once it
    leaves preview;
  - filtered to Security Hub's own control findings (`ProductName` Security Hub, active, passed or
    failed) of the connection's account and the region, so an administrator account's member
    accounts and linked regions aren't mixed in; failed ones are read first, passed ones for the
    scores;
  - more than 20,000 failed findings in a region is an error for that region: nothing resolves and
    its score waits until all can be read;
  - a finding suppressed in Security Hub is suppressed here too (reason "Suppressed in Security
    Hub"), and open again once it no longer is. A user's own suppression is never changed;
  - a finding's control is its consolidated `SecurityControlId` (e.g. `S3.8`); CIS numbers come
    from its related requirements ("CIS AWS Foundations Benchmark v3.0.0/2.1.4");
  - only FSBP and CIS AWS are mapped; other enabled standards are left out.
- **Azure:** Resource Graph queries over `securityresources` (Defender assessments) per
  subscription: which were evaluated, then the unhealthy ones, mapped to the Microsoft cloud
  security benchmark, which Defender assesses by default. A subscription with no assessments counts
  as "not enabled". Azure scopes are whole subscriptions.
- **On but not evaluating:** a region where Security Hub is on but gives no result for any control
  the baseline knows (AWS Config off, or just turned on) counts as "not enabled" with that reason,
  and Automatic mode uses the baseline there.
- **Detection:** the probe records per region (AWS) or subscription (Azure) and standard whether
  native is on and readable, which feeds the Coverage view and Automatic mode.
- **Account-wide controls** (IAM, CloudTrail, S3 account settings) come from Security Hub wherever
  it runs; the baseline reads them when no region of the account has it.
- **After the native service is turned on:** in Automatic mode the baseline looks again at what it
  found before, for the controls the native service doesn't evaluate (Security Hub's default
  standard has none for a port 22 open to the world; Defender's have other names). What was fixed
  resolves, nothing new is opened. The probe sends this apart from the rest (`recheck`), so a Site
  before v1.3.11 ignores it. If the read fails, those findings stay as they are.

### Obzly baseline

- **What it is:** a catalog of checks written in **CEL** (the expression language Kubernetes uses
  for admission policies), one file per check.
- **What a check holds:**
  - the resource type;
  - the CEL expression;
  - severity;
  - the standards and controls it maps to (structured `{standard, version, control}`, not free
    text);
  - remediation as CLI, IaC and console steps;
  - pass and fail fixtures, tested in CI.
- **Where it runs:** in the probe, against the configuration it already reads for inventory, plus
  the extra calls `SecurityAudit` allows.
- **What leaves the probe:** only the results: finding, evidence fields and resource key. Raw
  configuration never does.
- **Collect less:** sensitive values (user data, environment variables, parameters) are never
  collected. A check that needs them looks at a yes/no fact (e.g. "has environment variables").
- **Size:** v1.1.0 starts with 19 checks (12 AWS, 7 Azure) on the most cited controls: public
  access, admin ports open to the internet, encryption, the root user, CloudTrail and IMDSv2. The
  catalog grows release by release towards about 120.
- **Identity:** an AWS check uses the FSBP control it stands in for (e.g. `EC2.8`) as its control,
  so a finding keeps its history when Security Hub is turned on or off; an Azure check uses its own
  ID, as Defender's assessments have no shared control ID.
- **Unknown is never a pass:** a fact the probe couldn't read fails the check with the error as
  evidence, and a scope whose reads failed resolves nothing.
- **Why CEL and not Rego:** it is small, side-effect free and fast enough to embed in the probe, and
  the people who write the checks already know it from Kubernetes.

### Findings

- **Delivery:** the probe posts each refresh to the Site's `POST /v1/cloud/posture` with the
  project's API key (with the Cloud data scope, as for cost), in chunks of up to 5,000 findings; the Site applies it once every chunk has
  arrived, like cost.
  - **Size:** 128 MiB holds about 260,000 findings (170,000 with long evidence). With more, the
    connection's status says "too many findings to store", the last stored findings stay, and the
    probe reads again at the usual interval, or soon after the connection covers something else.
    Limit it to fewer regions, or split its accounts over several connections.
  - **Another probe instance** that takes a connection over notices within an hour. It asks the Site
    when the connection was last read (`GET /v1/cloud/posture`) and waits for the rest of the interval.
- **`posture_findings`:** one row per connection, control and resource key (the source is a column,
  so it can change). It holds:
  - severity and status;
  - first seen, last seen, resolved at;
  - suppression: reason, until, by;
  - evidence (small);
  - the standards and controls.
- **Resolving:** a finding missing from a refresh resolves only if an ok run of its scope came from
  its own source, or from a source that evaluated its control. A source that doesn't evaluate the
  control, a control not read on every resource, or a scope that wasn't read in full leaves it open.
- **Invalid findings** (e.g. without a resource) are left out and counted in the answer's `skipped`
  and a Site log line; the rest of the refresh is applied.
- **`posture_finding_events`:** opened, resolved, reopened, suppressed, unsuppressed. Used by Trends
  and history.
- **`posture_scope_runs`:** per connection, region, standard and source: result and reason. A
  finding resolves only when a later run of its scope succeeds without it.
- **When the source changes** (for example Security Hub turned on in a region), findings carry over
  by resource and control, keeping their history.
- **Scores:** per standard, passed ÷ evaluated controls, like the native consoles. Suppressed
  findings are left out; unknown is never counted as a pass. A control several connections read
  counts once per Site. `posture_scores_daily` keeps each day's passed and failed controls,
  so the trend is counted like the score; days before v1.3.11 have only counts, which are added up.
- **Retention:** findings resolved over `POSTURE_RESOLVED_RETENTION_DAYS` (90) ago are deleted
  with their events, daily scores after `POSTURE_SCORE_RETENTION_DAYS` (1900); cost daily rows after
  `CLOUD_COST_RETENTION_DAYS` (1900) and anomalies after `COST_ANOMALY_RETENTION_DAYS` (90). Trends
  periods older than the resolved-findings retention count fewer opened and resolved findings.

### Views

- **Standards:** a score per standard with its source and a trend.
- **Findings:**
  - severity, resource (linking to the asset), account and region, status, first seen, source;
  - the drawer holds evidence, remediation, suppress with a reason and expiry, and history.
- **Trends:**
  - the same ranges, periods, faceted filters and saved views as the cost Explorer, plus severity,
    standard and source;
  - measures: open findings at period end, new vs resolved, standard scores.
- **Coverage:** a connection × region grid (native, baseline, not covered, not in scope) with the
  reason for each. A region that a service control policy of the AWS Organization blocks shows as not
  covered with that reason. It needs no permission, so it raises no alert and no action; inventory and
  cost recommendations leave it out too, and buckets there are counted in the account's reason. Obzly
  calls a region blocked when both EC2 and RDS answer that a service control policy denies the call.
- **Alerts:** a project's posture alerts send two rules to its channels: a new or reopened finding
  of the chosen severity (High by default), and **Cloud posture not read**, one per connection that
  needs a permission where nothing else covers the scope, or that was not refreshed for 3 days. It
  resolves once the connection is read again, or after 14 days without a refresh (a connection
  that was turned off).
- **When something goes away:**
  - an account or region the connection no longer covers: its findings resolve with that reason and
    its coverage row goes. Only a complete account or region list does this, never a failed read. A
    management group's list from Resource Graph hides what can't be read, so it never does;
  - a connection that is deleted, moved to another project or no longer reads posture (not one moved
    to another destination of the same project, as for a new API key): the control plane keeps it in
    `cloud_posture_retirements`, and the probe tells the Site for 90 days, once an hour. The Site
    resolves the findings and drops the connection from the scores. Posture turned on again is read
    again soon, not after the refresh interval. A disabled connection keeps everything;
  - a connection, or an account of one, not read for 30 days for any other reason: its findings stay
    open, but count in no score or total until it is read again.

## Recommendations

### Cost

- **Kinds:** rightsizing, idle (stopped or unattached resources, idle GPUs), modernization (gp2 →
  gp3, Graviton) and storage (lifecycle rules).
- **Sources:**
  - **Compute Optimizer:** EC2 rightsizing (overprovisioned instances), EBS volumes (for example
    gp2 to gp3) and idle resources. It needs an opt-in (free); without it the section says "not
    enabled".
  - **Azure Advisor**, cost category. Its purchase advice is left to the planner.
  - **Obzly checks:** unattached EBS volumes and managed disks, gp2 volumes, unused Elastic IPs and
    public IP addresses. On Azure they need Reader (Inventory or Posture on the connection), because
    Resource Graph without it answers "nothing", which would read as "nothing idle".
  - Where both have one for the same resource and kind, the provider's recommendation wins.
  - **Obzly agent metrics:** CPU and memory p95 over 14 days for EC2 rightsizing, joined through
    `host_id` (the instance ID). CloudWatch alone has no memory figure. A busy memory (p95 of 80%
    or more) marks the recommendation high risk.
- **Savings:** the provider's estimate. An Obzly check has no estimate: its saving is a share of
  the resource's own effective cost over the last 30 days (all of it when idle, 20% for gp2 to
  gp3), and is "n/a" until an export has resource-level cost. Elastic IPs use the list price
  ($0.005 an hour).
- **Storage:**
  - `cost_recommendations` is replaced on each refresh, per section, account and region that was
    read in full;
  - `cost_recommendation_states` keeps open, planned (owner, due date), done and dismissed (reason)
    by a stable key, so state survives refreshes.
- **Done is detected** when a recommendation disappears from a refresh that read its account and
  region. If it comes back later, the change didn't stick and it reopens; one someone marked done
  stays done. One whose account or region left the connection is removed, not done.
- **Totals** count the largest saving per resource, so stopping and shrinking the same machine
  aren't added up. Open savings are what nobody has started; planned ones have their own total.
  A drop in cost shared by changes made on one day is counted once.
- **Not read for 30 days:** recommendations, commitments and purchase options stay visible, marked
  "Not read since", but count in no total, plan or alert.
- **Realized savings:** the median daily cost 14 days before vs 14 days after, shown against what
  was expected, measured 16 days after the change so late cost data has arrived. Without at least 7
  days on each side it is n/a and tried again once a day, until 45 days after the change. A deleted
  resource counts as 0 on each day its export delivered.

### Commitments

- **Existing commitments:** Savings Plans, EC2 and RDS Reserved Instances, and Azure reservations
  and savings plans, with coverage, how much each is used, and when it ends.
  - AWS reads them from Cost Explorer's utilization and coverage reports, so no per-region describe
    calls are needed.
  - Azure reads the reservations and savings plans the identity can see. That needs Reservations
    Reader (assigned at `/providers/Microsoft.Capacity`), which a template can't assign; the setup
    script shows the command, and until then the section says "needs permission".
  - A commitment used 0% (for example an RDS reservation for a family that was migrated) is flagged.
  - So is one ending within 60 days; that also alerts, on the project's cost alert channels.
- **Planner:**
  - **Types:**
    - AWS: Compute Savings Plan, EC2 Instance Savings Plan, EC2 and RDS Reserved Instances;
    - Azure: savings plan, reservations.
  - **Options compared:** 1 year vs 3 years against No / Partial / All upfront on AWS, or Monthly /
    Upfront on Azure (same price there).
  - **Look-back:** 7, 30 or 60 days.
  - **Numbers come from the providers' own purchase recommendations:**
    - Cost Explorer `GetSavingsPlansPurchaseRecommendation` and
      `GetReservationPurchaseRecommendation`;
    - the Azure reservation and savings plan recommendation APIs.
  - **Combinations not offered** show "Not offered". For example, AWS doesn't sell 3-year RDS
    reservations without upfront, and some newer RDS families have no 3-year term.
  - **What Obzly adds:**
    - **Rightsize first** (on by default): a Savings Plan is reduced by the open and
      planned rightsizing savings on the usage it covers, so the planner and the rightsizing list
      never count the same saving twice. Reservations are for a machine size and can't be reduced:
      the planner says how many open or planned changes affect them, to make first and then read again;
    - on an Azure management group, the subscriptions' recommendations added up per type, term and
      look-back. Subscriptions billed in another currency than most of the savings are left out,
      and the option says so;
    - "Lowest risk" and "Most savings" labels;
    - payback month;
    - a usage chart.
  - **The coverage slider** (cover 50–120% of steady usage, with unused hours shown) needs hourly
    data, and FOCUS 1.2 exports are daily, so it isn't built yet: the provider's recommended
    commitment is used.
  - **How to buy** lists the console steps. Obzly never buys.

### Posture

- **Actions:** each groups the findings that one change fixes. Examples:
  - "Lock down contoso-logs-eu: require TLS and turn on access logging" closes two findings;
  - "Delete 6 unattached, unencrypted EBS volumes" is linked to the matching cost recommendation.
- **Guardrails** stop a finding coming back. A guardrail that is itself a control (EBS encryption
  by default is EC2.7) also closes that finding, and its separate fix isn't offered as well:
  - S3 Block Public Access for the whole account;
  - IMDSv2 as the default for new instances;
  - EBS encryption by default;
  - an Azure Policy that denies open management ports.
- **Coverage actions** in the scopes that fall back or aren't covered:
  - turn on Security Hub in a region;
  - add the posture permissions to a connection's role;
  - assign Security Reader.
- **Ranking:** severity closed per unit of effort, coverage gaps first.
- **Plan:** actions can be added to a plan; the standard cards show the score with the plan done,
  and with everything done.
- **Status:**
  - Done when its findings resolve;
  - "Accepted risk", not Done, when they were suppressed instead.

## Connection wizard and settings

- **Uses:** Cost and Posture are enabled on an existing connection. Adding them produces an update
  to the same CloudFormation stack, Bicep deployment or CLI script, never a second connection.
  On AWS the script then updates what exists: it keeps who may assume the role unless the access,
  probe group or probe role changes, and an Organization's StackSet is updated, not created.
- **Cost step:**
  - billing scope: this account, or the management account / billing scope for all members;
  - data source cards (Automatic, Export only, API only) with live estimates;
  - the export's bucket and prefix, or storage account and container;
  - the export's setup steps (AWS Data Exports "FOCUS 1.2 with AWS columns", daily; Azure "Cost and
    usage details (FOCUS)", daily).
- **Posture step:**
  - what the probe found per region (native on or off, standards enabled);
  - source cards (Automatic, Native only, Baseline only) with their costs.
- **Test access** runs per use: export readable and last file, Cost Explorer reachable, Security
  Hub readable per region.
- **Settings:**
  - tracked cost tags;
  - budgets;
  - alert routing to shared channels for anomalies, budgets, new critical or high findings, and
    data problems.

## Permissions per use

Every permission is read-only. The cost use reads only the export prefix, never other data in the
bucket or storage account: wherever an AWS export bucket is set, its prefix is required (the
template, the wizard, its CLI scripts and the control plane all refuse an empty one, which would
cover the whole bucket). The statements match `<prefix>/*`, so `focus` doesn't cover
`focus-archive/`, and the template refuses a prefix with a slash at either end (v1.3.11; a stack
deployed before keeps `<prefix>*` until it is updated). For an Organization, every use also needs `organizations:ListAccounts` in
the management account, which the template always grants. `SecurityAudit` returns resource configuration, which can carry secrets put there
(see [INFRASTRUCTURE.md](INFRASTRUCTURE.md#permissions-per-use)).

| Use | AWS | Azure |
| --- | --- | --- |
| Cost: export | `s3:GetObject` and `s3:ListBucket` on the export prefix, `bcm-data-exports:GetExport` / `ListExports` | `Storage Blob Data Reader` on the export's storage account |
| Cost: API, forecasts and recommendations | `ce:GetCostAndUsage`, `GetCostForecast`, `GetDimensionValues`, `GetTags`, `GetSavingsPlansPurchaseRecommendation`, `GetReservationPurchaseRecommendation`, `GetSavingsPlansCoverage`, `GetSavingsPlansUtilizationDetails`, `GetReservationCoverage`, `GetReservationUtilization`; `compute-optimizer:GetEnrollmentStatus`, `GetEC2InstanceRecommendations`, `GetEBSVolumeRecommendations`, `GetIdleRecommendations`; `ec2:DescribeRegions`, `DescribeInstances`, `DescribeVolumes`, `DescribeAddresses` (Obzly checks) | `Cost Management Reader` on the connection's subscription or management group, which also reads Advisor (no billing role: see below); `Reservations Reader` for existing reservations and savings plans (optional, tenant level); `Reader` for the Obzly checks |
| Posture | `SecurityAudit` (baseline), `securityhub:DescribeHub`, `GetEnabledStandards`, `GetFindings` | `Security Reader`, and `Reader` for the baseline checks' resource reads |

This replaces the cost and posture rows of the table in `INFRASTRUCTURE.md`.

**Azure billing scopes.** The probe calls the Cost Management query and forecast APIs only at the
connection's own scope, `/subscriptions/{id}` or
`/providers/Microsoft.Management/managementGroups/{id}`, never at a billing account, billing profile
or enrollment. Cost Management Reader there is enough; Billing Reader and the billing-account roles
(EA enterprise read-only, MCA billing account or billing profile reader) are not used. Limits from
Microsoft's scope rules:

- Microsoft documents management group cost as unsupported for Microsoft Customer Agreement and
  CSP subscriptions (it works for Enterprise Agreement ones). It also leaves out purchases
  such as reservations and Marketplace offers, which only the billing scopes show.
- A FOCUS export can't be created at a management group. To cover several subscriptions with one
  export, create it at the billing account or billing profile (MCA) or the enrollment (EA): that
  needs a billing role for the person creating it, not for Obzly, which only reads the files.
- So for MCA or CSP estates, give the connection the "FOCUS export only" source with an export at
  the billing account or billing profile, or connect each subscription.

## APIs

New Site routes are served through the control plane's `/sites/{id}` proxy and added to its
allowlist (see the `site-scoped-api` checklist). Admins and project members can read; changing a
finding, recommendation or budget needs a project member.

- **Cost:**
  - `/api/v1/cloud-cost/summary`, `/explore` (range, period, group, filters, metric, currency),
    `/facets`, `/status`;
  - `/budgets`, `/anomalies`;
  - `/recommendations` (and `PATCH` with the project and key in the body, since keys are ARNs),
    `/resource-recommendations` (the asset drawer), `/commitments`, `/planner` (look-back,
    rightsizing first);
  - `DELETE /connections/{id}?projectId=` (project managers): removes the cost data of a connection
    that is gone;
  - receivers: `POST /v1/cloud/cost` (and `GET`, `PUT` for a connection's progress),
    `POST /v1/cloud/advice`.
- **Posture:**
  - `/api/v1/posture/standards`, `/findings`, `PATCH /findings/{id}` (suppress or unsuppress);
  - `/trends`, `/coverage`;
  - `/actions` (and `PATCH` for plan or dismiss).
- **Control plane:** `/api/v1/saved-views` (CRUD; a shared view is seen by its organization's
  members and is read-only to all but its owner), plus each user's default view per tab. MCP tokens
  limited to some sites or projects can't read saved views, which span all of them.
- **MCP:** read-only tools `cost_summary`, `cost_explore`, `cost_anomalies`, `cost_budgets`,
  `cost_recommendations` (with flagged commitments), `posture_scores`, `posture_findings` and
  `posture_coverage`. Each is scoped to the caller's projects, and resource names and tags
  are marked as data, not instructions.

## Security and privacy

- **Credentials:** the same as inventory. The probe's own identity, a role with an external ID, or
  federation through the control plane. Obzly stores only identifiers.
- **Raw billing line items** stay in the customer's bucket. Only daily aggregates and tracked tags
  are sent.
- **Baseline checks** run in the probe; only findings and minimal evidence leave it.
- **Audit:** suppressions, dismissals, plan changes and shared views are written to the audit log.

## Build phases

Everything ships together in **one release, v1.1.0**: one branch, one pull request, one `FEATURE`
commit and one tag, so operators upgrade once. The work is done in this order, and each milestone is
finished and tested before the next starts:

1. **Cost:**
   - the cost use with source choice and billing scope;
   - FOCUS 1.2 export readers (AWS, Azure) and the API fallback;
   - Site tables;
   - Overview and Explorer with saved views;
   - budgets (managed rules) and anomalies;
   - the asset drawer's cost section.
2. **Posture:**
   - native ingestion (Security Hub, Defender for Cloud);
   - the findings lifecycle and scope runs;
   - Standards, Findings, Trends and Coverage;
   - the first baseline checks;
   - alerts for new critical and high findings.
3. **Recommendations:**
   - cost recommendations with states and realized savings;
   - commitments and the planner;
   - posture actions, guardrails and the score simulator;
   - MCP tools.

The release also updates:
- the role and Bicep templates for all new permissions, so a connection is updated once;
- the docs and the upgrade runbook;
- `docs/releases/v1.1.0.md`.

## Open questions

- Moving `cloud_cost_daily` to the segment store for estates with hundreds of thousands of
  resources.
- Reading Cost Management at an Azure billing account or billing profile (MCA estates, where
  management group cost isn't available); today those estates use the export or per-subscription
  connections.
- Security Hub `GetFindingsV2` is in public preview; `GetFindings` (ASFF) stays as the fallback
  until it is generally available.
- The size of the first baseline catalog, and who reviews new checks.

## References

- AWS Cost Explorer pricing and API best practices:
  <https://aws.amazon.com/aws-cost-management/aws-cost-explorer/pricing/>,
  <https://docs.aws.amazon.com/cost-management/latest/userguide/ce-api-best-practices.html>
- Cost Explorer multi-year data:
  <https://docs.aws.amazon.com/cost-management/latest/userguide/ce-multi-year-data.html>
- AWS Data Exports for FOCUS 1.2:
  <https://aws.amazon.com/blogs/aws-cloud-financial-management/data-exports-for-focus-1-2-is-now-generally-available>
- Azure FOCUS exports: <https://focus.finops.org/get-started/microsoft/>
- Azure Cost Management scopes and roles:
  <https://learn.microsoft.com/en-us/azure/cost-management-billing/costs/understand-work-scopes>
- Security Hub CSPM pricing: <https://aws.amazon.com/security-hub/cspm/pricing>
- Security Hub `GetFindingsV2`:
  <https://docs.aws.amazon.com/securityhub/1.0/APIReference/API_GetFindingsV2.html>
- Defender for Cloud pricing:
  <https://azure.microsoft.com/pricing/details/defender-for-cloud>
- RDS reserved DB instances (payment options):
  <https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/USER_WorkingWithReservedDBInstances.html>
- Azure reservation exchanges and refunds:
  <https://learn.microsoft.com/en-us/azure/cost-management-billing/reservations/exchange-and-refund-azure-reservations>
