package mcp_server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	metrics_core "obzly/internal/features/metrics/core"
	spans_core "obzly/internal/features/spans/core"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests of the tool contract: paging and filters on long lists, compact log
// output, argument aliases, deep links and saved queries.

// siteFake answers Site calls by path; anything else is a test failure.
type siteFake struct {
	t        *testing.T
	mu       sync.Mutex
	requests []*http.Request
	bodies   []map[string]any
	answer   func(r *http.Request, body map[string]any) any
}

// siteError is an answer with an error status (siteFake).
type siteError struct {
	status  int
	message string
}

func Test_ListMetrics_FiltersByNameAndPagesThroughEveryName(t *testing.T) {
	metrics := make([]metrics_core.MetricNameInfo, 0, 3000)
	for i := range 3000 {
		metrics = append(metrics, metrics_core.MetricNameInfo{Name: fmt.Sprintf("app_metric_%04d", i), Type: "gauge"})
	}
	metrics = append(metrics, metrics_core.MetricNameInfo{Name: "http_requests_total", Type: "counter"})
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return metrics_core.ListMetricNamesResponseDTO{Metrics: metrics}
	})
	tools := site.tools(false)
	args := namesArgs{projectArgs: projectArgs{Project: uuid.NewString()}}

	seen := map[string]bool{}
	for page := 0; ; page++ {
		require.Less(t, page, 20)
		out, err := tools.listMetrics(context.Background(), testUser(), args)
		require.NoError(t, err)
		result := out.(map[string]any)
		assert.Equal(t, 3001, result["total"])
		for _, metric := range result["metrics"].([]metrics_core.MetricNameInfo) {
			seen[metric.Name] = true
		}
		next, _ := result["nextCursor"].(string)
		if next == "" {
			break
		}
		args.Cursor = next
	}
	assert.Len(t, seen, 3001, "every name is reachable")

	out, err := tools.listMetrics(context.Background(), testUser(), namesArgs{
		projectArgs: args.projectArgs, listPageArgs: listPageArgs{Name: "HTTP_"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, out.(map[string]any)["total"])

	_, err = tools.listMetrics(context.Background(), testUser(), namesArgs{
		projectArgs: args.projectArgs, listPageArgs: listPageArgs{Name: "app", Cursor: args.Cursor},
	})
	assert.ErrorIs(t, err, errCursorMismatch, "a cursor belongs to its filter")
}

func Test_MetricLabels_AsksTheSiteForOneMetricsLabelNames(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return metrics_core.ListLabelNamesResponseDTO{Names: []string{"__name__", "http_route", "service_name"}}
	})
	project := uuid.NewString()

	out, err := site.tools(false).metricLabels(context.Background(), testUser(), labelNamesArgs{
		projectArgs: projectArgs{Project: project}, Metric: "http_server_duration",
		listPageArgs: listPageArgs{Name: "route"},
	})

	require.NoError(t, err)
	request := site.last()
	assert.Equal(t, "/api/v1/metrics/query/label-names/"+project, request.URL.Path)
	matchers := site.lastBody()["matchers"].([]any)
	assert.Equal(t, "http_server_duration", matchers[0].(map[string]any)["value"])
	result := out.(map[string]any)
	assert.Equal(t, []string{"http_route"}, result["labels"])
	assert.Contains(t, result, "window")
}

func Test_MetricLabelValues_FiltersByValue(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return metrics_core.ListLabelValuesResponseDTO{Values: []string{"checkout-api", "checkout-worker", "search"}}
	})

	out, err := site.tools(false).metricLabelValues(context.Background(), testUser(), labelValuesArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, Label: "service_name", Value: "CHECKOUT",
	})

	require.NoError(t, err)
	result := out.(map[string]any)
	assert.Equal(t, []string{"checkout-api", "checkout-worker"}, result["values"])
	assert.Equal(t, 2, result["total"])
}

func Test_GetTrace_SummarizesFiltersAndPagesItsSpans(t *testing.T) {
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	spans := []spans_core.SpanDTO{
		{SpanID: "root", Name: "GET /checkout", ServiceName: "gateway", StartTime: start, StatusCode: "OK",
			Attributes: map[string]any{"http_route": "/checkout"}},
		{SpanID: "a", ParentSpanID: "root", Name: "charge", ServiceName: "payments", StartTime: start.Add(time.Millisecond),
			StatusCode: "ERROR", StatusMessage: "card declined"},
		{SpanID: "a1", ParentSpanID: "a", Name: "SELECT", ServiceName: "payments", StartTime: start.Add(2 * time.Millisecond),
			StatusCode: "OK"},
		{SpanID: "b", ParentSpanID: "root", Name: "reserve", ServiceName: "inventory", StartTime: start.Add(3 * time.Millisecond),
			StatusCode: "OK"},
	}
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return spans_core.GetTraceResponseDTO{TraceID: "abc", Spans: spans}
	})
	tools := site.tools(false)
	args := getTraceArgs{projectArgs: projectArgs{Project: uuid.NewString()}, TraceID: "abc"}

	out, err := tools.getTrace(context.Background(), testUser(), args)
	require.NoError(t, err)
	whole := out.(map[string]any)
	assert.Equal(t, 4, whole["spanCount"])
	assert.Equal(t, 1, whole["errorSpans"])
	assert.Equal(t, map[string]int{"spans": 2, "errors": 1}, whole["services"].(map[string]map[string]int)["payments"])
	first := whole["spans"].([]map[string]any)[0]
	assert.Equal(t, "root", first["spanId"])
	assert.NotContains(t, first, "attributes", "summary by default")

	args.SpanID = "a"
	out, err = tools.getTrace(context.Background(), testUser(), args)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "a1"}, spanIDs(out))

	args.SpanID, args.ErrorsOnly = "", true
	out, err = tools.getTrace(context.Background(), testUser(), args)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, spanIDs(out))

	args.ErrorsOnly, args.Service, args.Detail, args.Limit = false, "", "full", 2
	out, err = tools.getTrace(context.Background(), testUser(), args)
	require.NoError(t, err)
	page := out.(map[string]any)
	assert.Equal(t, []string{"root", "a"}, spanIDs(page))
	assert.Contains(t, page["spans"].([]map[string]any)[0], "attributes")
	args.Cursor = page["nextCursor"].(string)
	out, err = tools.getTrace(context.Background(), testUser(), args)
	require.NoError(t, err)
	assert.Equal(t, []string{"a1", "b"}, spanIDs(out))
}

func Test_ListTraces_CursorContinuesWithOlderTracesWithoutRepeats(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	// Two traces share a start: the page boundary falls between them.
	starts := []time.Time{now.Add(-time.Minute), now.Add(-2 * time.Minute), now.Add(-2 * time.Minute),
		now.Add(-3 * time.Minute), now.Add(-4 * time.Minute)}
	site := newSiteFake(t, func(_ *http.Request, body map[string]any) any {
		var request spans_core.ListTracesRequestDTO
		encoded, _ := json.Marshal(body)
		require.NoError(t, json.Unmarshal(encoded, &request))
		var traces []spans_core.TraceSummaryDTO
		for i, start := range starts {
			if !start.After(*request.TimeRange.To) && len(traces) < request.Limit {
				traces = append(traces, spans_core.TraceSummaryDTO{TraceID: fmt.Sprintf("t%d", i), StartTime: start})
			}
		}
		return spans_core.ListTracesResponseDTO{Traces: traces}
	})
	tools := site.tools(false)
	args := listTracesArgs{projectArgs: projectArgs{Project: uuid.NewString()}, Limit: 2, Since: "1h"}

	var ids []string
	for page := 0; page < 6; page++ {
		out, err := tools.listTraces(context.Background(), testUser(), args)
		require.NoError(t, err)
		result := out.(map[string]any)
		for _, trace := range result["traces"].([]map[string]any) {
			ids = append(ids, trace["traceId"].(string))
		}
		next, _ := result["nextCursor"].(string)
		if next == "" {
			break
		}
		args.Cursor = next
	}
	assert.Equal(t, []string{"t0", "t1", "t2", "t3", "t4"}, ids)
}

func Test_ServiceMap_FocusesOnAServiceAndPagesItsCallsBusiestFirst(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return map[string]any{
			"nodes": []any{map[string]any{"name": "gateway"}, map[string]any{"name": "payments"},
				map[string]any{"name": "inventory"}, map[string]any{"name": "mailer"}},
			"edges": []any{
				map[string]any{"src": "gateway", "dst": "inventory", "callCount": 10},
				map[string]any{"src": "gateway", "dst": "payments", "callCount": 50},
				map[string]any{"src": "payments", "dst": "mailer", "callCount": 5},
			},
			"windowSeconds": 3600,
		}
	})
	tools := site.tools(false)

	out, err := tools.serviceMap(context.Background(), testUser(), serviceMapArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, Service: "payments", Limit: 1,
	})

	require.NoError(t, err)
	result := out.(map[string]any)
	assert.Len(t, result["nodes"], 3, "payments and its neighbours")
	edges := result["edges"].([]map[string]any)
	require.Len(t, edges, 1)
	assert.Equal(t, "gateway", edges[0]["src"], "the busiest call first")
	assert.Equal(t, 2, result["total"])
	assert.NotEmpty(t, result["nextCursor"])
}

func Test_ListAssets_PagesWithTheSitesOffsetAndTakesListsOrStrings(t *testing.T) {
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		offset := r.URL.Query().Get("offset")
		return map[string]any{"total": 3, "assets": []any{map[string]any{"id": "asset-" + offset, "kind": "pod"}}}
	})
	tools := site.tools(false)

	out, err := tools.listAssets(context.Background(), testUser(), listAssetsArgs{
		Kind: []any{"pod", "node"}, Health: "critical, warning", Limit: 1,
	})
	require.NoError(t, err)
	query := site.last().URL.Query()
	assert.Equal(t, "pod,node", query.Get("kind"))
	assert.Equal(t, "critical,warning", query.Get("health"))
	assert.Equal(t, "0", query.Get("offset"))
	next := out.(map[string]any)["nextCursor"].(string)

	_, err = tools.listAssets(context.Background(), testUser(), listAssetsArgs{
		Kind: "pod,node", Health: []any{"critical", "warning"}, Limit: 1, Cursor: next,
	})
	require.NoError(t, err, "the list and string forms are the same filter")
	assert.Equal(t, "1", site.last().URL.Query().Get("offset"))

	_, err = tools.listAssets(context.Background(), testUser(), listAssetsArgs{Kind: []any{1}})
	assert.ErrorContains(t, err, "kind must be a list of strings")
}

func Test_LogPage_Compact_HoistsSharedFieldsAndKeepsEveryValue(t *testing.T) {
	entries := []map[string]any{
		{"id": "1", "timestamp": "t1", "level": "error", "message": "boom",
			"fields": map[string]any{"k8s_namespace_name": "shop", "k8s_pod_name": "api-1", "level": "x"}},
		{"id": "2", "timestamp": "t2", "level": "info", "message": "ok", "traceId": "abc",
			"fields": map[string]any{"k8s_namespace_name": "shop", "k8s_pod_name": "api-2"}},
	}

	page := logPage(entries, formatCompact)

	assert.Equal(t, map[string]any{"k8s_namespace_name": "shop"}, page["common"])
	assert.Equal(t, []string{"id", "timestamp", "level", "message", "traceId", "k8s_pod_name", "fields.level"},
		page["columns"])
	assert.Equal(t, [][]any{
		{"1", "t1", "error", "boom", nil, "api-1", "x"},
		{"2", "t2", "info", "ok", "abc", "api-2", nil},
	}, page["rows"])
	assert.Equal(t, map[string]any{"logs": entries}, logPage(entries, formatJSON))
}

func Test_SearchLogs_CompactFormat_FitsMoreLogsPerResult(t *testing.T) {
	logs := make([]logs_core.LogItemDTO, 200)
	for i := range logs {
		logs[i] = logs_core.LogItemDTO{ID: fmt.Sprintf("log-%03d", i), Timestamp: time.Now().UTC(), Level: "info",
			Message: "request served", Fields: map[string]any{
				"k8s_cluster_name": "prod-eu", "k8s_namespace_name": "checkout", "k8s_deployment_name": "checkout-api",
				"k8s_container_name": "api", "service_name": "checkout-api", "host_name": strings.Repeat("node", 20),
				"k8s_pod_name": fmt.Sprintf("checkout-api-%03d", i), "http_status_code": 200,
			}}
	}
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return logs_core.LogQueryResponseDTO{Logs: logs, Total: 200}
	})
	tools := site.tools(false)
	args := searchLogsArgs{projectArgs: projectArgs{Project: uuid.NewString()}, Limit: 200, CountTotal: true}

	verbose, err := tools.searchLogs(context.Background(), testUser(), args)
	require.NoError(t, err)
	args.Format = "compact"
	compact, err := tools.searchLogs(context.Background(), testUser(), args)
	require.NoError(t, err)

	verboseResult, compactResult := verbose.(map[string]any), compact.(map[string]any)
	assert.Greater(t, compactResult["returned"], verboseResult["returned"])
	assert.Contains(t, compactResult["common"], "k8s_cluster_name")
	assert.NotContains(t, compactResult, "logs")
	assert.Len(t, compactResult["rows"], compactResult["returned"].(int))

	args.Format = "table"
	_, err = tools.searchLogs(context.Background(), testUser(), args)
	assert.ErrorIs(t, err, errLogFormat)
}

func Test_SearchLogs_CompactFormat_AppliesToAJobsPage(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return logs_queryjobs.JobDTO{ID: "job-1", Kind: "search", Status: "done", Rows: 2,
			Page: &logs_queryjobs.PageDTO{Columns: []string{"id", "timestamp", "level", "message", "fields"},
				Rows: [][]any{{"a", "2026-12-01T10:00:00Z", "error", "boom", `{"service_name":"checkout"}`},
					{"b", "2026-12-01T09:59:00Z", "error", "boom", `{"service_name":"checkout"}`}}}}
	})

	out, err := site.tools(false).searchLogs(context.Background(), testUser(), searchLogsArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, Format: "compact",
	})

	require.NoError(t, err)
	result := out.(map[string]any)
	assert.Equal(t, map[string]any{"service_name": "checkout"}, result["common"])
	assert.Len(t, result["rows"], 2)
	assert.NotContains(t, result, "logs")
}

// Regression: a cursor from another search went to the Site, which only
// answered "invalid cursor".
func Test_SearchLogs_CursorFromAnotherSearch_SaysSo(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		t.Fatal("the Site must not be called")
		return nil
	})
	project := projectArgs{Project: uuid.NewString()}
	cursor := encodeCursor("search_logs", searchFilter(searchLogsArgs{projectArgs: project, Query: "level:error"}),
		pageCursor{Next: jobCursorPrefix + "q_x", Offset: 50})

	_, err := site.tools(false).searchLogs(context.Background(), testUser(), searchLogsArgs{
		projectArgs: project, Query: "level:warn", Cursor: cursor,
	})

	assert.ErrorIs(t, err, errCursorMismatch)
	assert.False(t, isOwnCursor(logs_core.Cursor{Timestamp: time.Now(), ID: "a"}.Encode()), "a Site cursor")
}

func Test_LogContext_AcceptsIDAsAnAliasAndCompactFormat(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		anchor := logs_core.LogItemDTO{ID: "anchor", Timestamp: at, Message: "boom", Fields: map[string]any{"pod": "a"}}
		return logs_core.LogContextResponseDTO{Anchor: &anchor, WindowMinutes: 60,
			Before: []logs_core.LogItemDTO{{ID: "b1", Timestamp: at.Add(-time.Second), Fields: map[string]any{"pod": "a"}}}}
	})

	out, err := site.tools(false).logContext(context.Background(), testUser(), logContextArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, ID: "anchor", Timestamp: at.Format(time.RFC3339Nano),
		Format: "compact",
	})

	require.NoError(t, err)
	assert.Equal(t, "anchor", site.lastBody()["anchor"].(map[string]any)["id"])
	result := out.(map[string]any)
	assert.Equal(t, map[string]any{"pod": "a"}, result["common"])
	assert.IsType(t, []any{}, result["log"])
	assert.Len(t, result["before"], 1)
}

func Test_GetCorrelationSession_HasTheSameShapeWithAndWithoutImpact(t *testing.T) {
	session := uuid.NewString()
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if strings.HasSuffix(r.URL.Path, "/impact") {
			return map[string]any{"sessionId": session, "services": []any{map[string]any{"service": "payments"}}}
		}
		return map[string]any{"session": map[string]any{"id": session}, "signals": []any{map[string]any{"kind": "log"}}}
	})
	tools := site.tools(false)
	args := correlationGetArgs{projectArgs: projectArgs{Project: uuid.NewString()}, SessionID: session}

	plain, err := tools.getCorrelationSession(context.Background(), testUser(), args)
	require.NoError(t, err)
	args.IncludeImpact = true
	withImpact, err := tools.getCorrelationSession(context.Background(), testUser(), args)
	require.NoError(t, err)

	for _, out := range []any{plain, withImpact} {
		result := out.(map[string]any)
		assert.Equal(t, session, result["session"].(map[string]any)["id"])
		assert.Len(t, result["signals"], 1)
	}
	assert.NotContains(t, plain, "impact")
	assert.Contains(t, withImpact, "impact")
	assert.NotContains(t, plain, "signalCount", "an older Site sends none")
}

func Test_GetCorrelationSession_WhenTheSiteCountsSignals_PassesTheCountOn(t *testing.T) {
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return map[string]any{"session": map[string]any{"id": "s", "monitorId": "mon-1"}, "signals": []any{},
			"signalCount": 1234}
	})

	out, err := site.tools(false).getCorrelationSession(context.Background(), testUser(),
		correlationGetArgs{projectArgs: projectArgs{Project: uuid.NewString()}, SessionID: uuid.NewString()})

	require.NoError(t, err)
	assert.EqualValues(t, 1234, out.(map[string]any)["signalCount"])
	assert.Equal(t, "mon-1", out.(map[string]any)["session"].(map[string]any)["monitorId"])
}

func Test_ProjectID_IsAcceptedForProject(t *testing.T) {
	useLimiter(t, &allowAllLimiter{})
	project := uuid.NewString()
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return spans_core.ListServicesResponseDTO{Services: []string{"checkout"}}
	})
	session := connectInMemory(t, buildServer(site.handler(), false, "test", false))

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_services",
		Arguments: map[string]any{"projectId": project}})

	require.NoError(t, err)
	require.False(t, result.IsError, resultText(result))
	assert.Equal(t, "/api/v1/traces/query/services/"+project, site.last().URL.Path)
}

func Test_ResolveProject_RemembersANameBrieflyPerUserAndSite(t *testing.T) {
	projectID := uuid.NewString()
	lists := 0
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if r.URL.Path == "/api/v1/projects" {
			lists++
			return map[string]any{"projects": []any{map[string]any{"id": projectID, "name": "Checkout"}}}
		}
		return spans_core.ListServicesResponseDTO{}
	})
	tools := site.tools(false)
	user := testUser()
	t.Cleanup(func() { clear(projectNames.entries) })

	for range 3 {
		id, err := tools.resolveProject(context.Background(), user, projectArgs{Project: "checkout"})
		require.NoError(t, err)
		assert.Equal(t, projectID, id)
	}
	assert.Equal(t, 1, lists)

	_, err := tools.resolveProject(context.Background(), testUser(), projectArgs{Project: "Checkout"})
	require.NoError(t, err)
	assert.Equal(t, 2, lists, "another user looks it up again")

	previous := projectNames.now
	projectNames.now = func() time.Time { return time.Now().Add(projectNameTTL + time.Second) }
	t.Cleanup(func() { projectNames.now = previous })
	_, err = tools.resolveProject(context.Background(), user, projectArgs{Project: "Checkout"})
	require.NoError(t, err)
	assert.Equal(t, 3, lists, "an old entry is looked up again")
}

func Test_Links_WithoutPublicURL_AreLeftOut(t *testing.T) {
	useLinkBase(t, "", "")
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return map[string]any{"id": "d1", "title": "Checkout"}
	})

	out, err := site.tools(false).getDashboard(context.Background(), testUser(), dashboardArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, DashboardID: uuid.NewString(),
	})

	require.NoError(t, err)
	assert.NotContains(t, out, "uiUrl")
}

func Test_Links_OpenTheViewOnTheSiteTheToolRead(t *testing.T) {
	project, dashboard := uuid.NewString(), uuid.NewString()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if strings.Contains(r.URL.Path, "/traces/") {
			return spans_core.GetTraceResponseDTO{TraceID: "abc", Spans: []spans_core.SpanDTO{
				{SpanID: "root", ServiceName: "gateway", StartTime: start}}}
		}
		if strings.Contains(r.URL.Path, "/logs/") {
			return logs_core.LogQueryResponseDTO{Logs: []logs_core.LogItemDTO{{ID: "1"}}, Total: 1}
		}
		return map[string]any{"id": dashboard}
	})
	useLinkBase(t, "https://obzly.example.com", "")
	tools := site.tools(true)
	projectOnSite := projectArgs{siteArg: siteArg{Site: "eu-1"}, Project: project}

	out, err := tools.getDashboard(context.Background(), testUser(), dashboardArgs{projectArgs: projectOnSite,
		DashboardID: dashboard})
	require.NoError(t, err)
	link := linkQuery(t, out.(map[string]any)["uiUrl"].(string))
	assert.Equal(t, url.Values{"site": {"eu-1"}, "project": {project}, "tab": {"dashboards"},
		"dashboard": {dashboard}}, link)

	out, err = tools.getTrace(context.Background(), testUser(), getTraceArgs{projectArgs: projectOnSite, TraceID: "abc"})
	require.NoError(t, err)
	link = linkQuery(t, out.(map[string]any)["uiUrl"].(string))
	assert.Equal(t, "traces", link.Get("tab"))
	assert.Equal(t, "abc", link.Get("trace"))
	assert.Equal(t, start.Format(time.RFC3339Nano), link.Get("at"))

	out, err = tools.searchLogs(context.Background(), testUser(), searchLogsArgs{projectArgs: projectOnSite,
		Query: "level:error", Since: "6h", CountTotal: true})
	require.NoError(t, err)
	link = linkQuery(t, out.(map[string]any)["uiUrl"].(string))
	assert.Equal(t, "search", link.Get("tab"))
	assert.Equal(t, "level:error", link.Get("q"))
	assert.NotEmpty(t, link.Get("from"))
}

func Test_ListSavedQueries_ListsThePanelsThatQuery(t *testing.T) {
	useLinkBase(t, "", "")
	dashboard := uuid.NewString()
	site := newSiteFake(t, func(*http.Request, map[string]any) any {
		return map[string]any{"dashboards": []any{savedDashboard(dashboard)}}
	})

	out, err := site.tools(false).listSavedQueries(context.Background(), testUser(), listSavedQueriesArgs{
		projectArgs: projectArgs{Project: uuid.NewString()},
	})

	require.NoError(t, err)
	result := out.(map[string]any)
	saved := result["savedQueries"].([]map[string]any)
	require.Len(t, saved, 3, "the spans panel aggregates and is left out")
	kinds := map[string]map[string]any{}
	for _, item := range saved {
		kinds[item["kind"].(string)] = item
	}
	assert.Equal(t, dashboard+":p-sql", kinds["sql"]["id"])
	assert.Equal(t, "SELECT count(*) FROM logs", kinds["sql"]["sql"])
	assert.Equal(t, "Checkout / Errors", kinds["search"]["name"])
	assert.Contains(t, kinds["promql"]["promql"], "http_requests_total")

	out, err = site.tools(false).listSavedQueries(context.Background(), testUser(), listSavedQueriesArgs{
		projectArgs: projectArgs{Project: uuid.NewString()}, Kind: "sql",
	})
	require.NoError(t, err)
	assert.Equal(t, 1, out.(map[string]any)["total"])
}

func Test_RunSavedQuery_RunsTheSearchOrSQLThroughTheirTools(t *testing.T) {
	useLinkBase(t, "", "")
	project, dashboard := uuid.NewString(), uuid.NewString()
	site := newSiteFake(t, func(r *http.Request, _ map[string]any) any {
		if r.Method == http.MethodGet {
			return savedDashboard(dashboard)
		}
		return logs_queryjobs.JobDTO{ID: "job-1", Status: "running", RetryAfterSeconds: 5}
	})
	tools := site.tools(false)
	args := runSavedQueryArgs{projectArgs: projectArgs{Project: project}, SavedQueryID: dashboard + ":p-search",
		Variables: map[string]string{"service": "payments"}}

	out, err := tools.runSavedQuery(context.Background(), testUser(), args)

	require.NoError(t, err)
	assert.Equal(t, "/api/v1/logs/query/jobs/"+project, site.last().URL.Path)
	started := site.lastBody()
	assert.Equal(t, "search", started["kind"])
	condition := started["search"].(map[string]any)["query"].(map[string]any)["condition"].(map[string]any)
	assert.Equal(t, "payments", condition["value"], "dashboard variables are substituted")
	result := out.(map[string]any)
	assert.Equal(t, "running", result["status"], "a slow saved query is a job like any search")
	assert.Equal(t, "search", result["savedQuery"].(map[string]any)["kind"])

	args.SavedQueryID = dashboard + ":p-sql"
	_, err = tools.runSavedQuery(context.Background(), testUser(), args)
	require.NoError(t, err)
	started = site.lastBody()
	assert.Equal(t, "sql", started["kind"])
	assert.Equal(t, "SELECT count(*) FROM logs", started["sql"].(map[string]any)["sql"])

	args.SavedQueryID = dashboard + ":p-spans"
	_, err = tools.runSavedQuery(context.Background(), testUser(), args)
	assert.ErrorContains(t, err, "list_saved_queries")
	args.SavedQueryID = "not-an-id"
	_, err = tools.runSavedQuery(context.Background(), testUser(), args)
	assert.ErrorContains(t, err, "savedQueryId must be")
}

// newSiteFake also turns links off (the test .env may set PUBLIC_URL); a test
// that wants them calls useLinkBase after it.
func newSiteFake(t *testing.T, answer func(r *http.Request, body map[string]any) any) *siteFake {
	t.Helper()
	useLinkBase(t, "", "")
	return &siteFake{t: t, answer: answer}
}

func (f *siteFake) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		f.mu.Lock()
		f.requests, f.bodies = append(f.requests, r), append(f.bodies, body)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		answer := f.answer(r, body)
		if failed, ok := answer.(siteError); ok {
			w.WriteHeader(failed.status)
			answer = map[string]any{"error": failed.message}
		}
		require.NoError(f.t, json.NewEncoder(w).Encode(answer))
	})
}

func (f *siteFake) tools(controlPlane bool) *toolSet {
	return &toolSet{exec: &apiExecutor{engine: f.handler(), controlPlane: controlPlane}}
}

func (f *siteFake) last() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(f.t, f.requests)
	return f.requests[len(f.requests)-1]
}

func (f *siteFake) lastBody() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	require.NotEmpty(f.t, f.bodies)
	return f.bodies[len(f.bodies)-1]
}

func testUser() *users_models.User {
	return &users_models.User{ID: uuid.New()}
}

func useLinkBase(t *testing.T, base, site string) {
	t.Helper()
	previous := appLinkBase
	appLinkBase = func() (string, string) { return base, site }
	t.Cleanup(func() { appLinkBase = previous })
}

func linkQuery(t *testing.T, link string) url.Values {
	t.Helper()
	parsed, err := url.Parse(link)
	require.NoError(t, err)
	assert.Equal(t, "https://obzly.example.com/", parsed.Scheme+"://"+parsed.Host+parsed.Path)
	return parsed.Query()
}

func spanIDs(out any) []string {
	var ids []string
	for _, span := range out.(map[string]any)["spans"].([]map[string]any) {
		ids = append(ids, span["spanId"].(string))
	}
	return ids
}

// savedDashboard has one panel of each source.
func savedDashboard(id string) map[string]any {
	return map[string]any{
		"id": id, "title": "Checkout",
		"variables": []any{map[string]any{"key": "service", "defaultValue": "checkout"}},
		"tabs": []any{map[string]any{"title": "Main", "panels": []any{
			map[string]any{"id": "p-search", "title": "Errors", "source": "logs", "query": map[string]any{
				"type": "condition", "condition": map[string]any{
					"field": "service_name", "operator": "equals", "value": "${service}"}}},
			map[string]any{"id": "p-sql", "title": "Count", "source": "logs_sql", "sql": "SELECT count(*) FROM logs"},
			map[string]any{"id": "p-prom", "title": "Rate", "source": "metrics",
				"promQuery": `sum(rate(http_requests_total{service="${service}"}[5m]))`},
			map[string]any{"id": "p-spans", "title": "Latency", "source": "spans", "serviceName": "checkout"},
		}}},
	}
}
