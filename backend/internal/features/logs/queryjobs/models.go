package logs_queryjobs

import (
	"encoding/json"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
)

// Query jobs run a log search or a SQL query past one request's time limits
// and keep the rows for a while (docs/MCP_ASYNC_QUERIES.md).

const (
	KindSearch = "search"
	KindSQL    = "sql"
	// Document kinds run one insight (kinds.go); their result is its JSON answer.
	KindPatterns      = "patterns"
	KindPatternTrends = "pattern_trends"
	KindExplain       = "explain"
	KindVolume        = "volume"
	KindHealthMap     = "health_map"
	KindTraceSummary  = "trace_summary"
	KindServiceErrors = "service_errors"
	KindServiceMap    = "service_map"
	KindPromQL        = "promql"
	KindWebAnalytics  = "web_analytics"

	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusDone      = "done"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"

	PhaseWaiting   = "waiting"
	PhaseSearching = "searching"
	PhaseLoading   = "loading"
	PhaseRunning   = "running"
	PhaseSaving    = "saving"

	// MaxRows caps a job's stored rows.
	MaxRows = 100_000
	// MaxWait caps how long a start or a poll waits for the job to finish.
	MaxWait = 20 * time.Second
	// MaxPageRows caps one page of a stored result.
	MaxPageRows = 1_000
	// defaultSearchRows is a search job's rows when the request names none.
	defaultSearchRows = 200
	// searchPageRows is how many rows one search step reads.
	searchPageRows = 1_000
	// jobSQLStatementTimeout bounds a SQL job's statement (SQL mode: 60 s).
	jobSQLStatementTimeout = 300 * time.Second
	// resultSQLTimeout bounds a statement over a stored result.
	resultSQLTimeout = 60 * time.Second
	// resultSQLMaxRows caps the rows a statement over a stored result returns.
	resultSQLMaxRows = 10_000
	// staleAfter: a job silent this long is reported failed.
	staleAfter = 30 * time.Second
	// searchMargin: a search stops this long before its job's deadline.
	searchMargin = 15 * time.Second
	// queueWait is how long a job waits for room before it fails as busy.
	queueWait = 2 * time.Minute
	// rowColumn orders a stored result; it is never shown.
	rowColumn = "__obzly_row"
	// maxDocumentBytes caps a document result below the 32 MB the MCP
	// executor reads of one answer.
	maxDocumentBytes = 16 << 20
	// maxDedupKey caps a caller's de-duplication key.
	maxDedupKey = 256
)

// Job is a query job's state, kept in Valkey under its id.
type Job struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	ProjectID uuid.UUID `json:"projectId"`
	UserID    uuid.UUID `json:"userId"`
	Status    string    `json:"status"`
	Phase     string    `json:"phase,omitempty"`
	// SearchedThrough: a search has read everything newer than this.
	SearchedThrough *time.Time `json:"searchedThrough,omitempty"`
	Rows            int        `json:"rows"`
	// Truncated: more rows matched than the job keeps (MaxRows or maxRows).
	Truncated bool `json:"truncated"`
	// Partial: some logs of the last minutes, not in a segment yet, couldn't
	// be read in time and may be missing from a search.
	Partial bool `json:"partial,omitempty"`
	// ContinueCursor is the search cursor after the last kept row, when
	// Truncated: a new search from it continues where this one stopped.
	ContinueCursor string   `json:"continueCursor,omitempty"`
	Columns        []string `json:"columns,omitempty"`
	ColumnTypes    []string `json:"columnTypes,omitempty"`
	Error          string   `json:"error,omitempty"`
	// ErrorStatus is the HTTP status the error would have had on its own (400
	// invalid query, 408 timeout, 422 too large, 429 busy, 500).
	ErrorStatus int        `json:"errorStatus,omitempty"`
	Replica     string     `json:"replica,omitempty"`
	HeartbeatAt time.Time  `json:"heartbeatAt"`
	CreatedAt   time.Time  `json:"createdAt"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	ResultKey   string     `json:"resultKey,omitempty"`
	// ResultBytes is the kept result's size, counted against its user's quota.
	ResultBytes int64 `json:"resultBytes,omitempty"`
	// Dedup is the job's de-duplication hash (dedupHash).
	Dedup string `json:"dedup,omitempty"`
	// AsyncUpload: the result is uploaded after the job is done, so a read on
	// another replica waits for its upload state (jobStore.uploadState). Jobs
	// without it were uploaded before they were done.
	AsyncUpload bool `json:"asyncUpload,omitempty"`
}

// runState is what a job's runner and its heartbeat share.
type runState struct {
	// seen: an answer about the job reached a caller.
	seen bool
	// orphaned: nobody read the job within orphanAfter of its start.
	orphaned bool
}

// heartbeatEvery is how often a queued or running job proves it is alive (a
// variable so tests can shorten it).
var heartbeatEvery = 5 * time.Second

// minOrphanAfter keeps the orphan check clear of a start's own 20 s wait (a
// variable so tests can shorten it).
var minOrphanAfter = 30 * time.Second

// Terminal reports whether the job has stopped for good.
func (j *Job) Terminal() bool {
	return j.Status == StatusDone || j.Status == StatusFailed || j.Status == StatusCancelled
}

// StartJobRequestDTO starts a job: a search (Search), a SQL query (SQL) or
// a document kind (Request, that insight's own request body).
type StartJobRequestDTO struct {
	Kind    string                               `json:"kind"              binding:"required"`
	Search  *logs_core.LogQueryRequestDTO        `json:"search,omitempty"`
	SQL     *logs_core.ExecuteSQLQueryRequestDTO `json:"sql,omitempty"`
	Request json.RawMessage                      `json:"request,omitempty"                    swaggertype:"object"`
	// DedupKey names the request for de-duplication (default: the request
	// itself): a start while the user's job with the same project, kind and
	// key is queued or running returns that job.
	DedupKey string `json:"dedupKey,omitempty"`
	// ReuseSeconds also returns such a job that finished at most this long
	// ago, while its result is kept (0: never).
	ReuseSeconds int `json:"reuseSeconds,omitempty"`
	// MaxRows is how many rows to keep: a search's default is 200, SQL's
	// MaxRows; at most MaxRows.
	MaxRows int `json:"maxRows,omitempty"`
	// WaitSeconds: answer once the job finished or this passed (at most 20).
	WaitSeconds int `json:"waitSeconds,omitempty"`
	// Limit is the first page's rows when the job is done in time (0: none).
	Limit int `json:"limit,omitempty"`
}

// JobDTO is a job as its owner sees it, with a page of rows once it is done.
type JobDTO struct {
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Status          string     `json:"status"`
	Phase           string     `json:"phase,omitempty"`
	SearchedThrough *time.Time `json:"searchedThrough,omitempty"`
	Rows            int        `json:"rows"`
	Truncated       bool       `json:"truncated"`
	Partial         bool       `json:"partial,omitempty"`
	ContinueCursor  string     `json:"continueCursor,omitempty"`
	Error           string     `json:"error,omitempty"`
	ErrorStatus     int        `json:"errorStatus,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
	ExpiresAt       time.Time  `json:"expiresAt"`
	// RetryAfterSeconds: when to ask again, while the job runs.
	RetryAfterSeconds int      `json:"retryAfterSeconds,omitempty"`
	Page              *PageDTO `json:"page,omitempty"`
	// Result is a done document job's result.
	Result json.RawMessage `json:"result,omitempty" swaggertype:"object"`
	// Reused: the start found the same query already running (or kept).
	Reused bool `json:"reused,omitempty"`
}

// TimeRangeJobRequestDTO is a service_map job's request.
type TimeRangeJobRequestDTO struct {
	From *time.Time `json:"from,omitempty"`
	To   *time.Time `json:"to,omitempty"`
}

// WebAnalyticsJobRequestDTO is a web_analytics job's request.
type WebAnalyticsJobRequestDTO struct {
	From    time.Time `json:"from"`
	To      time.Time `json:"to"`
	Sources []string  `json:"sources,omitempty"`
	Host    string    `json:"host,omitempty"`
}

// PageDTO is rows [Offset, Offset+len(Rows)) of a stored result.
type PageDTO struct {
	Columns     []string `json:"columns"`
	ColumnTypes []string `json:"columnTypes,omitempty"`
	Rows        [][]any  `json:"rows"`
	Offset      int      `json:"offset"`
	// NextOffset is where the next page starts; absent after the last row.
	NextOffset *int `json:"nextOffset,omitempty"`
}

// ResultSQLRequestDTO is a SELECT over a stored result, as table "result".
type ResultSQLRequestDTO struct {
	SQL string `json:"sql" binding:"required"`
}

func toDTO(job *Job) *JobDTO {
	return &JobDTO{
		ID: job.ID, Kind: job.Kind, Status: job.Status, Phase: job.Phase,
		SearchedThrough: job.SearchedThrough, Rows: job.Rows, Truncated: job.Truncated, Partial: job.Partial,
		ContinueCursor: job.ContinueCursor, Error: job.Error, ErrorStatus: job.ErrorStatus,
		CreatedAt: job.CreatedAt, FinishedAt: job.FinishedAt, ExpiresAt: job.ExpiresAt,
	}
}
