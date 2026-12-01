package mcp_server

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	metrics_core "obzly/internal/features/metrics/core"
	spans_core "obzly/internal/features/spans/core"
)

// Paging and filters for lists the Site returns whole (names, spans, service
// map edges) or pages only by time (traces): every one a tool used to cut
// with no way to reach the rest.

const (
	defaultNames  = 200
	maxNames      = 1000
	defaultSpans  = 100
	maxSpans      = 500
	defaultEdges  = 200
	maxEdges      = 1000
	traceDetail   = "full"
	cursorPartSep = "|"
)

// spanSummaryKeys are what get_trace shows of a span unless detail is full.
var spanSummaryKeys = []string{"spanId", "parentSpanId", "serviceName", "name", "kind", "startTime", "durationMs",
	"statusCode", "statusMessage"}

// pageNames filters items whose name contains page.Name and returns one page
// of them; scope is the call's other arguments (they must repeat with a cursor).
func pageNames[T any](
	tool string,
	scope any,
	page listPageArgs,
	key string,
	items []T,
	nameOf func(T) string,
	extra map[string]any,
) (map[string]any, error) {
	needle := strings.ToLower(strings.TrimSpace(page.Name))
	matching := items
	if needle != "" {
		matching = make([]T, 0, len(items))
		for _, item := range items {
			if strings.Contains(strings.ToLower(nameOf(item)), needle) {
				matching = append(matching, item)
			}
		}
	}
	if matching == nil {
		matching = []T{}
	}
	filter := []any{scope, needle}
	selected, offset, err := pageOf(tool, filter, strings.TrimSpace(page.Cursor), matching,
		clampLimit(page.Limit, defaultNames, maxNames))
	if err != nil {
		return nil, err
	}
	return pageResult(tool, filter, key, selected, offset, len(matching), extra), nil
}

func identity(s string) string { return s }

// metricMatchers selects one metric's series (none: every metric).
func metricMatchers(metric string) []metrics_core.MatcherDTO {
	if strings.TrimSpace(metric) == "" {
		return nil
	}
	return []metrics_core.MatcherDTO{
		{Name: "__name__", Type: metrics_core.MatchEqual, Value: strings.TrimSpace(metric)},
	}
}

// traceListWindow is list_traces' window: the arguments' on the first page,
// the cursor's after that (its end moves back to the last trace returned), and
// the traces already returned that started exactly at that end.
func traceListWindow(args windowArgs, position pageCursor) (*logs_core.TimeRangeDTO, []string, error) {
	if position.Next == "" {
		window, err := args.windowWithin(maxTraceWindow)
		return window, nil, err
	}
	parts := strings.Split(position.Next, cursorPartSep)
	if len(parts) < 2 {
		return nil, nil, errors.New("invalid cursor - pass nextCursor exactly as a result returned it")
	}
	from, fromErr := time.Parse(time.RFC3339Nano, parts[0])
	to, toErr := time.Parse(time.RFC3339Nano, parts[1])
	if fromErr != nil || toErr != nil {
		return nil, nil, errors.New("invalid cursor - pass nextCursor exactly as a result returned it")
	}
	var seen []string
	if len(parts) > 2 && parts[2] != "" {
		seen = strings.Split(parts[2], ",")
	}
	return &logs_core.TimeRangeDTO{From: &from, To: &to}, seen, nil
}

// traceListPage is one page of traces, newest first. The Site lists traces by
// start time only, so the next page ends where this one stopped and skips the
// traces this page returned that started at that very instant.
func traceListPage(
	filter listTracesArgs,
	window *logs_core.TimeRangeDTO,
	seen []string,
	listed []map[string]any,
	limit int,
	full bool,
	links uiLinks,
) map[string]any {
	traces := make([]map[string]any, 0, min(len(listed), limit))
	for _, trace := range listed {
		if slices.Contains(seen, asString(trace["traceId"])) {
			continue
		}
		if len(traces) == limit {
			full = true
			break
		}
		if link := links.trace(asString(trace["traceId"]), asString(trace["startTime"])); link != "" {
			trace["uiUrl"] = link
		}
		traces = append(traces, trace)
	}
	kept := fitCount(len(traces), func(n int) any { return map[string]any{"traces": traces[:n]} })
	more := full || kept < len(traces)
	traces = traces[:kept]
	result := map[string]any{"window": windowSummary(window), "traces": traces, "returned": len(traces)}
	if !more || len(traces) == 0 {
		return result
	}
	lastStart := asString(traces[len(traces)-1]["startTime"])
	last, err := time.Parse(time.RFC3339Nano, lastStart)
	if err != nil {
		return result
	}
	var atLast []string
	for _, trace := range traces {
		if asString(trace["startTime"]) == lastStart {
			atLast = append(atLast, asString(trace["traceId"]))
		}
	}
	if last.Equal(*window.To) {
		atLast = append(atLast, seen...)
	}
	next := strings.Join([]string{window.From.UTC().Format(time.RFC3339Nano), last.UTC().Format(time.RFC3339Nano),
		strings.Join(atLast, ",")}, cursorPartSep)
	result["nextCursor"] = encodeCursor("list_traces", filter, pageCursor{Next: next})
	result["note"] = "More traces match: call again with cursor=nextCursor and the same filters for older ones."
	return result
}

// traceSpansPage is one page of a trace's spans after the service, errorsOnly
// and spanId filters, with a summary of the whole trace.
func traceSpansPage(
	args getTraceArgs,
	traceID string,
	searched map[string]string,
	spans []map[string]any,
	links uiLinks,
) (map[string]any, error) {
	services := map[string]map[string]int{}
	errorSpans := 0
	for _, span := range spans {
		name := asString(span["serviceName"])
		if services[name] == nil {
			services[name] = map[string]int{"spans": 0, "errors": 0}
		}
		services[name]["spans"]++
		if isErrorSpan(span) {
			services[name]["errors"]++
			errorSpans++
		}
	}

	selected := spans
	if spanID := strings.TrimSpace(args.SpanID); spanID != "" {
		selected = subtree(spans, spanID)
		if len(selected) == 0 {
			return nil, fmt.Errorf("no span %q in this trace", spanID)
		}
	}
	service := strings.TrimSpace(args.Service)
	if service != "" || args.ErrorsOnly {
		filtered := make([]map[string]any, 0, len(selected))
		for _, span := range selected {
			if (service == "" || strings.EqualFold(asString(span["serviceName"]), service)) &&
				(!args.ErrorsOnly || isErrorSpan(span)) {
				filtered = append(filtered, span)
			}
		}
		selected = filtered
	}
	full := strings.EqualFold(strings.TrimSpace(args.Detail), traceDetail)
	if !full && args.Detail != "" && !strings.EqualFold(args.Detail, "summary") {
		return nil, errors.New("detail must be summary or full")
	}
	shown := make([]map[string]any, 0, len(selected))
	for _, span := range selected {
		shown = append(shown, spanView(span, full))
	}

	filter := args
	filter.Limit, filter.Cursor = 0, ""
	page, offset, err := pageOf("get_trace", filter, strings.TrimSpace(args.Cursor), shown,
		clampLimit(args.Limit, defaultSpans, maxSpans))
	if err != nil {
		return nil, err
	}
	extra := map[string]any{
		"traceId": traceID, "window": searched, "spanCount": len(spans), "errorSpans": errorSpans,
		"services": services,
	}
	if first := asString(spans[0]["startTime"]); first != "" {
		if link := links.trace(traceID, first); link != "" {
			extra["uiUrl"] = link
		}
	}
	return pageResult("get_trace", filter, "spans", page, offset, len(shown), extra), nil
}

// serviceMapPage keeps the nodes the service filter selects (all without it)
// and pages the calls between them, busiest first.
func serviceMapPage(
	args serviceMapArgs,
	nodes, edges []map[string]any,
	windowSeconds float64,
) (map[string]any, error) {
	service := strings.TrimSpace(args.Service)
	if service != "" {
		keep := map[string]bool{service: true}
		touching := make([]map[string]any, 0, len(edges))
		for _, edge := range edges {
			src, dst := asString(edge["src"]), asString(edge["dst"])
			if src == service || dst == service {
				keep[src], keep[dst] = true, true
				touching = append(touching, edge)
			}
		}
		edges = touching
		neighbours := make([]map[string]any, 0, len(keep))
		for _, node := range nodes {
			if keep[asString(node["name"])] {
				neighbours = append(neighbours, node)
			}
		}
		if len(neighbours) == 0 {
			return nil, fmt.Errorf("no service %q on the map in this window - see list_services", service)
		}
		nodes = neighbours
	}
	slices.SortStableFunc(edges, func(a, b map[string]any) int {
		return cmp.Compare(numberOf(b["callCount"]), numberOf(a["callCount"]))
	})
	if edges == nil {
		edges = []map[string]any{}
	}
	filter := args
	filter.Limit, filter.Cursor = 0, ""
	page, offset, err := pageOf("service_map", filter, strings.TrimSpace(args.Cursor), edges,
		clampLimit(args.Limit, defaultEdges, maxEdges))
	if err != nil {
		return nil, err
	}
	return pageResult("service_map", filter, "edges", page, offset, len(edges), map[string]any{
		"nodes": nodes, "windowSeconds": windowSeconds,
	}), nil
}

// subtree is the span and every span below it, in the trace's order.
func subtree(spans []map[string]any, root string) []map[string]any {
	children := map[string][]string{}
	for _, span := range spans {
		parent := asString(span["parentSpanId"])
		children[parent] = append(children[parent], asString(span["spanId"]))
	}
	wanted := map[string]bool{}
	queue := []string{root}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if wanted[id] {
			continue
		}
		wanted[id] = true
		queue = append(queue, children[id]...)
	}
	out := make([]map[string]any, 0, len(wanted))
	for _, span := range spans {
		if wanted[asString(span["spanId"])] {
			out = append(out, span)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func spanView(span map[string]any, full bool) map[string]any {
	view := make(map[string]any, len(spanSummaryKeys)+3)
	for _, key := range spanSummaryKeys {
		if value, ok := span[key]; ok && value != nil && value != "" {
			view[key] = value
		}
	}
	if full {
		for _, key := range []string{"attributes", "resourceAttributes", "events"} {
			if value, ok := span[key]; ok && value != nil {
				view[key] = value
			}
		}
	}
	return view
}

func isErrorSpan(span map[string]any) bool {
	return strings.EqualFold(asString(span["statusCode"]), string(spans_core.StatusCodeError))
}

// numberOf reads a decoded JSON number (absent or null is 0).
func numberOf(value any) float64 {
	number, _ := value.(float64)
	return number
}
