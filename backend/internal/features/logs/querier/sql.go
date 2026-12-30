package logs_querier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	duckdb "github.com/marcboeker/go-duckdb/v2"
)

// maxSQLResultRows caps rows read and returned by ExecuteSQLQuery: a guard
// against a query without its own LIMIT. SQL mode is not for bulk export.
const maxSQLResultRows = 10_000

// MaxSQLResultBytes caps what a user statement's rows may hold in Go memory:
// DuckDB's memory_limit does not cover rows the driver hands over, and a few
// repeat() or string_agg() values per row took 3-10 GB in 10,000 rows.
const MaxSQLResultBytes = 16 << 20

// MaxSQLValueBytes caps one text value of a user statement's rows; longer ones
// are cut and end with sqlValueCutNote.
const MaxSQLValueBytes = 1 << 20

const sqlValueCutNote = "... (cut: value over 1 MB)"

// sqlQueryTimeout bounds one user-submitted (untrusted) SQL statement unless
// the request sets its own (logs_core.InteractiveSQLStatementTimeout).
const sqlQueryTimeout = 15 * time.Second

// sqlTotalTimeout bounds building the table plus the statement, so a slow SQL
// request ends with a timeout (408) before the control plane's 180 s proxy
// timeout turns it into a 502.
const sqlTotalTimeout = 170 * time.Second

// sqlPrepareTimeout bounds materializing the "logs" table, which
// sqlQueryTimeout doesn't cover. Under the control plane's 180 s proxy timeout.
const sqlPrepareTimeout = 120 * time.Second

// ExecuteSQLQuery answers the logs page's SQL mode: on a fresh, single-use
// DuckDB handle (never q.db) "logs" is a view over the project's files for
// the time range, holding only the rows of the project and window and the
// columns the SQL names (a TEMP table copy with QUERY_SQL_STREAMING off, or
// when the view can't be built), and the user's SQL runs against it.
// Security layers:
//  1. segments.ValidateSingleStatementSelect (single SELECT, keyword
//     blocklist), confirmed by DuckDB's parser (segments.ParsesAsSingleSelect),
//     and userSQLColumns' table-function allowlist.
//  2. The SQL may name only "logs" (and its own CTEs), never a file path.
//  3. Timeouts (sqlQueryTimeout or the request's StatementTimeout,
//     sqlPrepareTimeout, sqlTotalTimeout), row cap, scan budget,
//     memory limit and spill cap (segments.ConfigureMemory).
//  4. SET enable_external_access=false (blocks reading files, ATTACH,
//     COPY TO) with allowed_paths holding only the view's own files (this
//     project's segments for the window), then lock_configuration=true so
//     neither they nor the limits can be changed.
func (q *LogQuerier) ExecuteSQLQuery(
	projectID uuid.UUID,
	request *logs_core.ExecuteSQLQueryRequestDTO,
) (*logs_core.SQLQueryResponseDTO, error) {
	return q.ExecuteSQLQueryContext(context.Background(), projectID, request)
}

// ExecuteSQLQueryContext is ExecuteSQLQuery stopping when ctx ends (the
// client left), on top of its own timeouts.
func (q *LogQuerier) ExecuteSQLQueryContext(
	parent context.Context,
	projectID uuid.UUID,
	request *logs_core.ExecuteSQLQueryRequestDTO,
) (*logs_core.SQLQueryResponseDTO, error) {
	startTime := time.Now()
	totalTimeout := sqlTotalTimeout
	if request.TotalTimeout > 0 {
		totalTimeout = request.TotalTimeout
	}
	parent, cancelTotal := context.WithTimeout(parent, totalTimeout)
	defer cancelTotal()

	statement, err := segments.ValidateSingleStatementSelect(request.SQL)
	if err != nil {
		return nil, fmt.Errorf("invalid query: %w", err)
	}
	if err := segments.ParsesAsSingleSelect(q.db, statement, "logs"); err != nil {
		return nil, fmt.Errorf("invalid query: %w", err)
	}
	columns, err := userSQLColumns(q.db, statement)
	if err != nil {
		return nil, fmt.Errorf("invalid query: %w", err)
	}
	// Only now: it binds the statement, which must name no other table function.
	statement = ComparableClock(q.db, statement, bindsWithAllColumns)

	from, to := resolveTimeRange(request.TimeRange)
	// A query job's table may take all of its time.
	prepareTimeout := sqlPrepareTimeout
	if request.TotalTimeout > 0 {
		prepareTimeout = request.TotalTimeout
	}
	prepareCtx, cancelPrepare := context.WithTimeout(parent, prepareTimeout)
	defer cancelPrepare()
	shape := userSQLShape(projectID, request, columns)
	statementTimeout := sqlQueryTimeout
	if request.StatementTimeout > 0 {
		statementTimeout = request.StatementTimeout
	}
	read := resultRead{maxRows: maxSQLResultRows, maxBytes: MaxSQLResultBytes, keepNonFinite: request.KeepNonFinite}
	if request.MaxRows > 0 {
		read.maxRows = request.MaxRows
	}
	if request.MaxBytes > 0 {
		read.maxBytes = request.MaxBytes
	}
	// A grouped count/sum/min/max/avg runs on the queriers, by fragment.
	response, err := q.executeDecomposedSQL(prepareCtx, projectID, request, statement, columns, shape, from, to, read)
	if err == nil {
		response.ExecutedInMs = time.Since(startTime).String()
		return response, nil
	}
	if !errors.Is(err, errNotDecomposable) {
		return nil, outOfMemoryError(err)
	}
	run := userSQLRun{parent: parent, prepareCtx: prepareCtx, projectID: projectID, from: from, to: to,
		scanBudget: request.ScanBudget, statement: statement, timeout: statementTimeout}
	sandbox, rows, cancel, err := q.runUserSQL(run, shape)
	if err != nil {
		return nil, err
	}
	defer sandbox.close()
	defer cancel()
	defer func() { _ = rows.Close() }()

	// Before reading the rows: the driver has no types once they are read.
	var columnTypes []string
	if types, err := rows.ColumnTypes(); err == nil {
		for _, columnType := range types {
			columnTypes = append(columnTypes, columnType.DatabaseTypeName())
		}
	}
	columns, resultRows, truncated, err := scanSQLRows(rows, read)
	if err != nil {
		return nil, UserSQLError(statement, err, true)
	}

	return &logs_core.SQLQueryResponseDTO{
		Columns:      columns,
		ColumnTypes:  columnTypes,
		Rows:         resultRows,
		RowCount:     len(resultRows),
		Truncated:    truncated,
		ExecutedInMs: time.Since(startTime).String(),
	}, nil
}

// userSQLRun is one user statement and the window it reads.
type userSQLRun struct {
	parent, prepareCtx context.Context
	projectID          uuid.UUID
	from, to           time.Time
	scanBudget         int64
	statement          string
	timeout            time.Duration
}

// runUserSQL opens the sandbox and starts the statement; the caller closes
// the rows, cancels and closes the sandbox. A statement that doesn't bind to
// the projected columns is bound against every column: an unknown column
// then lists all of them as candidates, and one the projection missed (read
// without being named) runs again with them all.
func (q *LogQuerier) runUserSQL(run userSQLRun, shape tableShape) (*logsSandbox, *sql.Rows, context.CancelFunc, error) {
	sandbox, err := q.openLogsSandbox(run.prepareCtx, run.projectID, run.from, run.to, shape, run.scanBudget)
	if err != nil {
		return nil, nil, nil, outOfMemoryError(err)
	}
	ctx, cancel := context.WithTimeout(run.parent, run.timeout+sandbox.scanAllowance(run.prepareCtx))
	rows, err := sandbox.db.QueryContext(ctx, run.statement)
	if err == nil {
		return sandbox, rows, cancel, nil
	}
	cancel()
	streamed := sandbox.streamed
	sandbox.close()
	var duckErr *duckdb.Error
	if streamed && errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeOutOfMemory {
		// A view can't spill the scan's read buffers; a table can.
		shape.streamed = false
		return q.runUserSQL(run, shape)
	}
	if shape.projected && errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeBinder {
		if bindErr := bindsWithAllColumns(run.statement); bindErr != nil {
			return nil, nil, nil, UserSQLError(run.statement, bindErr, true)
		}
		shape.projected = false
		return q.runUserSQL(run, shape)
	}
	return nil, nil, nil, UserSQLError(run.statement, err, true)
}

// bindsWithAllColumns binds (never runs) statement against an empty "logs"
// holding every column, on a locked handle of its own.
func bindsWithAllColumns(statement string) error {
	db, err := emptyLogsHandle()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	prepared, err := db.Prepare(statement)
	if err != nil {
		return err
	}
	return prepared.Close()
}

// resultColumnsWithAllColumns is the names of statement's columns, run over
// an empty "logs" holding every column on a locked handle of its own.
func resultColumnsWithAllColumns(statement string) ([]string, error) {
	db, err := emptyLogsHandle()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, statement)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return rows.Columns()
}

// emptyLogsHandle is a locked DuckDB handle whose "logs" is empty and holds
// every column.
func emptyLogsHandle() (*sql.DB, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := segments.RegisterNormalizationFunctions(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := segments.SetHandleLimits(db, "64MB", 1); err != nil {
		_ = db.Close()
		return nil, err
	}
	var columns []string
	for _, column := range rawColumnTypes {
		columns = append(columns, column.name+" "+column.sqlType)
	}
	for _, setup := range append([]string{"CREATE TEMP TABLE logs (" + strings.Join(columns, ", ") + ")"},
		segments.SandboxStatements...) {
		if _, err := db.Exec(setup); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return db, nil
}

// ExecuteScopedSQL runs trusted, server-built statements (never user SQL)
// against one "logs" table, so several aggregates share one segment scan.
// MessagePrefix narrows what gets materialized to the events they read.
func (q *LogQuerier) ExecuteScopedSQL(
	projectID uuid.UUID,
	request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	from := clampToRepresentableRange(request.From)
	to := clampToRepresentableRange(request.To)
	parent := request.Context
	if parent == nil {
		parent = context.Background()
	}
	if !request.Deadline.IsZero() {
		var cancelDeadline context.CancelFunc
		parent, cancelDeadline = context.WithDeadline(parent, request.Deadline)
		defer cancelDeadline()
	}
	prepareCtx, cancelPrepare := context.WithTimeout(parent, sqlPrepareTimeout)
	defer cancelPrepare()
	shape := tableShape{messagePrefix: request.MessagePrefix, table: request.Table, tableArgs: request.TableArgs,
		tableFilter: request.TableFilter, rawColumns: request.RawColumns, rawFilter: request.RawFilter,
		memoryLimit: request.MemoryLimit, threads: request.Threads}
	if err := shape.validate(); err != nil {
		return nil, err
	}
	sandbox, err := q.openLogsSandbox(prepareCtx, projectID, from, to, shape, request.ScanBudget)
	if err != nil {
		return nil, err
	}
	defer sandbox.close()

	timeout := sqlQueryTimeout
	if request.Timeout > 0 {
		timeout = request.Timeout
	}
	maxRows := maxSQLResultRows
	if request.MaxRows > 0 {
		maxRows = request.MaxRows
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	results := make([]*logs_core.SQLQueryResponseDTO, 0, len(request.Statements))
	for _, statement := range request.Statements {
		startTime := time.Now()
		rows, err := sandbox.db.QueryContext(ctx, statement.SQL, statement.Args...)
		if err != nil {
			return nil, fmt.Errorf("query execution failed: %w", err)
		}
		// Server-built statements: no byte budget (Web analytics reads 200,000 rows).
		columns, resultRows, truncated, err := scanSQLRows(rows, resultRead{maxRows: maxRows})
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		results = append(results, &logs_core.SQLQueryResponseDTO{
			Columns:      columns,
			Rows:         resultRows,
			RowCount:     len(resultRows),
			Truncated:    truncated,
			ExecutedInMs: time.Since(startTime).String(),
		})
	}

	return results, nil
}

// tableShape narrows the materialized "logs" table: rows whose message
// starts with messagePrefix, or table, a trusted SELECT over "raw" (only
// rawColumns, rows rawFilter holds for), then rows tableFilter holds for.
type tableShape struct {
	messagePrefix string
	table         string
	tableArgs     []any
	tableFilter   string
	rawColumns    []string
	rawFilter     string
	rawFilterArgs []any
	// hints, when set, skip segments that can't hold a row rawFilter keeps.
	hints *segments.PruningHints
	// memoryLimit (bytes) and threads replace the querier's caps when set.
	memoryLimit int64
	threads     int
	// userColumns, when projected, are the only columns user SQL reads
	// (userSQLColumns); none still loads timestamp, for count(*).
	userColumns []string
	projected   bool
	// userSQL: a refused window names a start that fits.
	userSQL bool
	// streamed makes "logs" a view over the files (sqlStreaming), when it
	// is the raw scan itself and its arguments can be written as literals.
	streamed bool
}

// scanSource stands for the scan's FROM expression until its files are known.
const scanSource = "{{source}}"

// rawColumn is a column of "raw" (the segment scan) and its type.
type rawColumn struct{ name, sqlType string }

// rawColumnTypes are raw's columns, in order.
var rawColumnTypes = []rawColumn{
	{"timestamp", "TIMESTAMP_NS"},
	{"level", "VARCHAR"},
	{"message", "VARCHAR"},
	{"client_ip", "VARCHAR"},
	{"trace_id", "VARCHAR"},
	{"span_id", "VARCHAR"},
	{"fields", "VARCHAR"},
}

func (s tableShape) validate() error {
	if s.table == "" && (s.tableFilter != "" || s.rawFilter != "" || len(s.rawColumns) > 0) {
		return errors.New("a table filter, raw columns or raw filter needs a table")
	}
	for _, column := range s.rawColumns {
		if !slices.ContainsFunc(rawColumnTypes, func(c rawColumn) bool { return c.name == column }) {
			return fmt.Errorf("unknown raw column %q", column)
		}
	}
	return nil
}

// columns are the raw columns the scan reads, with their types.
func (s tableShape) columns() []rawColumn {
	wanted := s.rawColumns
	if s.projected {
		wanted = s.userColumns
		if len(wanted) == 0 {
			wanted = []string{"timestamp"}
		}
	}
	if len(wanted) == 0 {
		return rawColumnTypes
	}
	var columns []rawColumn
	for _, column := range rawColumnTypes {
		if slices.Contains(wanted, column.name) {
			columns = append(columns, column)
		}
	}
	return columns
}

// logsSandbox is a single-use DuckDB handle holding the "logs" table or view.
type logsSandbox struct {
	db       *sql.DB
	spillDir string
	// release returns the sandbox's memory to the gate.
	release func()
	// streamed: "logs" is a view, so statements also scan planned bytes.
	streamed bool
	planned  int64
}

// scanAllowance is the time a streamed statement gets on top of its own
// timeout for the scan a table build did before it: planned bytes at
// streamedScanRate, at most what is left of prepareCtx.
func (s *logsSandbox) scanAllowance(prepareCtx context.Context) time.Duration {
	if !s.streamed {
		return 0
	}
	allowance := time.Duration(float64(s.planned) / streamedScanRate * float64(time.Second))
	if deadline, ok := prepareCtx.Deadline(); ok {
		allowance = min(allowance, max(time.Until(deadline), 0))
	}
	return allowance
}

func (s *logsSandbox) close() {
	telemetry.UnregisterDuckDB(s.db)
	_ = s.db.Close()
	_ = os.RemoveAll(s.spillDir)
	s.release()
}

// openLogsSandbox makes the project's rows for [from, to] the "logs" table
// (or, streamed, a view over their files) of a fresh DuckDB handle with
// external access disabled and configuration locked. "logs" exists even when
// empty. scanBudget (0: none) refuses a larger range.
func (q *LogQuerier) openLogsSandbox(
	ctx context.Context, projectID uuid.UUID, from, to time.Time, shape tableShape, scanBudget int64,
) (*logsSandbox, error) {
	var records []*segments.SegmentRecord
	var err error
	if shape.hints != nil {
		records, err = q.segmentRepo.PlanSegments(projectID, q.stream, from, to, *shape.hints)
	} else {
		records, err = q.segmentRepo.ListByTimeRange(projectID, q.stream, from, to)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list segments for project: %w", err)
	}
	if shape.userSQL {
		if err := q.checkSQLScanBudget(records, to, scanBudget); err != nil {
			return nil, err
		}
	}
	planned := plannedBytes(records)
	if scanBudget > 0 && planned > scanBudget {
		return nil, &query.ScanBudgetError{Planned: planned, Budget: scanBudget}
	}

	limit, threads := q.memoryLimit, q.threads
	if shape.memoryLimit > 0 {
		limit = fmt.Sprintf("%dMB", shape.memoryLimit/1_000_000)
	}
	if shape.threads > 0 {
		threads = shape.threads
	}
	// Each sandbox is a new handle with its own cap: the gate gives it what
	// is free (it spills past that), so a few at once can't OOM the replica.
	want := segments.MemoryLimitBytes(limit)
	admitted, release, err := segments.QueryMemoryGate().Admit(ctx, want)
	if err != nil {
		return nil, err
	}
	if admitted < want {
		limit = fmt.Sprintf("%dMB", admitted/1_000_000)
	}

	if shape.streamed && shape.table == "" {
		threads = streamedThreads(segments.MemoryLimitBytes(limit), threads)
	}

	sandboxDB, err := sql.Open("duckdb", "")
	if err != nil {
		release()
		return nil, fmt.Errorf("failed to open sandboxed duckdb handle: %w", err)
	}
	// TEMP tables and SET are per connection: one keeps every step on it.
	sandboxDB.SetMaxOpenConns(1)
	// Before prepareLogsTable turns off external access (temp_directory
	// can't be set after that). Each sandbox spills to its own directory.
	spillDir, err := segments.ConfigureBudgetedMemory(sandboxDB, limit, filepath.Join(q.queryDir, "spill"), 0)
	if err == nil {
		err = segments.SetHandleLimits(sandboxDB, "", threads)
	}
	if err != nil {
		_ = sandboxDB.Close()
		if spillDir != "" {
			_ = os.RemoveAll(spillDir)
		}
		release()
		return nil, err
	}
	telemetry.RegisterDuckDB(segments.SandboxHandleKind, sandboxDB, segments.MemoryLimitBytes(limit))
	sandbox := &logsSandbox{db: sandboxDB, spillDir: spillDir, release: release, planned: planned}
	// Room for a table: its memory and its spill grant (none without a limit).
	var room int64
	if limit != "" {
		room = segments.MemoryLimitBytes(limit) + segments.SpillGrant(spillDir)
	}
	sandbox.streamed, err = q.prepareLogsTable(ctx, sandboxDB, records, projectID, from, to, shape, room)
	if err != nil {
		sandbox.close()
		return nil, err
	}

	return sandbox, nil
}

// prepareLogsTable creates "logs" on sandboxDB and locks the sandbox down;
// streamed reports that it is a view. room (0: unknown) is what a table may
// take, memory and spill together: a window that can't fit is refused before
// anything is read.
func (q *LogQuerier) prepareLogsTable(
	ctx context.Context,
	sandboxDB *sql.DB,
	records []*segments.SegmentRecord,
	projectID uuid.UUID,
	from, to time.Time,
	shape tableShape,
	room int64,
) (streamed bool, err error) {
	if err := segments.RegisterNormalizationFunctions(sandboxDB); err != nil {
		return false, fmt.Errorf("failed to prepare sandboxed duckdb handle: %w", err)
	}
	columns := shape.columns()
	var names []string
	for _, column := range columns {
		names = append(names, column.name)
	}
	filter := ""
	if shape.messagePrefix != "" {
		filter += " AND starts_with(message, ?)"
	}
	if shape.rawFilter != "" {
		filter += " AND (" + shape.rawFilter + ")"
	}
	scan := "SELECT " + strings.Join(names, ", ") + " FROM " + scanSource +
		" WHERE project_id = ? AND timestamp >= ? AND timestamp <= ?" + filter

	view := shape.streamed && shape.table == ""
	if !view && room > 0 && shape.table == "" && filter == "" {
		if need := tableLowerBound(records, from, to, columns); need > room {
			return false, fmt.Errorf("%w (the window holds at least %d MB in this query's columns, %d MB fit)",
				logs_core.ErrSQLOutOfMemory, need/1_000_000, room/1_000_000)
		}
	}

	// A large cold segment is fetched only for the columns the scan reads.
	files, err := segments.ResolveFilesReading(ctx, q.objectStore, q.cacheDir, records,
		segments.ReferencedColumns(q.stream, scan))
	if err != nil {
		return false, err
	}
	paths := segments.AppendTail(ctx, q.tail, projectID, q.stream, records, from, to, files)
	// ResolveFiles skips a segment it couldn't fetch: past the deadline
	// that would silently be most of the range.
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("failed to prepare logs table: %w", err)
	}
	var empty []string
	for _, column := range columns {
		empty = append(empty, "CAST(NULL AS "+column.sqlType+") AS "+column.name)
	}
	rawSQL := "SELECT " + strings.Join(empty, ", ") + " WHERE false"
	var rawArgs, fileArgs []any
	if len(paths) > 0 {
		var fromExpr string
		fromExpr, fileArgs = segments.SourceExpr(q.stream, paths)
		// Promoted-field tokens in the filter read their columns where these
		// files hold them; tail files may not.
		tailFiles := len(paths) - len(files)
		rawSQL = segments.ResolvePromotedFields(strings.Replace(scan, scanSource, fromExpr, 1), records, tailFiles)
		rawArgs = append(append([]any{}, fileArgs...), projectID.String(), from, to)
		if shape.messagePrefix != "" {
			rawArgs = append(rawArgs, shape.messagePrefix)
		}
		rawArgs = append(rawArgs, shape.rawFilterArgs...)
	}

	var viewSQL string
	if view && len(paths) > 0 {
		viewSQL, err = inlineArgs(rawSQL, rawArgs)
		if err != nil && !errors.Is(err, errNotInlinable) {
			return false, fmt.Errorf("failed to prepare logs view: %w", err)
		}
	}
	switch {
	case viewSQL != "":
		if _, err := sandboxDB.ExecContext(ctx, "CREATE TEMP VIEW logs AS "+viewSQL); err != nil {
			return false, fmt.Errorf("failed to prepare logs view: %w", err)
		}
		// The view's files, and only those, stay readable once external
		// access is off.
		allowed := make([]string, len(fileArgs))
		for i, path := range fileArgs {
			allowed[i], _ = path.(string)
		}
		if _, err := sandboxDB.ExecContext(ctx, "SET allowed_paths = "+sqlStringList(allowed)); err != nil {
			return false, fmt.Errorf("failed to sandbox query connection: %w", err)
		}
		streamed = true
	case shape.table == "":
		if _, err := sandboxDB.ExecContext(ctx, "CREATE TEMP TABLE logs AS "+rawSQL, rawArgs...); err != nil {
			return false, fmt.Errorf("failed to prepare logs table: %w", err)
		}
	default:
		if err := createShapedTable(ctx, sandboxDB, rawSQL, rawArgs, shape); err != nil {
			return false, fmt.Errorf("failed to prepare logs table: %w", err)
		}
	}

	if err := pinClock(ctx, sandboxDB); err != nil {
		return false, err
	}
	if err := segments.LockSandbox(ctx, sandboxDB); err != nil {
		return false, err
	}

	return streamed, nil
}

// pinClock makes the current time in an alert rule's SQL the time the rule is
// about (segments.TailRead). "logs" ends there, which can be a while ago: "the
// last minute" by the clock would hold no rows of a busy project.
func pinClock(ctx context.Context, sandboxDB *sql.DB) error {
	read := segments.TailReadOf(ctx)
	if read == nil {
		return nil
	}
	now := "TIMESTAMPTZ '" + read.At.UTC().Format("2006-01-02 15:04:05.000000") + "+00'"
	// current_timestamp, localtime and the like are other names of these.
	for _, clock := range []struct{ functions, value string }{
		{"now get_current_timestamp transaction_timestamp", now},
		{"today current_date", "CAST(" + now + " AS DATE)"},
		{"current_localtimestamp", "CAST(" + now + " AS TIMESTAMP)"},
		{"current_localtime", "CAST(CAST(" + now + " AS TIMESTAMP) AS TIME)"},
		{"get_current_time", "CAST(" + now + " AS TIMETZ)"},
	} {
		for _, function := range strings.Fields(clock.functions) {
			if _, err := sandboxDB.ExecContext(ctx, "CREATE TEMP MACRO "+function+"() AS "+clock.value); err != nil {
				return fmt.Errorf("failed to set the query's time: %w", err)
			}
		}
	}
	return nil
}

// tableLowerBound is the least a "logs" table of columns takes for the rows
// of records wholly inside [from, to]: DuckDB stores at least an offset per
// string and 8 bytes per timestamp, before any text.
func tableLowerBound(records []*segments.SegmentRecord, from, to time.Time, columns []rawColumn) int64 {
	perRow := int64(0)
	for _, column := range columns {
		if column.sqlType == "VARCHAR" {
			perRow += 4
		} else {
			perRow += 8
		}
	}
	var rows int64
	for _, record := range records {
		if !record.MinTime.Before(from) && !record.MaxTime.After(to) {
			rows += record.RowCount
		}
	}
	return rows * perRow
}

// createShapedTable materializes shape.table straight from the segment
// scan in one statement, so neither the raw rows nor columns the shape
// doesn't read are ever held: memory and spill follow the shaped rows.
// shape.rawFilter narrows the scan itself. shape.table has no WHERE (in one
// statement DuckDB pushed the shape's final WHERE down through its
// projections, inlining every column it reads: Web analytics' filter became
// 432 copies of an 87-path json_extract_string per row, past 4 GB for one
// thread), so shape.tableFilter is applied by deleting the rows it rejects.
func createShapedTable(ctx context.Context, sandboxDB *sql.DB, rawSQL string, rawArgs []any, shape tableShape) error {
	create := "CREATE TEMP TABLE logs AS WITH raw AS NOT MATERIALIZED (" + rawSQL + ") " + shape.table
	args := append(append([]any{}, rawArgs...), shape.tableArgs...)
	if _, err := sandboxDB.ExecContext(ctx, create, args...); err != nil {
		return err
	}
	if shape.tableFilter == "" {
		return nil
	}
	_, err := sandboxDB.ExecContext(ctx, "DELETE FROM logs WHERE NOT coalesce(("+shape.tableFilter+"), false)")
	return err
}

// userSQLShape is the "logs" table of a user's statement that reads columns (nil: all).
func userSQLShape(projectID uuid.UUID, request *logs_core.ExecuteSQLQueryRequestDTO, columns []string) tableShape {
	shape := tableShape{userColumns: columns, projected: columns != nil, userSQL: true,
		streamed: sqlStreaming.Load(), threads: request.Threads}
	if request.Filter != nil {
		filterSQL, filterArgs := newWhereBuilder(projectID).Build(request.Filter)
		hints := hintsFor(request.Filter)
		shape.rawFilter, shape.rawFilterArgs, shape.hints = filterSQL, filterArgs, &hints
	}
	return shape
}

// ScanResultRows reads up to maxRows rows, and at most maxBytes of values
// (0: no byte budget), as JSON-safe values (time as RFC3339Nano, bytes as
// strings); truncated is true when more were left.
func ScanResultRows(
	rows *sql.Rows, maxRows int, maxBytes int64,
) (columns []string, values [][]any, truncated bool, err error) {
	return scanSQLRows(rows, resultRead{maxRows: maxRows, maxBytes: maxBytes})
}

// resultRead is how much of a result to read (maxBytes 0: no byte budget), and
// whether NaN and infinity stay (ExecuteSQLQueryRequestDTO.KeepNonFinite).
type resultRead struct {
	maxRows       int
	maxBytes      int64
	keepNonFinite bool
}

func scanSQLRows(rows *sql.Rows, read resultRead) ([]string, [][]any, bool, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to read result columns: %w", err)
	}

	// A UUID column scans as its 16 raw bytes.
	uuidColumns := map[int]bool{}
	if types, err := rows.ColumnTypes(); err == nil {
		for i, columnType := range types {
			uuidColumns[i] = columnType.DatabaseTypeName() == "UUID"
		}
	}

	resultRows := make([][]any, 0)
	truncated := false
	var totalBytes int64
	for {
		more, err := nextRow(rows)
		if err != nil {
			return nil, nil, false, err
		}
		if !more {
			break
		}
		if len(resultRows) >= read.maxRows {
			truncated = true
			break
		}

		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, nil, false, fmt.Errorf("failed to scan result row: %w", err)
		}

		var rowBytes int64
		for i, v := range values {
			if raw, ok := v.([]byte); ok && uuidColumns[i] && len(raw) == 16 {
				if id, err := uuid.FromBytes(raw); err == nil {
					values[i] = id.String()
					rowBytes += 36
					continue
				}
			}
			if read.maxBytes > 0 {
				v = capValue(v)
			}
			switch v.(type) {
			case float64, float32:
				if !read.keepNonFinite {
					v = finiteValue(v)
				}
			default:
				v = jsonSafeValue(v)
			}
			values[i] = v
			rowBytes += valueBytes(values[i])
		}
		if read.maxBytes > 0 && totalBytes+rowBytes > read.maxBytes {
			truncated = true
			break
		}
		totalBytes += rowBytes
		resultRows = append(resultRows, values)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, fmt.Errorf("row iteration error: %w", err)
	}

	return columns, resultRows, truncated, nil
}

// nextRow is rows.Next, with the driver's panic on a MAP key it can't use (a
// BLOB, a UUID, a JSON object or list) as the refusal it gives for others. The
// column's type doesn't always tell: JSON reads as VARCHAR in it.
func nextRow(rows *sql.Rows) (more bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			runtimeErr, ok := recovered.(runtime.Error)
			if !ok || !strings.Contains(runtimeErr.Error(), "hash of unhashable type") {
				panic(recovered)
			}
			err = errMapKeyType
		}
	}()
	return rows.Next(), nil
}

// capValue cuts a text value past MaxSQLValueBytes, and replaces a nested
// one (list, struct, map) that large with a note.
func capValue(v any) any {
	switch typed := v.(type) {
	case string:
		if len(typed) > MaxSQLValueBytes {
			return cutUTF8(typed, MaxSQLValueBytes) + sqlValueCutNote
		}
	case []byte:
		if len(typed) > MaxSQLValueBytes {
			return cutUTF8(string(typed[:MaxSQLValueBytes]), MaxSQLValueBytes) + sqlValueCutNote
		}
	case []any, map[string]any, duckdb.Map:
		if size := valueBytes(typed); size > MaxSQLValueBytes {
			return fmt.Sprintf("(value of about %d bytes left out: over 1 MB)", size)
		}
	}
	return v
}

// valueBytes estimates what a scanned value holds in memory and in JSON.
func valueBytes(v any) int64 {
	switch typed := v.(type) {
	case nil:
		return 4
	case string:
		return int64(len(typed)) + 2
	case []byte:
		return int64(len(typed)) + 2
	case []any:
		total := int64(2)
		for _, item := range typed {
			total += valueBytes(item) + 1
		}
		return total
	case map[string]any:
		total := int64(2)
		for key, item := range typed {
			total += int64(len(key)) + 4 + valueBytes(item)
		}
		return total
	case duckdb.Map:
		total := int64(2)
		for key, item := range typed {
			total += valueBytes(key) + 2 + valueBytes(item)
		}
		return total
	default:
		return 16
	}
}

// cutUTF8 shortens s to at most limit bytes without splitting a character.
func cutUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

// jsonSafeValue converts a DuckDB driver value for encoding/json: time.Time as
// RFC3339Nano, []byte as a string, DECIMAL as a number, and NaN and infinity
// (a division by zero), which JSON doesn't have, as null.
func jsonSafeValue(v any) any {
	switch typed := v.(type) {
	case time.Time:
		return typed.UTC().Format(time.RFC3339Nano)
	case []byte:
		return string(typed)
	// A DECIMAL came back as {"Width","Scale","Value"}: a number, exactly.
	case duckdb.Decimal:
		return json.Number(typed.String())
	default:
		return finiteValue(v)
	}
}

// finiteValue replaces NaN and infinity by nil, in nested values too. A MAP's
// keys become text, as JSON has no others.
func finiteValue(v any) any {
	switch typed := v.(type) {
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return nil
		}
	case float32:
		if finiteValue(float64(typed)) == nil {
			return nil
		}
	case []any:
		for i, item := range typed {
			typed[i] = finiteValue(item)
		}
	case map[string]any:
		for key, item := range typed {
			typed[key] = finiteValue(item)
		}
	case duckdb.Map:
		texts := make(map[string]any, len(typed))
		for key, item := range typed {
			if text, ok := key.(string); ok {
				texts[text] = finiteValue(item)
			}
		}
		// JSON values: the number 200 and the text "200" are two keys.
		for key, item := range typed {
			if _, ok := key.(string); ok {
				continue
			}
			text := mapKeyText(key)
			for _, taken := texts[text]; taken; _, taken = texts[text] {
				text += " (not text)"
			}
			texts[text] = finiteValue(item)
		}
		return texts
	case duckdb.Union:
		typed.Value = finiteValue(typed.Value)
		return typed
	}
	return v
}

func mapKeyText(key any) string {
	switch typed := key.(type) {
	case nil:
		return "null"
	case time.Time:
		return typed.UTC().Format(time.RFC3339Nano)
	case duckdb.Decimal:
		return typed.String()
	default:
		return fmt.Sprint(key)
	}
}

// outOfMemoryError marks err as logs_core.ErrSQLOutOfMemory when DuckDB ran
// out of the sandbox's memory, spilling included, or the window's segments
// don't fit on the scratch disk: a narrower query helps with both.
func outOfMemoryError(err error) error {
	var duckErr *duckdb.Error
	if errors.Is(err, segments.ErrScratchFull) ||
		errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeOutOfMemory {
		return fmt.Errorf("%w: %w", logs_core.ErrSQLOutOfMemory, err)
	}
	return err
}
