# AI observability (design)

Status: **v0.57.0 additions pending sign-off.** Phase 1 (Claude Code usage from its OTel events,
the `ai_logs` stream and the AI Observability tab) shipped earlier; see ARCHITECTURE.md
["AI observability"](../ARCHITECTURE.md#ai-observability-claude-code-usage).

This release adds four things:

1. **Delta temporality** in the OTLP metrics receiver, so Claude Code's own metrics (and any
   delta-exporting SDK) work without extra settings.
2. A **Claude Code usage** dashboard template.
3. **Budgets**: spending limits per project, user or model, with alerts.
4. **LLM apps**: any application instrumented with the OpenTelemetry `gen_ai.*` semantic
   conventions, not only Claude Code.

## 1. Delta temporality

Today the converter treats every Sum and Histogram point as cumulative. A delta point (Claude
Code's default, and the default of the .NET and some Python and JS SDK setups) is stored as if it
were a running total, so `rate()` and `increase()` return nonsense. The onboarding snippet works
around it with `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=cumulative`.

- **At ingest, delta becomes cumulative:**
  - for Sum points (monotonic or not) and Histogram points (`_sum`, `_count`, every `_bucket`)
    whose temporality is `DELTA`;
  - the receiver adds each point to a running total per series and stores the total, so the stored
    data and every query, dashboard and alert work the same as for cumulative senders.
- **Running totals live in Valkey**, so every api replica sees the same total:
  - one `INCRBYFLOAT` per point and one `EXPIRE` per series, pipelined so a request is one round
    trip;
  - keyed by project and series fingerprint;
  - forgotten 24 hours after a series' last point;
  - if the samples then fail to store (a full or unavailable ingest buffer), the increments are
    taken back so the sender's retry doesn't count them twice.
- **Resets are safe:**
  - A Valkey restart or an expired total starts again from zero, which PromQL treats as a counter
    reset: `rate()` and `increase()` stay correct, and only a raw "total" panel drops.
  - Points are added in arrival order; a late point adds to the current total rather than being
    inserted in the past, which is the OTel Collector's `deltatocumulative` behaviour too.
- **When Valkey is unreachable**, a request carrying delta points is answered 503 (gRPC
  `UNAVAILABLE`) so the sender retries, rather than storing wrong numbers. Cumulative-only requests
  never touch Valkey.
- NaN or infinite delta points are rejected as a partial success.
- `obzly_otlp_delta_samples_total{result}` counts converted and refused delta samples.
- **Not covered:** exponential histograms and summaries are still skipped, as today.
- The onboarding snippet keeps the cumulative setting for older Obzly Sites, but no longer needs
  it.

## 2. Claude Code usage dashboard

**Dashboards → New → From template → Claude Code usage**, an ordinary editable dashboard built
from Claude Code's metrics (which work with delta temporality, above).

- **Variables:** user (`user_email`), model, terminal type, app version.
- **Panels:**
  - cost today, this week, this month (stat);
  - cost over time by user and by model;
  - tokens by type (input, output, cache read, cache creation) and cache hit ratio;
  - sessions per day;
  - active time (user vs CLI);
  - lines of code added and removed;
  - commits and pull requests created;
  - edit-tool accept/reject rate by tool and language;
  - top 10 users by cost.
- **Requires:** the metrics exporter, which the onboarding snippet already turns on. With logs
  only, the AI Observability tab still works, and the template's panels show "no data" with a
  hint.

## 3. Budgets

**AI Observability → Budgets** (project owners and admins manage; members view).

- **A budget has:**
  - a name and an amount in USD;
  - a period: day, week or month, calendar-aligned in a chosen time zone (default UTC);
  - a scope:
    - the whole project;
    - each user (every user gets the limit);
    - each model;
    - one named user;
  - thresholds, default 80% (warning) and 100% (critical), editable;
  - notification channels (the shared channels from Obzly settings);
  - which spending counts: Claude Code, LLM apps, or both.
- **Spend comes from the same data as the AI Observability tab:** the `cost_usd` of Claude Code
  `api_request` events, plus LLM app cost where model prices are set (below). The tab and the
  budget can't disagree.
- **Evaluation:**
  - Every 5 minutes, by the Site's alert evaluator, as a **managed alert rule** per budget
    (`source = ai_cost`, `managed_by = ai-budget:<id>`), shown read-only in Alerts with a
    "Budget" tag.
  - The alert's labels carry the user or model.
  - Each threshold notifies **once per period**, per user or model, and resolves when the period
    rolls over.
- **List:** each budget shows the current period's spend against the amount as a progress bar
  (green, amber past the first threshold, red past 100%), the forecast for the period at the
  current rate, and, for per-user and per-model budgets, the top five.
- **Not a hard cap.** Obzly can't stop Claude Code or an app from spending; a budget only alerts.
  The doc and the editor say so.
- **API:**
  - `GET/POST/PUT/DELETE /api/v1/projects/{id}/ai-budgets`;
  - `GET /api/v1/projects/{id}/ai-budgets/status` returns spend, forecast and top five per budget.

## 4. LLM apps (OpenTelemetry `gen_ai.*`)

Applications instrumented with the GenAI semantic conventions show up in the AI Observability tab
next to Claude Code. This covers OpenLLMetry, OpenLIT, the official OTel instrumentations for
OpenAI, Anthropic, Bedrock and Vertex AI, LangChain, LlamaIndex, and others.

- **Source: spans**, already stored with their attributes. A span is an LLM call when it has
  `gen_ai.operation.name` (`chat`, `text_completion`, `embeddings`, `execute_tool`,
  `invoke_agent`, ...). The view reads:
  - provider: `gen_ai.provider.name`, or the older `gen_ai.system`;
  - `gen_ai.request.model` and `gen_ai.response.model`;
  - `gen_ai.usage.input_tokens` and `gen_ai.usage.output_tokens` (older `prompt_tokens` /
    `completion_tokens` too);
  - `gen_ai.response.finish_reasons`, `error.type` and the span status;
  - `server.address`;
  - the service name, duration and trace id.
- **New AI Observability tab: LLM apps.** Requests, tokens, errors, latency p50/p95 and estimated
  cost, by service, model, provider and operation over the chosen range.
  - The slowest and failed calls are listed with a link to their trace.
  - Agent and tool spans (`invoke_agent`, `execute_tool`) appear as steps inside a trace.
- **Metrics:** `gen_ai.client.token.usage` and `gen_ai.client.operation.duration` (histograms,
  often delta) are stored like any metric, so dashboards and alerts can use them.
- **Prompts and completions:** content events and attributes (`gen_ai.input.messages`, ...) are
  stored as sent but **not shown** in the LLM apps view; it never displays message content. Most
  instrumentations leave content capture off by default, and the onboarding snippet keeps it off.
- **Cost:**
  - Spans rarely carry a price, so **AI Observability → Settings → Model prices** sets USD per
    million input, output and cached tokens per model name (exact or prefix, e.g.
    `claude-sonnet-*`).
  - The table is empty by default, with a "fill in common models" button that adds a dated
    starting list to review. Prices change, and Obzly doesn't fetch them.
  - Cost shows only for models with a price; others show tokens with "no price set".
- **Onboarding:** Data Sources → **LLM app (OpenTelemetry)** with SDK snippets (Python, Node.js)
  pointing the app's OTLP exporter at the project.
- **API:** `/api/v1/ai-usage/llm/{overview,calls}` alongside the existing
  `/api/v1/ai-usage/{overview,sessions}`, both over the spans store with fixed, parameterised
  queries.

## Built in v0.57.0 (differences from the design above)

- **Budget scopes:** `project`, `each_user`, `each_model`, `user` (one named user) and `model` (one
  named model). There is no per-service scope. Weeks start on Monday.
- **Budget alerts:** one managed rule per budget (`managed_by = ai-budget:<id>`, every 300 s). Each
  alert series is one crossed threshold, labelled with the user or model, the threshold, the
  severity and the period's start date, so it notifies once per period and resolves at rollover. The
  editor shows two thresholds; the API accepts up to five.
- **Rule upkeep:** a leader-locked job re-creates missing budget rules at startup and every 5
  minutes. A Site replica older than v0.57.0 deletes budget rules when it applies the control
  plane's shared config, so budget alerts can be missing for a few minutes during a mixed-version
  rollout.
- **Budget cost:** spend for a closed day (one hour after it ends, in the budget's time zone) is
  cached in Valkey for 40 days, one entry per project, source, time zone and day, shared by every
  budget; each evaluation then queries only the open days. Spend arriving later for a closed day
  isn't counted. LLM-app days cache tokens, priced on read, so a price change applies to past days.
  Every budget query has the `QUERY_MAX_SCAN_GB` limit; over it, the rule shows an error instead of
  alerting.
- **LLM apps' "user"** is the span's `user.id` (or `enduser.id`); calls without one are left out of
  per-user budgets. Cached tokens count within input tokens and use the cached price (the input
  price when none is set).
- **Dashboard template:** its cost stats are rolling (last 24 h, 7 days, 30 days), since PromQL has
  no calendar periods; budgets are calendar-aligned.
- **Data Sources → LLM app (OpenTelemetry):** an env file plus Python
  (`opentelemetry-instrumentation-openai-v2`) and Node.js snippets, with content capture off.

## Added in v1.3.4

AI Observability has seven views: Claude Code, Codex & Gemini, LLM apps, Agents, Obzly MCP, Budgets
and Settings.

- **Model calls and agents are apart.** A `genai` view holds every GenAI span with a `kind`
  (inference, agent, tool, retrieval, other); LLM apps reads `kind = 'inference'` only, because
  `invoke_agent` spans repeat their children's token usage. **Agents** groups `invoke_agent` runs by
  `gen_ai.agent.name`: runs, failures, p50/p95, model and tool calls per run, tool errors, cost per
  run, and loops (a run calling one tool 10 or more times). It also lists tools, the costliest
  `gen_ai.conversation.id`s, and failed then slowest runs with a link to the trace.
- **LLM apps** adds time to first token (`gen_ai.response.time_to_first_chunk`), output tokens per
  second, rate-limited calls (429 or a rate-limit error type), cache-write tokens, what cached input
  saved, finish reasons, and groupings by agent, user, customer and feature. Customer and feature
  are span attributes a project names in Settings (for example `tenant.id`, `app.feature`).
- **Codex & Gemini** reads Codex CLI and Gemini CLI events (`codex.*`, `gemini_cli.*`), which go to
  `ai_logs` like Claude Code's. Codex's cost is its own estimate (`codex.turn_cost`); Gemini's is
  priced from the model prices.
- **Obzly MCP**: calls, failures, latency and clients of the MCP server, from the audit log, for
  the caller (everyone's for Obzly admins). Arguments are never recorded.
- **Prices**: a cache-write price per model; a dated list of public list prices to review and apply
  by model (Anthropic, OpenAI, Gemini, Bedrock, Mistral), which also shows where a project's price
  differs. A Bedrock cross-region model id (`us.anthropic...`) falls back to the price of the model
  id without the region.
- **Budgets** can also alert when the period's forecast passes the amount, and on a day that spends
  over 3x the median of the last 14 days (at least 7 days of history and $1).
- **Evaluation scores**: `gen_ai.evaluation.result` events, per evaluation name: count, average,
  min and max score, top labels.
- **Content capture** (Settings, project owners and admins):
  - Off by default. Ingest then removes prompts, responses, system instructions, tool definitions
    and tool call arguments and results from GenAI spans (OTel, OpenLLMetry, OpenInference names),
    drops `gen_ai.*.message` and `gen_ai.choice` events, and removes the prompt fields of Codex CLI
    and Gemini CLI events. Only spans with GenAI attributes are touched.
  - On: those values go to the `ai_content` logs-schema stream (scope `obzly.ai_content`) instead,
    one record per call, each field cut to 32 KB. Redaction (on by default) replaces emails, phone
    and card numbers (Luhn-checked), API keys and tokens, JWTs, private keys and password or secret
    assignments. A share of traces (1-100%) is kept, decided by trace id, so a trace is kept whole.
    Retention is 1-30 days (default 7) by its own cleanup pass. Only owners and admins can read it
    (from a call in LLM apps); every read and the "Delete kept prompts and responses" action are
    audited. MCP tools never return content.
  - Claude Code events are not changed: they carry prompts only when the user sets
    `OTEL_LOG_USER_PROMPTS=1`.
- **Data Sources**: Codex CLI, Gemini CLI, LiteLLM proxy, Amazon Bedrock (CloudWatch `AWS/Bedrock`
  metrics, and model invocation logs with the request and response bodies removed in the
  collector) and Azure OpenAI (the collector's `azure_monitor` receiver).
- **Dashboard templates**: Codex & Gemini CLI, LLM apps (gen_ai metrics, with LiteLLM cost),
  Amazon Bedrock and Azure OpenAI. **Alert presets** in LLM apps → Create alert: error rate, p95
  latency, a token spike against the same hour yesterday, Bedrock throttling and Azure OpenAI 429s.
- **MCP**: `ai_usage_overview` takes `kind` `coding_agents`, `agents` and `evaluations`, and the
  new LLM groupings.

## Hourly rollups (v1.3.5)

The Claude Code usage overview and the LLM apps overview no longer read every raw row of a long
range. A worker (leader-locked, every 5 minutes) builds each closed hour of a project whose AI pages
were opened in the last 14 days into Postgres (`ai_usage_rollup_hours`, `ai_usage_rollup_parts`),
newest first, its last 31 days first, a few minutes after the hour ends. It follows the Web analytics
builder: closed hours from the rollup, the rest live.

- **What an hour holds.** Claude Code: one cell per user, model and terminal (the overview's
  filters) with request, prompt, error and tool counts, token and cost sums, distinct sessions,
  the newest event, 5-minute chart slots, per-tool and per-error aggregates, and the TTFT and
  tool duration values. LLM apps: the total, per model, per finish reason, 5-minute slots per
  model, and per value of each breakdown (service, operation, provider, agent, user, customer,
  feature, each stored apart so a view loads only its own), with duration and TTFT values.
- **Answers.** A range with whole hours reads them from the rollup and only its partial first
  hour, the open hour, hours not built yet and stale hours raw, then merges both. The answer is
  the raw one: sums, counts and distinct counts exactly; percentiles exactly while a stored group
  has at most 1024 values in its hour, beyond that from a log-bucketed sketch within 0.5%.
  Ranges without a whole hour, charts whose buckets aren't whole 5-minute multiples, and the
  agents view (runs are traces, which cross hours), sessions, events and slowest/failed calls
  always read raw. The scan budget and the 30-second answer cache apply as before.
- **Late data.** A built hour remembers the segments it was read from. Rows that arrive later
  land in a new segment, and a compaction merge or retention changes the hour's segments too:
  the hour is then read raw until the worker rebuilds it (next pass). Rows still in an ingest
  buffer show once they are written to a segment.
- **Limits and retention.** An hour with more than 500,000 groups is recorded as not rolled up
  and read raw. Rollups are dropped with the project's logs retention (Claude Code) or traces
  retention (LLM calls), at most 400 days, and 45 days after the pages were last opened.
  Changing the customer or feature attribute makes LLM hours read raw until rebuilt.
- **Metrics.** `obzly_ai_usage_rollup_hours_read_total` and `obzly_ai_usage_rollup_raw_ranges_total`
  (by `kind`: `events`, `llm`).
- **Off switch.** `AI_USAGE_ROLLUPS=false` reads every range raw and stops the builder.

## Private Sites: sending through the control plane

Claude Code, LLM apps and an AI provider's own OTLP export (for example, Claude's) send from
wherever they run, usually the internet. A Site that isn't public can still take their telemetry
through the control plane's relay:

1. **Settings → Sites → edit the Site → Accept telemetry through the control plane** (root admin).
2. **Data Sources → Claude Code or LLM app → Send through the control plane.** The endpoint becomes
   `https://<control plane>/ingest/<siteId>`. A new key is created with the **Send via control
   plane** (`relay`) scope, and an existing key gets the scope added.
3. Senders use OTLP over HTTP (`OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf`, which the snippets
   already set). gRPC isn't relayed.

The Site accepts a relayed export only with a valid control plane signature, and only for a key
with the relay scope. A key without it gets `403`, and the same key still works sent directly. A
project's allowed IPs are checked against the sender's address, which the control plane signs. The
control plane doesn't store anything it relays. Its limits (`INGEST_RELAY_MAX_MB`,
`INGEST_RELAY_REQUESTS_PER_SECOND`) are in [configuration.md](configuration.md#multi-site).

If a WAF in front of the control plane blocks bots or AI crawlers, exclude `/ingest/*` from those
rules: an AI provider's export comes from its own network. Probes still send to the Site directly.

## Release

All four ship in v0.57.0, a FEATURE release, together with Synthetics' multi-step checks and
maintenance windows (docs/SYNTHETICS.md), the v0.56.2 fixes, and open-source readiness work.
