package mcp_server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"
)

// Slow insight tools run as query jobs of a document kind: the Site runs the
// same call as the tool's REST route under the job's deadline and keeps its
// JSON answer. The tool waits up to 20 s like search_logs, else returns a
// queryId; get_query_result renders the answer as the tool would have.

// jobNote ends the description of a tool that runs as a query job.
const jobNote = " Still running after 20 s: returns status running with a queryId - call get_query_result " +
	"with it after retryAfterSeconds instead of calling this again."

// insightCall is one slow tool call as a query job.
type insightCall struct {
	tool, kind    string
	site, project string
	// request is the job's request; for a POST route also its body.
	request any
	// args are the tool's arguments: they name the call for de-duplication
	// and are kept for rendering the result later.
	args     any
	window   windowArgs
	read     *logs_core.TimeRangeDTO
	baseline *logs_core.TimeRangeDTO
	// The tool's REST route, called directly when the Site runs no such job.
	method, path string
	query        url.Values
}

// renderer turns a document job's result into the tool's own result.
type renderer func(handle queryHandle, result json.RawMessage) (any, error)

// insightRenderers are the job-backed tools' renderers, by tool.
var insightRenderers = map[string]renderer{
	"log_patterns":         renderLogPatterns,
	"log_pattern_trends":   renderPatternTrends,
	"explain_logs":         renderExplainLogs,
	"log_volume":           renderLogVolume,
	"log_health_map":       renderHealthMap,
	"trace_summary":        renderTraceSummary,
	"service_errors":       renderServiceErrors,
	"service_map":          renderServiceMap,
	"query_metrics":        renderQueryMetrics,
	"web_analytics_report": renderWebAnalytics,
}

// runInsight runs call as a query job and answers like the tool: its result,
// or a queryId while it runs.
func (t *toolSet) runInsight(ctx context.Context, user *users_models.User, call insightCall) (any, error) {
	render := insightRenderers[call.tool]
	args, err := json.Marshal(call.args)
	if err != nil {
		return nil, err
	}
	handle := queryHandle{
		Site: call.site, Project: call.project, Kind: call.kind, Tool: call.tool, Args: args,
		Window: windowList(call.read), Baseline: windowList(call.baseline),
	}
	request, err := json.Marshal(call.request)
	if err != nil {
		return nil, err
	}
	dedupKey, reuse := dedupFor(call.tool, call.args, call.window)
	job, err := t.startJob(ctx, user, call.site, call.project, logs_queryjobs.StartJobRequestDTO{
		Kind: call.kind, Request: request, DedupKey: dedupKey, ReuseSeconds: reuse,
	})
	if noSuchJob(err) || (err == nil && job.Kind != call.kind) {
		return t.callInsightRoute(ctx, user, call, handle, render)
	}
	if err != nil {
		return nil, err
	}
	handle.Job = job.ID
	queryID, handle := issueQueryID(ctx, user.ID, handle, job.ExpiresAt)
	return documentAnswer(handle, queryID, job)
}

// callInsightRoute is the tool's call before jobs, for a Site without them.
func (t *toolSet) callInsightRoute(
	ctx context.Context, user *users_models.User, call insightCall, handle queryHandle, render renderer,
) (any, error) {
	var body any
	if call.method != http.MethodGet {
		body = call.request
	}
	var raw json.RawMessage
	if err := t.exec.siteCall(ctx, user, call.site, call.method, call.path, call.query, body, &raw); err != nil {
		return nil, err
	}
	return render(handle, raw)
}

// documentAnswer is a document job as its tool's result.
func documentAnswer(handle queryHandle, queryID string, job *logs_queryjobs.JobDTO) (any, error) {
	switch job.Status {
	case logs_queryjobs.StatusFailed:
		return nil, &apiError{status: job.ErrorStatus, message: job.Error}
	case logs_queryjobs.StatusCancelled:
		return nil, errors.New("this query was cancelled; start it again if you still need it")
	case logs_queryjobs.StatusDone:
		render := insightRenderers[handle.Tool]
		if render == nil {
			return nil, errQueryIDInvalid
		}
		return render(handle, job.Result)
	default:
		return runningAnswer(queryID, job), nil
	}
}

func isDocumentKind(kind string) bool {
	return kind != logs_queryjobs.KindSearch && kind != logs_queryjobs.KindSQL
}

// noSuchJob: the Site has no query jobs, or none of this kind (an older Site).
func noSuchJob(err error) bool {
	var api *apiError
	if !errors.As(err, &api) {
		return false
	}
	return api.status == http.StatusNotFound ||
		(api.status == http.StatusBadRequest && strings.Contains(api.message, "kind"))
}

// argsOf decodes a handle's tool arguments.
func argsOf[T any](handle queryHandle) T {
	var args T
	_ = json.Unmarshal(handle.Args, &args)
	return args
}

// decodeResult decodes a document job's result for its renderer.
func decodeResult[T any](result json.RawMessage) (T, error) {
	var response T
	if err := json.Unmarshal(result, &response); err != nil {
		return response, errors.New("failed to decode the query's result")
	}
	return response, nil
}

// windowOf is a handle's window as tools report it.
func windowOf(window []string) map[string]string {
	if len(window) != 2 {
		return nil
	}
	return map[string]string{"from": window[0], "to": window[1]}
}

// windowList keeps a window as windowSummary reports it.
func windowList(window *logs_core.TimeRangeDTO) []string {
	if window == nil || window.From == nil || window.To == nil {
		return nil
	}
	return []string{window.From.Format(time.RFC3339), window.To.Format(time.RFC3339)}
}
