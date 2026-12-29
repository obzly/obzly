package mcp_server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Long-running queries (docs/MCP_ASYNC_QUERIES.md): search_logs,
// query_logs_sql and the slow insight tools (tools_insight_jobs.go) run as
// query jobs on the Site and wait up to jobWait for them. A slower one
// returns a queryId (query_ids.go); get_query_result waits for it and pages
// through its rows or renders its result, query_result_sql runs SQL over
// rows, and cancel_query stops it.

const (
	jobWaitSeconds = 20
	// progressWaitSeconds: a client that asked for progress sees that the call
	// is alive, so it waits longer - still under the common 60 s client limit.
	progressWaitSeconds = 45
	// maxJobRows is the most rows a job keeps for paging and query_result_sql.
	maxJobRows = logs_queryjobs.MaxRows
	// sqlJobRows is how many rows a query_logs_sql job keeps.
	sqlJobRows = 10_000
	// jobCursorPrefix marks a long-form cursor into a stored result (pageCursor.Next).
	jobCursorPrefix = "job:"
	// A start may return a finished identical job: one over a fixed window
	// while its result is kept, one over a window ending now only briefly.
	reuseAbsoluteSeconds = 24 * 3600
	reuseRelativeSeconds = 60
)

// queryHandle is what a queryId holds: where the job lives and what it is.
type queryHandle struct {
	Site    string   `json:"s,omitempty"`
	Project string   `json:"p"`
	Job     string   `json:"j"`
	Kind    string   `json:"k"`
	Fields  []string `json:"f,omitempty"`
	Window  []string `json:"w,omitempty"`
	Order   string   `json:"o,omitempty"`
	// Filter: search_logs' fingerprint of the search, which a cursor's call must repeat.
	Filter string `json:"x,omitempty"`
	// Tool and Args render a document job's result like the tool does.
	Tool string          `json:"t,omitempty"`
	Args json.RawMessage `json:"a,omitempty"`
	// Baseline is explain_logs' baseline window.
	Baseline []string `json:"b,omitempty"`
	// Format: a search's log layout on every page ("" is json).
	Format string `json:"fm,omitempty"`
}

type queryIDArgs struct {
	// The queryId names its site; site is accepted like every tool's.
	siteArg
	QueryID string `json:"queryId" jsonschema:"The queryId a tool returned with status running (or search_logs/query_logs_sql with their rows)"`
}

type getQueryResultArgs struct {
	queryIDArgs
	Limit  int    `json:"limit,omitempty"  jsonschema:"Rows per page once the query is done (default 50, max 200)"`
	Cursor string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page of this query's rows"`
}

type queryResultSQLArgs struct {
	queryIDArgs
	SQL string `json:"sql" jsonschema:"One DuckDB SELECT (WITH ... SELECT is fine) over table result - the finished query's rows. A search's rows have columns timestamp, level, message, fields (JSON), trace_id, span_id, client_ip, id; a SQL query's rows have its own columns. Up to 200 rows are returned; add ORDER BY and LIMIT."`
}

// jobIDPattern is the Site's job id (logs_queryjobs).
var jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var (
	errQueryIDInvalid = &callError{kind: kindQueryID,
		message: "invalid queryId - pass it exactly as the tool returned it"}
	errQueryCancelled = &callError{kind: kindQueryID,
		message: "this query was cancelled; start it again if you still need it"}
)

func init() {
	allowSiteCalls(http.MethodPost, "/logs/query/jobs/{project}", "/logs/query/jobs/{project}/{job}/sql")
	allowSiteCalls(http.MethodGet, "/logs/query/jobs/{project}/{job}")
	allowSiteCalls(http.MethodDelete, "/logs/query/jobs/{project}/{job}")
}

func (t *toolSet) registerJobs(server *mcp.Server, add func(name, description string) *mcp.Tool) {
	mcp.AddTool(server, add("get_query_result",
		"Status or result of a long-running query, by the queryId a tool returned with status running. Waits up "+
			"to 20-45 s for the query to finish. While it runs: status, progress and retryAfterSeconds - call again "+
			"then, don't start the same query again. Once done: a search_logs or query_logs_sql query's page of rows "+
			"and nextCursor for the next page (pass it as cursor with the same queryId); any other tool's result as "+
			"that tool returns it. Results are kept for 30 minutes."+untrustedNote),
		wrap("get_query_result", untrusted(t.getQueryResult)))
	mcp.AddTool(server, add("query_result_sql",
		"Run one read-only DuckDB SELECT over a finished query's rows (table result), without reading the logs "+
			"again: counts, group-bys, top-N over up to 100,000 kept rows. Use it to ask several questions of one "+
			"large search."+untrustedNote),
		wrap("query_result_sql", untrusted(t.queryResultSQL)))
	// Not read-only: it deletes the query's kept rows (never observability data).
	mcp.AddTool(server, describeTool("cancel_query",
		"Stop your own running query (by queryId) and delete its kept rows. Use it when you no longer need a "+
			"query you started.",
		&mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true, OpenWorldHint: new(false)}),
		wrap("cancel_query", t.cancelQuery))
}

func (t *toolSet) getQueryResult(ctx context.Context, user *users_models.User, args getQueryResultArgs) (any, error) {
	handle, err := handleFor(ctx, user, args.queryIDArgs)
	if err != nil {
		return nil, err
	}
	queryID := strings.TrimSpace(args.QueryID)
	if isDocumentKind(handle.Kind) {
		job, err := t.pollJob(ctx, user, handle, jobWaitSeconds, 0, 0)
		if err != nil {
			return nil, err
		}
		return documentAnswer(handle, queryID, job)
	}
	offset := 0
	if cursor := strings.TrimSpace(args.Cursor); cursor != "" {
		if cursorQuery, next, ok := decodeJobCursor(cursor); ok {
			if cursorQuery != queryID {
				return nil, errCursorMismatch
			}
			offset = next
		} else {
			decoded, err := decodeCursor("get_query_result", queryIDArgs{QueryID: args.QueryID}, cursor)
			if err != nil {
				return nil, err
			}
			offset = decoded.Offset
		}
	}
	job, err := t.pollJob(ctx, user, handle, jobWaitSeconds, offset, clampRows(args.Limit, defaultRows))
	if err != nil {
		return nil, err
	}
	return t.jobAnswer(handle, queryID, job, resultCursor(queryID))
}

func (t *toolSet) queryResultSQL(ctx context.Context, user *users_models.User, args queryResultSQLArgs) (any, error) {
	handle, err := handleFor(ctx, user, args.queryIDArgs)
	if err != nil {
		return nil, err
	}
	var response logs_core.SQLQueryResponseDTO
	if err := t.exec.siteCall(ctx, user, handle.Site, http.MethodPost,
		"/logs/query/jobs/"+handle.Project+"/"+handle.Job+"/sql", nil,
		logs_queryjobs.ResultSQLRequestDTO{SQL: args.SQL}, &response); err != nil {
		return nil, notDoneHint(err)
	}
	if len(response.Rows) > maxRows {
		response.Rows = response.Rows[:maxRows]
		response.Truncated = true
	}
	return map[string]any{
		"queryId": args.QueryID, "columns": response.Columns, "rows": response.Rows,
		"rowCount": response.RowCount, "truncated": response.Truncated,
	}, nil
}

func (t *toolSet) cancelQuery(ctx context.Context, user *users_models.User, args queryIDArgs) (any, error) {
	handle, err := handleFor(ctx, user, args)
	if err != nil {
		return nil, err
	}
	if err := t.exec.siteCall(ctx, user, handle.Site, http.MethodDelete,
		"/logs/query/jobs/"+handle.Project+"/"+handle.Job, nil, nil, nil); err != nil {
		return nil, err
	}
	return map[string]any{"queryId": args.QueryID, "status": logs_queryjobs.StatusCancelled}, nil
}

// startJob starts a query job and waits for it (see awaitJob), with
// the first limit rows (or its result) when it finished. An identical query
// already running is returned instead of a second one (request.DedupKey).
func (t *toolSet) startJob(
	ctx context.Context,
	user *users_models.User,
	site, projectID string,
	request logs_queryjobs.StartJobRequestDTO,
) (*logs_queryjobs.JobDTO, error) {
	started := time.Now()
	request.WaitSeconds = firstWait(ctx, jobWaitSeconds)
	var job logs_queryjobs.JobDTO
	if err := t.exec.siteCall(ctx, user, site, http.MethodPost, "/logs/query/jobs/"+projectID, nil,
		request, &job); err != nil {
		return nil, err
	}
	noteJob(ctx, &job)
	return t.awaitJob(ctx, user, site, projectID, &job, started, request.WaitSeconds, 0, request.Limit)
}

func (t *toolSet) pollJob(
	ctx context.Context,
	user *users_models.User,
	handle queryHandle,
	waitSeconds, offset, limit int,
) (*logs_queryjobs.JobDTO, error) {
	started := time.Now()
	first := firstWait(ctx, waitSeconds)
	job, err := t.getJob(ctx, user, handle.Site, handle.Project, handle.Job, first, offset, limit)
	if err != nil || waitSeconds <= first {
		return job, err
	}
	return t.awaitJob(ctx, user, handle.Site, handle.Project, job, started, first, offset, limit)
}

func (t *toolSet) getJob(
	ctx context.Context,
	user *users_models.User,
	site, projectID, jobID string,
	waitSeconds, offset, limit int,
) (*logs_queryjobs.JobDTO, error) {
	query := url.Values{
		"waitSeconds": {strconv.Itoa(waitSeconds)}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)},
	}
	var job logs_queryjobs.JobDTO
	if err := t.exec.siteCall(ctx, user, site, http.MethodGet,
		"/logs/query/jobs/"+projectID+"/"+jobID, query, nil, &job); err != nil {
		return nil, err
	}
	noteJob(ctx, &job)
	return &job, nil
}

// awaitJob goes on waiting for a job, up to progressWaitSeconds since started,
// when the caller wants progress: in short polls, each after a notification.
// When a poll fails on the Site's side the job may well go on, so its last known
// state is the answer: an error would lose the queryId.
func (t *toolSet) awaitJob(
	ctx context.Context,
	user *users_models.User,
	site, projectID string,
	job *logs_queryjobs.JobDTO,
	started time.Time,
	waited, offset, limit int,
) (*logs_queryjobs.JobDTO, error) {
	for progressOf(ctx) != nil && !jobFinished(job) {
		// Whichever is more: a start may have waited for a free query place.
		waited = max(waited, int(time.Since(started).Seconds()))
		if waited >= progressWaitSeconds {
			break
		}
		reportJobProgress(ctx, job, started)
		step := min(progressStepSeconds, progressWaitSeconds-waited)
		next, err := t.getJob(ctx, user, site, projectID, job.ID, step, offset, limit)
		if siteFailed(err) {
			break
		}
		if err != nil {
			return nil, err
		}
		job, waited = next, waited+step
	}
	return job, nil
}

// siteFailed: the Site couldn't be reached or failed (5xx), which says nothing
// about the job; asking again tells.
func siteFailed(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.status >= http.StatusInternalServerError
}

// newestMissingNote: partial without searchedThrough (logs_core.LogQueryResponseDTO).
const newestMissingNote = "partial: some logs of the last minutes couldn't be read in time and may be missing - " +
	"search again in a moment."

// jobAnswer is a job as a tool result: progress while it runs, its error when
// it failed, or a page of rows (nextCursor from cursorFor) once it is done.
func (t *toolSet) jobAnswer(
	handle queryHandle,
	queryID string,
	job *logs_queryjobs.JobDTO,
	cursorFor func(next int) string,
) (map[string]any, error) {
	switch job.Status {
	case logs_queryjobs.StatusFailed:
		return nil, jobError(job)
	case logs_queryjobs.StatusCancelled:
		return nil, errQueryCancelled
	case logs_queryjobs.StatusDone:
	default:
		return runningAnswer(queryID, job), nil
	}

	result := map[string]any{"queryId": queryID, "status": job.Status, "rowsKept": job.Rows}
	if len(handle.Window) == 2 {
		result["window"] = map[string]string{"from": handle.Window[0], "to": handle.Window[1]}
	}
	var notes []string
	page := job.Page
	if page == nil {
		page = &logs_queryjobs.PageDTO{}
	}
	if handle.Kind == logs_queryjobs.KindSearch {
		logs, truncated := searchRows(page, handle.Fields)
		kept := fitCount(len(logs), func(n int) any { return logPage(logs[:n], handle.Format) })
		logs = logs[:kept]
		maps.Copy(result, logPage(logs, handle.Format))
		result["returned"] = len(logs)
		if next := page.Offset + kept; next < job.Rows {
			result["nextCursor"] = cursorFor(next)
			notes = append(notes, "More kept rows: call again with cursor=nextCursor, or ask questions of all "+
				fmt.Sprint(job.Rows)+" with query_result_sql.")
		}
		if truncated > 0 {
			notes = append(notes, fmt.Sprintf("%d long messages were cut to %d bytes.", truncated, maxMessageChars))
		}
	} else {
		rows := page.Rows
		kept := fitCount(len(rows), func(n int) any { return map[string]any{"rows": rows[:n]} })
		result["columns"], result["rows"], result["returned"] = page.Columns, rows[:kept], kept
		if next := page.Offset + kept; next < job.Rows {
			result["nextCursor"] = cursorFor(next)
			more := "More rows: call get_query_result with this queryId and cursor=nextCursor"
			if !job.Truncated {
				more += ", or aggregate them with query_result_sql"
			}
			notes = append(notes, more+".")
		}
	}
	if job.Truncated {
		result["moreMatches"] = true
		if job.ContinueCursor != "" {
			result["continueCursor"] = job.ContinueCursor
			notes = append(notes, fmt.Sprintf("More logs match than the %d kept: to read on, call search_logs "+
				"with cursor=continueCursor and the same query, order and window.", job.Rows))
		} else if handle.Kind == logs_queryjobs.KindSearch {
			notes = append(notes, "The query reached its time limit; logs older than searchedThrough were not "+
				"read - narrow the window to search them.")
		} else {
			notes = append(notes, fmt.Sprintf("The query returned more rows than the %d kept, and "+
				"query_result_sql sees only the kept rows: for totals, run a new query_logs_sql with the "+
				"aggregate in its SQL.", job.Rows))
		}
	}
	if job.SearchedThrough != nil && job.Truncated && job.ContinueCursor == "" {
		result["partial"] = true
		result["searchedThrough"] = job.SearchedThrough.UTC().Format(time.RFC3339Nano)
	}
	if job.Partial {
		result["partial"] = true
		notes = append(notes, newestMissingNote)
	}
	if len(notes) > 0 {
		result["note"] = strings.Join(notes, " ")
	}
	return result, nil
}

// jobError is a failed job's error. One the Site gives no reason for names the
// job, which the Site's own log has the reason under.
func jobError(job *logs_queryjobs.JobDTO) error {
	message := job.Error
	if job.ErrorStatus == http.StatusInternalServerError || job.ErrorStatus == http.StatusServiceUnavailable {
		message += " (reference: job " + job.ID + ")"
	}
	return &apiError{status: job.ErrorStatus, message: message}
}

func runningAnswer(queryID string, job *logs_queryjobs.JobDTO) map[string]any {
	progress := map[string]any{"phase": job.Phase, "rows": job.Rows}
	if job.SearchedThrough != nil {
		progress["searchedThrough"] = job.SearchedThrough.UTC().Format(time.RFC3339Nano)
	}
	retry := job.RetryAfterSeconds
	if retry <= 0 {
		retry = 5
	}
	return map[string]any{
		"queryId": queryID, "status": job.Status, "progress": progress, "retryAfterSeconds": retry,
		"note": fmt.Sprintf("Still running. Call get_query_result with this queryId in about %d s; don't start "+
			"the same query again. cancel_query stops it.", retry),
	}
}

// searchRows turns a stored search page back into search_logs' log entries.
func searchRows(page *logs_queryjobs.PageDTO, fields []string) ([]map[string]any, int) {
	index := map[string]int{}
	for i, name := range page.Columns {
		index[name] = i
	}
	value := func(row []any, name string) any {
		if i, ok := index[name]; ok && i < len(row) {
			return row[i]
		}
		return nil
	}
	text := func(row []any, name string) string {
		s, _ := value(row, name).(string)
		return s
	}
	truncated := 0
	logs := make([]map[string]any, 0, len(page.Rows))
	for _, row := range page.Rows {
		item := logs_core.LogItemDTO{ID: text(row, "id"), Level: text(row, "level"), Message: text(row, "message"),
			TraceID: text(row, "trace_id"), SpanID: text(row, "span_id"), ClientIP: text(row, "client_ip")}
		if stamp, err := time.Parse(time.RFC3339Nano, text(row, "timestamp")); err == nil {
			item.Timestamp = stamp
		}
		item.Fields = jsonObject(value(row, "fields"))
		logs = append(logs, logEntry(item, fields, &truncated))
	}
	return logs, truncated
}

// jsonObject reads a JSON column's value, which comes back as text or as a
// decoded object.
func jsonObject(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return typed
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(typed), &decoded) == nil {
			return decoded
		}
	}
	return nil
}

func encodeQueryID(handle queryHandle) string {
	encoded, _ := json.Marshal(handle)
	return "q_" + base64.RawURLEncoding.EncodeToString(encoded)
}

// handleFor reads args' queryId; the site named in it wins over args.Site.
func handleFor(ctx context.Context, user *users_models.User, args queryIDArgs) (queryHandle, error) {
	handle, err := resolveQueryID(ctx, user.ID, args.QueryID)
	if err == nil && handle.Site == "" {
		handle.Site = args.Site
	}
	return handle, err
}

// decodeQueryID reads a long-form queryId.
func decodeQueryID(queryID string) (queryHandle, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(queryID), "q_")
	if !ok {
		return queryHandle{}, errQueryIDInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	var handle queryHandle
	if err != nil || json.Unmarshal(decoded, &handle) != nil || !validHandle(handle) {
		return queryHandle{}, errQueryIDInvalid
	}
	return handle, nil
}

// validHandle: a handle's fields go into a REST path, so each must be what
// the Site issued: a project UUID, a job id, a site id.
func validHandle(handle queryHandle) bool {
	if !jobIDPattern.MatchString(handle.Job) || (handle.Site != "" && !config.SiteIDPattern.MatchString(handle.Site)) {
		return false
	}
	project, err := uuid.Parse(handle.Project)
	return err == nil && project.String() == handle.Project
}

// resultCursor makes get_query_result's cursors for queryID's kept rows.
func resultCursor(queryID string) func(int) string {
	return func(next int) string {
		if shortQueryIDPattern.MatchString(queryID) {
			return encodeJobCursor(queryID, next)
		}
		return encodeCursor("get_query_result", queryIDArgs{QueryID: queryID}, pageCursor{Offset: next})
	}
}

// dedupFor names a tool call for de-duplication on the Site (its arguments)
// and how long a finished identical job may answer it.
func dedupFor(tool string, args any, window windowArgs) (string, int) {
	encoded, _ := json.Marshal(args)
	sum := sha256.Sum256(encoded)
	reuse := reuseRelativeSeconds
	if strings.TrimSpace(window.From) != "" && strings.TrimSpace(window.To) != "" {
		if to, err := parseTimeArg("to", window.To, true); err == nil && time.Since(to) > time.Minute {
			reuse = reuseAbsoluteSeconds
		}
	}
	return tool + ":" + hex.EncodeToString(sum[:]), reuse
}

// firstWait is how long the first request for a job waits: all of it, or one
// step when the caller wants progress between steps.
func firstWait(ctx context.Context, waitSeconds int) int {
	if progressOf(ctx) != nil {
		return min(waitSeconds, progressStepSeconds)
	}
	return waitSeconds
}

func jobFinished(job *logs_queryjobs.JobDTO) bool {
	switch job.Status {
	case logs_queryjobs.StatusDone, logs_queryjobs.StatusFailed, logs_queryjobs.StatusCancelled:
		return true
	}
	return false
}

// notDoneHint says what to do when SQL is asked of a query still running.
func notDoneHint(err error) error {
	var api *apiError
	if errors.As(err, &api) && api.status == http.StatusConflict {
		return &callError{kind: kindQueryID,
			message: "this query hasn't finished - call get_query_result until status is done, then try again"}
	}
	return err
}
