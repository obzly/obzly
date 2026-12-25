package mcp_server

import (
	"strings"

	access_tokens "obzly/internal/features/access_tokens"
)

// toolToolsets puts every tool in one toolset (access_tokens.Toolsets). A
// tool missing here is served as core; Test_EveryTool_HasAToolset catches it.
var toolToolsets = map[string]string{
	"list_sites": "core", "list_projects": "core", "whoami": "core",
	"search_logs": "core", "log_context": "core", "query_logs_sql": "core", "log_patterns": "core",
	"log_fields": "core", "log_pattern_trends": "core", "explain_logs": "core", "log_volume": "core",
	"log_health_map": "core",
	"list_traces":    "core", "get_trace": "core", "list_services": "core", "list_operations": "core",
	"service_map": "core", "trace_summary": "core", "service_errors": "core",
	"list_metrics": "core", "metric_label_values": "core", "metric_labels": "core", "query_metrics": "core",
	"list_alerts": "core", "alert_summary": "core", "list_alert_rules": "core", "alert_rule_activity": "core",
	"list_silences": "core", "ingestion_status": "core",
	"get_query_result": "core", "query_result_sql": "core", "cancel_query": "core",

	"list_dashboards": "dashboards", "get_dashboard": "dashboards", "query_dashboard_panel": "dashboards",
	// Saved queries are dashboard panels.
	"list_saved_queries": "dashboards", "run_saved_query": "dashboards",
	"list_correlation_sessions": "correlation", "get_correlation_session": "correlation",
	"incident_impact": "correlation",
	"list_monitors":   "synthetics", "monitor_status": "synthetics",
	"inventory_summary": "inventory", "list_assets": "inventory", "get_asset": "inventory",
	"asset_changes": "inventory",
	"cost_summary":  "cost", "cost_explore": "cost", "cost_anomalies": "cost", "cost_budgets": "cost",
	"cost_recommendations": "cost",
	"posture_scores":       "posture", "posture_findings": "posture", "posture_coverage": "posture",
	"ai_usage_overview": "ai_usage", "ai_budget_status": "ai_usage",
	"web_analytics_report": "web_analytics",
	"rum_apps":             "rum", "rum_overview": "rum", "rum_pages": "rum", "rum_errors": "rum", "rum_error": "rum",
	"rum_sessions": "rum", "rum_session": "rum",
	"create_silence": "write", "expire_silence": "write", "create_dashboard": "write",
	"add_dashboard_panel": "write",
}

// resourceToolsets maps a resource or template name; the rest are core.
var resourceToolsets = map[string]string{
	"dashboards": "dashboards", "dashboard": "dashboards",
	"saved-views-cost": "cost", "saved-views-posture": "posture",
}

func toolsetOfTool(name string) string {
	if toolset, ok := toolToolsets[name]; ok {
		return toolset
	}
	return access_tokens.ToolsetCore
}

func toolsetOfResource(name string) string {
	if toolset, ok := resourceToolsets[name]; ok {
		return toolset
	}
	return access_tokens.ToolsetCore
}

// toolsetOfResourceURI reads the toolset from a resource URI's shape (see
// splitResourceURI): saved-views/{kind} or a project's dashboards.
func toolsetOfResourceURI(uri string) string {
	rest := strings.TrimPrefix(uri, resourceScheme)
	if kind, ok := strings.CutPrefix(rest, "saved-views/"); ok {
		return toolsetOfResource("saved-views-" + kind)
	}
	parts := strings.Split(rest, "/")
	for i, part := range parts {
		if part == "dashboards" && i >= 2 && parts[i-2] == "projects" {
			return "dashboards"
		}
	}
	return access_tokens.ToolsetCore
}
