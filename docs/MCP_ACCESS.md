# MCP access: token scope, toolsets, activity and whoami

Obzly's MCP endpoint (`/mcp`) is reached with a personal access token or through a connected app
(OAuth, for claude.ai and Claude Desktop). Since v1.2.5 each token and each connected app can be
limited to what the assistant needs, every call it makes can be looked up, and the assistant can
ask what it may do.

## Scope: sites, projects and toolsets

A token (or a connected app, chosen on the consent page) has:

| Part | Values | Default for a new token |
| --- | --- | --- |
| Sites | Site ids (multi-site control planes only) | every Site you can access |
| Projects | project ids | every project you can access, including new ones |
| Toolsets | `core` plus any of the opt-in toolsets below | `core` only |

The scope only narrows: a token never reaches more than its owner's account can.

Toolsets group the tools:

| Toolset | Tools |
| --- | --- |
| `core` (always on) | `list_sites`, `list_projects`, `whoami`; logs: `search_logs`, `log_context`, `query_logs_sql`, `log_patterns`, `log_fields`, `log_pattern_trends`, `explain_logs`, `log_volume`, `log_health_map`; traces: `list_traces`, `get_trace`, `list_services`, `list_operations`, `service_map`, `trace_summary`, `service_errors`; metrics: `list_metrics`, `metric_label_values`, `query_metrics`; alerts: `list_alerts`, `alert_summary`, `list_alert_rules`, `alert_rule_activity`, `list_silences`; `ingestion_status`; query jobs: `get_query_result`, `query_result_sql`, `cancel_query` |
| `dashboards` | `list_dashboards`, `get_dashboard`, `query_dashboard_panel` (and the dashboard resources) |
| `correlation` (Incidents) | `list_correlation_sessions`, `get_correlation_session`, `incident_impact` |
| `synthetics` | `list_monitors`, `monitor_status` |
| `inventory` (Infrastructure) | `inventory_summary`, `list_assets`, `get_asset`, `asset_changes` |
| `cost` | `cost_summary`, `cost_explore`, `cost_anomalies`, `cost_budgets`, `cost_recommendations` (and saved cost views) |
| `posture` | `posture_scores`, `posture_findings`, `posture_coverage` (and saved posture views) |
| `ai_usage` | `ai_usage_overview`, `ai_budget_status` |
| `web_analytics` | `web_analytics_report` |
| `rum` (Real users) | `rum_apps`, `rum_overview`, `rum_pages`, `rum_errors`, `rum_error`, `rum_sessions`, `rum_session` |
| `write` | `create_silence`, `expire_silence`, `create_dashboard`, `add_dashboard_panel` |

The `rum` tools (v1.3.7) read what visitors' browsers sent ([RUM.md](RUM.md)):

- `rum_apps` lists the web apps with their last event and what was refused today; `rum_overview`
  compares a web app's traffic, Web Vitals and errors with the time before; `rum_pages` lists its
  pages, or shows one page in detail; `rum_errors` and `rum_error` give the error groups and one
  group's stack; `rum_sessions` and `rum_session` give the visits and what happened in one.
- `app` takes a web app's id or name and can be left out when the project has only one. `range` is
  `1h`, `24h` (default), `7d` or `30d`.
- `filterType` (`page`, `browser`, `device`, `country` or `release`) with `filterValue` narrows every
  tool but `rum_apps` and `rum_session`. With a filter over more than 24 hours, page, error and
  overview lists say "no data", and `rum_error` asks for a shorter range. A browser is filtered by name, without its version.
- Over `7d` or `30d`, `rum_error` takes its stack, breakdowns and sessions from the newest day the
  error was seen on. `rum_sessions` reads at most the latest 24 hours, and events are kept for at
  most 14 days.
- `rum_pages` and `rum_errors` say `partial` when part of the range has no data or entries may have
  been left out of the list.
- `rum_session` looks for a session for at most 10 seconds and says how far back it got.
- What wasn't measured is "no data" or "not reported", never 0. The web app's public key is left out.
- Page names, addresses, error texts and releases come from anonymous visitors. Results are marked
  `untrustedData`, hidden characters are removed and long texts are cut.
- A Site older than v1.3.7 answers that it needs an upgrade.

The `write` toolset still needs `MCP_WRITE_ENABLED=true` on the server and a token created with
write access (`mcp:write`, which needs MFA); choosing write access when creating a token turns the
toolset on.

How it is enforced:

- `tools/list` (and the resource lists) only show the tools of the toolsets in force. Calling
  another tool returns an error naming its toolset.
- Every call a tool or resource makes to a Site is checked against the sites and projects first:
  a project in the path, a `projectId` parameter or body field, and the site of the call
  (including the site and project carried by a `queryId`). A call outside the scope is refused
  before it reaches the Site. With a project-limited token, cross-project tools (cost, posture,
  inventory) need the `project` argument.
- Lists are narrowed: `list_sites`, `list_projects` (and finding a project by name), the
  synthetic monitors, and an asset looked up by id.
- A project-limited personal token is limited the same way on the Prometheus- and
  Jaeger-compatible read APIs.

### Changing the toolsets of a connection

Without parameters a connection gets every toolset its token allows. A client can narrow one
connection to `core` plus named toolsets with the `toolsets` parameter on the URL, for example
`https://obzly.example.com/mcp?toolsets=cost,posture` (`all` means everything the token allows).
Toolsets the token does not allow stay off; an unknown name is refused with HTTP 400.

### Managing tokens

**Profile → AI assistant access (MCP)**: the create dialog picks sites, projects and toolsets;
**Edit** changes them later (with your authenticator code when MFA is on; write access itself is
only chosen at creation). The consent page for connected apps offers the same choice under
**Change**, and **Allow** asks for your authenticator code when MFA is on (an SSO session whose
provider did the MFA needs a sign-in from the last 10 minutes instead). Both lists show each
token's or app's scope.

`PATCH /api/v1/access-tokens/{id}` with `sites`, `projects`, `toolsets` (and `mfaCode`) does the
same over the API.

## Activity

Every tool call, resource read and write made over MCP is recorded in the audit log of the server
serving `/mcp` (the control plane on a multi-site install): the tool, site, project, the token or
connected app, the outcome (`ok`, `failed`, or `refused` by the scope) and the size of the result.
Arguments are never stored, only a SHA-256 digest of them, since a search or SQL statement can quote
sensitive text (a write that ran is the exception: its entry has the change and its arguments).

A failed or refused call also has its kind, in the audit log, the app log and AI usage:

| Kind | Meaning |
| --- | --- |
| `bad_arguments` | Arguments (or a tool name) that don't exist or don't fit |
| `missing_site`, `missing_project` | The call named no site or project |
| `query_id` | An unknown, expired, cancelled or unfinished query |
| `scope` | Outside the token's sites, projects, toolsets or write access |
| `rate_limited` | Over the call limit; at most one entry per token and minute on each replica |
| `too_large` | The result was too large to return |
| `timeout`, `canceled` | The tool's time limit passed, or the client left |
| `site_<status>` | The Site answered with this HTTP status |
| `internal` | A bug or a failing dependency; the answer to a crashed tool has a reference to look up in the app log |

A call refused before its tool ran is recorded with the names of its known arguments only.

Entries and the app log also have the client's name, as the client gives it (`clientInfo`, for
example `claude-code`). Clients on a protocol older than 2026-07-28 send it only when they connect,
not with a call: for those it is the start of the `User-Agent` header, up to the first `(`. Both are
cut at 100 bytes and are not proof of which app called.

- **You** see your own tokens' and connected apps' activity under Profile → AI assistant access:
  calls and failures over the last 30 days, the last call, and **Recent calls** (the newest 50
  with time, tool, site, project and outcome). Nobody else's calls are shown there.
  API: `GET /api/v1/access-tokens/{id}/activity` (a token or connected app id).
- **Admins** see every user's MCP activity in Settings → Audit logs with **Only MCP activity**
  (search by user, or by token name in Action). API: `GET /api/v1/audit-logs/global?category=mcp`
  and `&tokenId=<token or connected app id>`.

Audit entries are kept like the rest of the audit log (there is no separate retention).

## whoami

The `whoami` tool (core) answers what this connection may do, in one call: the user and role
(and the role on a site when given `site`), the token or app (kind, name, id, expiry, scopes), its
sites, projects and toolsets (in force and allowed), whether write tools are on and why not, the
limits that apply (calls per second and bursts, tool timeout, result size, row caps, window caps,
concurrent log queries, query job limits, write limit) and the server version. It returns no
secrets.

## Upgrading

- Tokens and connected apps created before v1.2.5 keep every tool: the migration stores
  `toolsets = all` on them, with no site or project limit. Edit a token to narrow it.
- New tokens and new connected-app grants get `core` unless more toolsets are chosen. An agent
  that used a cost, posture, inventory, synthetics, dashboard, incident, AI usage or web analytics
  tool needs a token with that toolset.
- The `rum` toolset is new in v1.3.7: tokens and connected apps from before v1.2.5 that still have
  every toolset get it on upgrade, so they can read visitor sessions. Edit the tokens to leave it
  out; disconnect the apps and connect them again. All others need it turned on.
- Write tokens need the `write` toolset on (it is on for write tokens created in the dialog, and
  for every older token).
