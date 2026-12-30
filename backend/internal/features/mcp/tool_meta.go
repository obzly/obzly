package mcp_server

import (
	"maps"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every tool advertises a title and an output schema; its result comes back as
// structuredContent too (see wrap). The SDK fails a call whose
// structuredContent doesn't match the schema, and a Site on another version
// may add, drop or retype a field, so schemas only document: nothing is
// required, other fields are allowed, and only fields this server builds
// itself (paging, notes, links) are typed. The trimming fields fitResult adds
// are described once in the instructions, not per tool.

// jsonSchema is a JSON Schema as a map (the SDK resolves it once per tool).
type jsonSchema = map[string]any

type toolMeta struct {
	title  string
	output jsonSchema
}

const (
	cursorFieldNote = "Next page: pass back as cursor with the same other arguments. Absent on the last page."
	paged           = " Paged: call again with cursor=nextCursor and the same other arguments."
	notPaged        = " No paging: narrow the filters instead."
)

// resultMetaProperties are on every result schema: what fitResult (or a
// tool) cut is in note; trimmedLists and the rest are in the instructions.
var resultMetaProperties = jsonSchema{"truncated": typed("boolean", ""), "note": typed("string", "")}

var (
	windowField   = objectOf("The UTC window read (RFC3339 from, to)", nil)
	logEntryField = objectOf("A log", jsonSchema{
		"id": text("Pass to log_context with timestamp"), "timestamp": text("RFC3339 with nanoseconds"),
		"level": text("Lowercase"), "message": text("Cut at 2000 bytes"),
		"fields": anyValue("Custom fields (underscore names)"), "traceId": text(""),
	})
	logList = arrayOf("Logs", logEntryField)
	uiURL   = typed("string", "Opens this in the Obzly UI (absent when the server has no PUBLIC_URL)")
	// rumFields are on every result about one web app.
	rumFields = jsonSchema{
		"app": anyValue("Counts cover sampleRate percent of its sessions"), "uiUrl": uiURL,
	}
	// compactLogFields are a log page in format compact (see logPage).
	compactLogFields = jsonSchema{
		"columns": listField("format compact: column names, then each row's values in that order"),
		"rows":    listField("format compact: one list of values per log"),
		"common":  anyValue("format compact: fields every log has with the same value"),
	}
)

// toolMetas holds every read tool's title and output fields.
var toolMetas = map[string]toolMeta{
	"list_sites": {"List sites", output(jsonSchema{
		"sites": listField("Sites: id (pass as site; empty on a single install), name"),
	})},
	"list_projects": {"List projects", pagedOutput(jsonSchema{
		"projects": arrayOf("Projects", objectOf("", jsonSchema{
			"id": text(""), "name": text(""), "role": text("Your role"), "access": text("How you have access"),
		})),
		"siteRole":      text("Your site-wide role, null when it couldn't be read"),
		"siteRoleError": text(""),
	})},
	"search_logs": {"Search logs", output(withJobFields(merged(jsonSchema{
		"window": windowField, "returned": integer(""), "logs": logList,
		"totalMatches":    integer("Matching logs in the window; null when not counted (see note)"),
		"partial":         boolean("Logs may be missing: past searchedThrough, or without it some of the newest"),
		"searchedThrough": text("How far a partial search got (RFC3339)"),
		"unsearched":      objectOf("The part of the window a partial search did not read", nil),
		"nextCursor":      typed("string", cursorFieldNote+" Also pass window.from/window.to as from/to."),
		"uiUrl":           uiURL,
	}, compactLogFields)))},
	"log_context": {"Log context", output(jsonSchema{
		"scope":         listField("Fields (and values) the surrounding logs share with the log"),
		"windowMinutes": number("How far each side was read"),
		"before":        arrayOf("Logs before it, oldest first", logEntryField), "log": logEntryField,
		"after":        arrayOf("Logs after it, oldest first", logEntryField),
		"moreBefore":   boolean("More logs before exist in the window"),
		"moreAfter":    boolean("More logs after exist in the window"),
		"beforeCursor": text("Pass as cursor (same other arguments) to load the logs before these"),
		"afterCursor":  text("Pass as cursor (same other arguments) to load the logs after these"),
		"partial":      boolean("The read hit its time limit, or some of the newest logs may be missing"),
		"columns":      listField("format compact: column names; log, before and after are rows"),
		"common":       anyValue("format compact: fields every log has with the same value"),
		"uiUrl":        uiURL,
	})},
	"query_logs_sql": {"Query logs with SQL", output(withJobFields(jsonSchema{
		"window": windowField, "columns": listField("Column names"),
		"rows":     listField("Rows, each a list of values in column order (at most 200)"),
		"rowCount": integer("Rows the query returned (kept: at most 10,000)"),
	}))},
	"get_query_result": {"Get a query's result", output(withJobFields(jsonSchema{
		"window": windowField, "logs": logList, "columns": listField("A SQL query's column names"),
		"rows":            listField("A SQL query's rows, each a list of values in column order"),
		"returned":        integer("Rows in this page"),
		"partial":         boolean("Logs may be missing: past searchedThrough, or without it some of the newest"),
		"searchedThrough": text("How far a partial search got (RFC3339)"),
	}))},
	"query_result_sql": {"Query a result with SQL", output(jsonSchema{
		"queryId": text(""), "columns": listField("Column names"),
		"rows":     listField("Rows, each a list of values in column order (at most 200)"),
		"rowCount": integer("Rows the query returned"),
	})},
	"cancel_query": {"Cancel a query", output(jsonSchema{"queryId": text(""), "status": text("cancelled")})},
	"log_patterns": {"Log patterns", output(jsonSchema{
		"window": windowField,
		"result": anyValue("patterns: [{hash, pattern, count, sample, level...}] and sampling info"),
	})},
	"log_fields": {"Log fields", pagedOutput(jsonSchema{
		"fields": listField("Queryable fields: name and type"),
	})},
	"list_traces": {"List traces", output(jsonSchema{
		"window": windowField, "returned": typed("integer", ""),
		"traces": listField("Newest first: traceId, root service and operation, start, duration, span and " +
			"error counts, uiUrl"),
		"nextCursor": typed("string", cursorFieldNote),
	})},
	"get_trace": {"Get trace", pagedOutput(jsonSchema{
		"traceId": text(""), "spans": listField("Spans by start time (after the filters)"),
		"window": objectOf("The window searched", nil), "spanCount": integer("Spans in the whole trace"),
		"errorSpans": integer("Error spans in the whole trace"),
		"services":   anyValue("Per service: spans and errors in the whole trace"), "uiUrl": uiURL,
	})},
	"list_services": {"List services", pagedOutput(jsonSchema{"services": listField("Service names")})},
	"list_operations": {"List operations", pagedOutput(jsonSchema{
		"operations": listField("Operation (span) names"),
	})},
	"service_map": {"Service map", pagedOutput(jsonSchema{
		"nodes":         listField("Services with request, error and latency stats"),
		"edges":         listField("Calls between services with their stats, busiest first"),
		"windowSeconds": number("The window after clamping, to turn counts into rates"),
	})},
	"list_metrics": {"List metrics", pagedOutput(jsonSchema{"metrics": listField("Metric names and types")})},
	"metric_labels": {"Metric labels", pagedOutput(jsonSchema{
		"window": windowField, "labels": listField("Label names"),
	})},
	"metric_label_values": {"Metric label values", pagedOutput(jsonSchema{
		"window": windowField, "values": listField("Label values"),
	})},
	"query_metrics": {"Query metrics (PromQL)", output(jsonSchema{
		"window": windowField, "resultType": text("matrix, vector or scalar"),
		"series": arrayOf("Series", objectOf("", jsonSchema{
			"labels": anyValue("Label set"), "points": listField("[unixSeconds, value] pairs"),
		})),
		"returned": integer(""), "pointFormat": text(""), "stepSeconds": number(""),
		"scalar":     number("The value of a scalar result"),
		"moreSeries": boolean("More series matched than maxSeries"),
	})},
	"list_dashboards": {"List dashboards", output(jsonSchema{"dashboards": listField("Dashboards, with uiUrl")})},
	"get_dashboard": {"Get dashboard", output(jsonSchema{
		"uiUrl": uiURL,
		"id":    text(""), "projectId": text(""), "title": text(""), "description": text(""),
		"tabs":      anyValue("Tabs with their panels and queries"),
		"variables": anyValue("Dashboard variables (substituted as ${key} into panel queries)"),
	})},
	"list_correlation_sessions": {"List correlated sessions", output(jsonSchema{
		"sessions": listField("Sessions: id, service, window, trigger, uiUrl"), "returned": typed("integer", ""),
	})},
	"get_correlation_session": {"Get correlated session", output(jsonSchema{
		"session": anyValue("The session's summary"), "signals": listField("Linked logs and spans"),
		"signalCount": anyValue("How many signals the session has"),
		"impact":      anyValue("With includeImpact: incident_impact's result, or why it isn't available"),
		"uiUrl":       uiURL,
	})},
	"list_saved_queries": {"List saved queries", pagedOutput(jsonSchema{
		"savedQueries": listField("id (for run_saved_query), name (dashboard / panel), kind, its query, sql or " +
			"promql, dashboardId, uiUrl"),
	})},
	"run_saved_query": {"Run a saved query", output(withJobFields(merged(jsonSchema{
		"savedQuery": anyValue("id, name and kind"), "window": windowField, "logs": logList,
		"returned": integer(""), "series": listField("promql: series as query_metrics"), "uiUrl": uiURL,
	}, compactLogFields)))},

	"cost_summary": {"Cloud cost summary", output(jsonSchema{
		"today": text(""),
		"currencies": listField(
			"Per currency: month to date, forecast, last month, compared, 90 days",
		),
		"sources":       listField("Cost sources and their freshness"),
		"openAnomalies": number(""),
	})},
	"cost_explore": {"Explore cloud cost", output(jsonSchema{
		"periods":    listField("Periods, with whether each has data"),
		"currencies": listField("Per currency: groups with amounts per period"),
	})},
	"cost_anomalies": {"Cloud cost anomalies", output(jsonSchema{"result": listField("Anomalies, newest first")})},
	"cost_budgets": {"Cloud cost budgets", output(jsonSchema{
		"result": listField(
			"Budgets with spent, projected, percent, status, coverage",
		),
	})},
	"cost_recommendations": {"Cloud cost recommendations", pagedOutput(jsonSchema{
		"recommendations":    listField("Recommendations, largest savings first"),
		"flaggedCommitments": listField("Commitments unused or ending soon"),
		"coverage":           listField("Commitment coverage"),
		"refreshes":          listField("When each recommendation source last refreshed"),
	})},
	"posture_scores": {"Cloud posture scores", output(jsonSchema{
		"standards": listField("Per standard: passed of evaluated controls"),
		"open":      anyValue("Open findings by severity"), "suppressed": number(""),
		"resolved30d": number("Findings resolved in the last 30 days"),
		"coverage":    anyValue("Coverage counts"), "lastScanAt": text(""),
	})},
	"posture_findings": {"Cloud posture findings", pagedOutput(jsonSchema{
		"findings": listField("Findings, most severe first"),
	})},
	"posture_coverage": {"Cloud posture coverage", output(jsonSchema{
		"result": listField("Per connection, account and region: status, reason and runs"),
	})},

	"list_alerts": {"List alerts", pagedOutput(jsonSchema{
		"alerts": arrayOf("Alerts, firing first then newest", objectOf("", jsonSchema{
			"ruleId": text(""), "ruleName": text(""), "state": text("firing, pending or resolved"),
			"uiUrl":  text("Opens the rule in the Obzly UI"),
			"labels": anyValue(""), "value": number(""), "activeAt": text(""), "firedAt": text(""),
			"resolvedAt": text(""), "lastNotifiedAt": text(""),
		})),
		"countsByState": anyValue("Alerts per state, before filtering"),
	})},
	"alert_summary": {"Alert summary", output(jsonSchema{
		"firing": number(""), "pending": number(""), "rules": number(""),
		"silences": number("Current or upcoming silences"),
	})},
	"list_alert_rules": {"List alert rules", pagedOutput(jsonSchema{
		"rules": listField("Rules by name: source, query, threshold, timing, labels, last evaluation and error"),
	})},
	"alert_rule_activity": {"Alert rule activity", pagedOutput(jsonSchema{
		"days":         listField("The 7 UTC days, oldest first"),
		"trackedSince": text("Days before this are unknown, not zero"),
		"rules":        listField("Per rule, most firings first: firings and notifications per day"),
	})},
	"list_silences": {"List silences", pagedOutput(jsonSchema{
		"silences": listField("Silences, ending soonest first: matchers, window, comment, active"),
	})},

	"trace_summary": {"Trace summary", output(jsonSchema{
		"window": windowField, "current": anyValue("This window: count, errors, error rate, p50, p95"),
		"previous": anyValue("The same-length window before"), "windowMinutes": number(""),
		"rootSpansOnly": boolean(""), "stepMs": number(""), "countTrend": listField(""),
		"errorRateTrend": listField(""), "p50Trend": listField(""), "p95Trend": listField(""),
		"matchingTraces": number(""), "matchingTracesCapped": boolean(""), "matchingTracesCap": number(""),
	})},
	"service_errors": {"Service errors", listOutput(jsonSchema{
		"services": listField("Services, most errors first, with the previous window's counts"),
		"from":     text(""), "to": text(""), "previousFrom": text(""), "clamped": boolean(""),
	})},
	"incident_impact": {"Incident impact", listOutput(jsonSchema{
		"uiUrl":     uiURL,
		"services":  listField("Per service: error logs and error spans in the session window"),
		"sessionId": text(""), "windowStart": text(""), "windowEnd": text(""),
	})},
	"log_pattern_trends": {"Log pattern trends", listOutput(jsonSchema{
		"window": windowField,
		"patterns": arrayOf("Patterns", objectOf("", jsonSchema{
			"hash": text("Filter with pattern_hash=<hash>"), "pattern": text(""), "sample": text(""),
			"level": text(""), "services": anyValue(""), "workloads": anyValue(""),
			"count": number(""), "yesterday": number(""),
			"previousWeek": number(""), "expected": number("Lines if nothing changed"),
			"change": anyValue("new, spike, drop or none"),
			"series": listField("Lines per bucket (includeSeries)"),
		})),
		"totalLines": number(""), "distinctPatterns": number(""), "newCount": number(""),
		"spikeCount": number(""), "dropCount": number(""), "partial": boolean(""), "filterHint": text(""),
		"incomplete":   boolean("Newest logs unread: counts too low"),
		"comparedFrom": text("The window yesterday counts"), "comparedTo": text(""),
		"notEnoughHistory": boolean("Too few earlier logs to compare"),
		"bucketMs":         number(""), "buckets": listField(""), "other": anyValue(""),
	})},
	"explain_logs": {"Explain logs", listOutput(jsonSchema{
		"window": windowField, "baseline": windowField,
		"fields":       listField("Field values, largest share gain (when shrank, loss) first"),
		"patterns":     listField("Patterns that gained (when shrank, lost) most lines"),
		"shrank":       boolean("Clearly fewer logs than the baseline"),
		"currentTotal": number(""), "baselineTotal": number(""), "partial": boolean(""),
		"incomplete": boolean(""),
	})},
	"log_volume": {"Log volume", listOutput(jsonSchema{
		"services": listField("Lines per UTC day by service"), "days": listField("The UTC days"),
		"topServices": listField(""), "serviceCount": number(""),
		"oldestStored": anyValue(""), "retentionDays": number(""),
		"levels7d": anyValue("Lines per level over 7 days"), "today": anyValue(""),
		"yesterdaySoFar": anyValue(""), "bytesPerLine": anyValue(""), "rawBytesPerLine": anyValue(""),
		"storedBytes": anyValue(""), "noisyPatterns": listField("perDay: last 24 h"),
		"partial": boolean(""), "incomplete": boolean(""),
	})},
	"log_health_map": {"Log health map", listOutput(jsonSchema{
		"window": windowField, "groups": listField("Tiles, biggest first: lines, errors, warnings, 24 h earlier"),
		"groupBy": text(""), "hiddenTiles": number(""), "partial": boolean(""),
		"incomplete": boolean(""),
	})},
	"query_dashboard_panel": {"Query dashboard panel", listOutput(jsonSchema{
		"uiUrl":  uiURL,
		"window": windowField, "dashboard": text("Dashboard title"), "hint": text(""),
		"panels": listField("Without panelId: the dashboard's panels"),
		"panel":  anyValue("The panel run"), "buckets": listField("The panel's data points"),
		"columns": listField("A logs_sql panel: its result's columns"),
		"rows":    listField("A logs_sql panel: its result's rows"),
	})},

	"ingestion_status": {"Ingestion status", pagedOutput(jsonSchema{
		"sources":     listField("Sources with each signal's health, last seen and rate"),
		"generatedAt": text(""), "quietAfterMinutes": number(""), "stoppedAfterHours": number(""),
		"rateWindowMinutes": number(""), "moreSourcesNotReported": boolean(""),
		"refused": listField("What receivers refused in the last refusedWindowHours, by signal and " +
			"reason, most first; retried false means the sender dropped it; sources names who sent " +
			"records refused one by one (MESSAGE_EMPTY), at most 5"),
		"refusedWindowHours": number(""),
	})},
	"inventory_summary": {"Inventory summary", output(jsonSchema{
		"total": number(""), "kinds": anyValue("Assets by kind, then health"), "health": anyValue(""),
		"states": anyValue(""), "projects": listField("Counts per project"),
	})},
	"list_assets": {"List assets", pagedOutput(jsonSchema{
		"assets": listField("Assets, worst health first"),
	})},
	"get_asset": {"Get asset", listOutput(jsonSchema{
		"asset": anyValue("The asset with its attributes"), "parents": listField(""), "node": anyValue(""),
		"children": listField("At most 50"), "changes": listField("Recent changes"),
	})},
	"asset_changes": {"Asset changes", listOutput(jsonSchema{
		"changes": listField("Changes, newest first"), "hours": integer(""),
	})},
	"ai_usage_overview": {"AI usage overview", output(jsonSchema{
		"window": windowField, "kind": text("claude_code, coding_agents, llm, agents or evaluations"),
		"summary": anyValue(""), "previous": anyValue("The window before"), "latestEventAt": anyValue(""),
		"latestCallAt": anyValue(""), "users": anyValue(""), "models": anyValue(""), "tools": anyValue(""),
		"errors": anyValue(""), "groupBy": anyValue(""), "breakdown": anyValue(""),
		"agents": anyValue("agents: per agent runs, failures, latency, tool use, loops, cost"),
		"runs":   anyValue("agents: failed then slowest runs"), "conversations": anyValue("agents: costliest"),
		"loopRepeats":  anyValue("agents: calls of one tool in a run that count as a loop"),
		"codingAgents": anyValue("coding_agents: Codex CLI and Gemini CLI totals"),
		"evaluations":  anyValue("evaluations: per evaluation count, average, min, max, top labels"),
	})},
	"ai_budget_status": {"AI budget status", listOutput(jsonSchema{
		"budgets": listField("Budgets with this period's status (or \"no data\")"),
	})},
	"list_monitors": {"List synthetic monitors", pagedOutput(jsonSchema{
		"monitors": listField("Monitors by name: type, target, interval, locations, folder, destination"),
	})},
	"monitor_status": {"Synthetic monitor status", pagedOutput(jsonSchema{
		"window":   windowField,
		"monitors": listField("Monitors, down first: status, locations, uptimePercent, p95Ms (or \"no data\")"),
		"errors":   listField("Destinations whose results couldn't be read"),
	})},
	"web_analytics_report": {"Web analytics report", output(jsonSchema{
		"window": windowField, "totals": anyValue(""), "previous": anyValue("The window before, or \"no data\""),
		"rollups": anyValue(""), "live": anyValue(""), "sources": listField(""), "hosts": anyValue(""),
		"top": anyValue("Top lists by name"), "ipMode": text(""), "excludeBots": boolean(""),
		"geoAvailable": anyValue(""),
		"comparison":   anyValue("Whole hours: current, previous; or \"no data\""),
		"summaries":    anyValue("Hourly: enabled, until, started by this report"),
		"note":         text(""),
	})},
	"rum_apps": {"Web apps (RUM)", listOutput(jsonSchema{
		"apps":            listField("Allowed sites, sampleRate, limits, lastEventAt, events, bytes and refused today"),
		"clientIpWarning": text("Every visitor looks like one address: a proxy setting to fix"),
	})},
	"rum_overview": {"Real users overview", output(merged(rumFields, jsonSchema{
		"window": windowField, "totals": anyValue("sessions are approximate for 7d and 30d"),
		"previous": anyValue("The window before, or \"no data\""),
		"vitals":   anyValue("Per vital: p75, count, and counts of good, needsImprovement and poor"),
		"requests": listField("fetch and XHR calls; traceId and traceAt open one with get_trace"),
		"series":   anyValue("includeSeries: columns and rows"),
	}))},
	"rum_pages": {"Real users: pages", pagedOutput(merged(rumFields, jsonSchema{
		"pages": listField("Pages, most viewed first"), "otherPages": anyValue("Pages past the first 100, together"),
		"lcpParts":   anyValue("With page: ms of its LCP spent on ttfb, delay, load and render"),
		"lcpElement": text("With page: the usual LCP element"),
	}))},
	"rum_errors": {"Real users: errors", pagedOutput(merged(rumFields, jsonSchema{
		"errors": listField("Groups, most frequent first; group is for rum_error"),
	}))},
	"rum_error": {"Real users: one error", output(merged(rumFields, jsonSchema{
		"error": anyValue(""), "stack": text("A sample stack"), "sessions": listField("Recent sessions with it"),
	}))},
	"rum_sessions": {"Real users: sessions", output(merged(rumFields, jsonSchema{
		"sessions": listField("Newest first; id is for rum_session"),
		"readFrom": text("Start of what was read (at most the latest 24 h)"), "returned": typed("integer", ""),
		"nextCursor": typed("string", cursorFieldNote),
	}))},
	"rum_session": {"Real users: one session", pagedOutput(merged(rumFields, jsonSchema{
		"session": anyValue(""), "events": listField("In order; a field left out was not reported"),
		"moreEventsNotReturned": boolean("The session has more events than the site returns"),
	}))},
	// Write tools (tools_write.go, mcp:write only) share one result shape.
	"create_silence":      {"Create a silence", writeOutput},
	"expire_silence":      {"End a silence", writeOutput},
	"create_dashboard":    {"Create a dashboard", writeOutput},
	"add_dashboard_panel": {"Add a dashboard panel", writeOutput},
}

// describeTool builds a tool definition with its title and output schema; a
// tool without an entry in toolMetas gets a title from its name and the
// generic output schema.
func describeTool(name, description string, annotations *mcp.ToolAnnotations) *mcp.Tool {
	meta, ok := toolMetas[name]
	if !ok {
		meta = toolMeta{title: titleFromName(name), output: output(nil)}
	}
	return &mcp.Tool{
		Name: name, Title: meta.title, Description: description, Annotations: annotations,
		OutputSchema: meta.output,
	}
}

// output is a result schema: these properties plus resultMetaProperties.
func output(properties jsonSchema) jsonSchema {
	all := maps.Clone(resultMetaProperties)
	maps.Copy(all, properties)
	return jsonSchema{"type": "object", "properties": all}
}

// listOutput is a listResult's schema.
func listOutput(properties jsonSchema) jsonSchema {
	all := jsonSchema{"returned": typed("integer", ""), "total": typed("integer", "")}
	maps.Copy(all, properties)
	return output(all)
}

// pagedOutput is a paged listResult's schema (see pageResult).
func pagedOutput(properties jsonSchema) jsonSchema {
	all := jsonSchema{"offset": typed("integer", ""), "nextCursor": typed("string", cursorFieldNote)}
	maps.Copy(all, properties)
	return listOutput(all)
}

// text, integer, number, boolean and listField name what a field holds; the
// schema keeps only the description (see the top of this file).
func text(description string) jsonSchema {
	return anyValue(description)
}

func integer(description string) jsonSchema {
	return anyValue(description)
}

func number(description string) jsonSchema {
	return anyValue(description)
}

func boolean(description string) jsonSchema {
	return anyValue(description)
}

func listField(description string) jsonSchema {
	return anyValue(description)
}

func arrayOf(description string, items jsonSchema) jsonSchema {
	schema := anyValue(description)
	schema["items"] = items
	return schema
}

func objectOf(description string, properties jsonSchema) jsonSchema {
	schema := anyValue(description)
	if properties != nil {
		schema["properties"] = properties
	}
	return schema
}

// anyValue documents a field whose shape comes from the Site as is.
func anyValue(description string) jsonSchema {
	schema := jsonSchema{}
	if description != "" {
		schema["description"] = description
	}
	return schema
}

// typed is a field this server builds itself, so its type is fixed.
func typed(kind, description string) jsonSchema {
	schema := jsonSchema{"type": kind}
	if description != "" {
		schema["description"] = description
	}
	return schema
}

func titleFromName(name string) string {
	title := strings.ReplaceAll(name, "_", " ")
	if title == "" {
		return title
	}
	return strings.ToUpper(title[:1]) + title[1:]
}

// merged is a copy of a with b's properties added.
func merged(a, b jsonSchema) jsonSchema {
	all := maps.Clone(a)
	maps.Copy(all, b)
	return all
}

// withJobFields adds what a long-running query's result carries (see
// tools_jobs.go) to properties.
func withJobFields(properties jsonSchema) jsonSchema {
	all := jsonSchema{
		"queryId":           typed("string", "Pass to get_query_result, query_result_sql or cancel_query"),
		"status":            typed("string", "running, queued or done"),
		"progress":          anyValue("While running: phase, rows found so far, searchedThrough"),
		"retryAfterSeconds": integer("While running: call get_query_result again after this many seconds"),
		"rowsKept":          integer("Rows kept for paging and query_result_sql"),
		"moreMatches":       boolean("More rows matched than were kept"),
		"continueCursor":    text("Continues a search past the kept rows: pass as cursor to search_logs"),
		"nextCursor":        typed("string", cursorFieldNote),
	}
	maps.Copy(all, properties)
	return all
}
