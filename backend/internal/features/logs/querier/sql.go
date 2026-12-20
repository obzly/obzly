package logs_querier

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// userSQLErrorTypes: DuckDB errors that come from the user's statement, not
// from us.
var userSQLErrorTypes = map[duckdb.ErrorType]bool{
	duckdb.ErrorTypeBinder: true, duckdb.ErrorTypeParser: true, duckdb.ErrorTypeSyntax: true,
	duckdb.ErrorTypeCatalog: true, duckdb.ErrorTypeConversion: true, duckdb.ErrorTypeInvalidInput: true,
	duckdb.ErrorTypeOutOfRange: true, duckdb.ErrorTypeMismatchType: true, duckdb.ErrorTypeDivideByZero: true,
	duckdb.ErrorTypeInvalidType: true, duckdb.ErrorTypeNotImplemented: true, duckdb.ErrorTypePermission: true,
	duckdb.ErrorTypeParameterNotResolved: true, duckdb.ErrorTypeParameterNotAllowed: true,
}

// malformedJSONHint follows DuckDB's "Malformed JSON" error: a JSON
// function was given a value that isn't JSON, most often a plain-text
// message.
const malformedJSONHint = " (a value given to a JSON function isn't JSON - message is often plain text: " +
	"keep those rows out with json_valid(message), or read it as TRY_CAST(message AS JSON))"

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

// maxSQLErrorBytes caps the DuckDB message an invalid query answers with.
const maxSQLErrorBytes = 500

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

// ExecuteSQLQuery answers the logs page's SQL mode: it materializes the
// project's segments for the time range into a TEMP "logs" table on a fresh,
// single-use DuckDB handle (never q.db) and runs the user's SQL against it.
// Security layers:
//  1. segments.ValidateSingleStatementSelect (single SELECT, keyword
//     blocklist), confirmed by DuckDB's parser (segments.ParsesAsSingleSelect).
//  2. The SQL sees only the TEMP table, never file paths.
//  3. Timeouts (sqlQueryTimeout or the request's StatementTimeout,
//     sqlPrepareTimeout, sqlTotalTimeout), row cap, scan budget,
//     memory limit and spill cap (segments.ConfigureMemory).
//  4. SET enable_external_access=false (blocks read_parquet/read_csv, ATTACH,
//     COPY TO), then lock_configuration=true so limits can't be changed.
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

	from, to := resolveTimeRange(request.TimeRange)
	// A query job's table may take all of its time.
	prepareTimeout := sqlPrepareTimeout
	if request.TotalTimeout > 0 {
		prepareTimeout = request.TotalTimeout
	}
	prepareCtx, cancelPrepare := context.WithTimeout(parent, prepareTimeout)
	defer cancelPrepare()
	var shape tableShape
	if request.Filter != nil {
		filterSQL, filterArgs := newWhereBuilder(projectID).Build(request.Filter)
		hints := hintsFor(request.Filter)
		shape = tableShape{rawFilter: filterSQL, rawFilterArgs: filterArgs, hints: &hints}
	}
	sandbox, err := q.openLogsSandbox(prepareCtx, projectID, from, to, shape, request.ScanBudget)
	if err != nil {
		return nil, outOfMemoryError(err)
	}
	defer sandbox.close()

	statementTimeout := sqlQueryTimeout
	if request.StatementTimeout > 0 {
		statementTimeout = request.StatementTimeout
	}
	ctx, cancel := context.WithTimeout(parent, statementTimeout)
	defer cancel()

	rows, err := sandbox.db.QueryContext(ctx, statement)
	if err != nil {
		return nil, userSQLError(err)
	}
	defer func() { _ = rows.Close() }()

	maxRows := maxSQLResultRows
	if request.MaxRows > 0 {
		maxRows = request.MaxRows
	}
	// Before reading the rows: the driver has no types once they are read.
	var columnTypes []string
	if types, err := rows.ColumnTypes(); err == nil {
		for _, columnType := range types {
			columnTypes = append(columnTypes, columnType.DatabaseTypeName())
		}
	}
	maxBytes := int64(MaxSQLResultBytes)
	if request.MaxBytes > 0 {
		maxBytes = request.MaxBytes
	}
	columns, resultRows, truncated, err := scanSQLRows(rows, maxRows, maxBytes)
	if err != nil {
		return nil, userSQLError(err)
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

// ExecuteScopedSQL runs trusted, server-built statements (never user SQL)
// against one "logs" table, so several aggregates share one segment scan.
// MessagePrefix narrows what gets materialized to the events they read.
func (q *LogQuerier) ExecuteScopedSQL(
	projectID uuid.UUID,
	request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	from := clampToRepresentableRange(request.From)
	to := clampToRepresentableRange(request.To)
	parent := context.Background()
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
		columns, resultRows, truncated, err := scanSQLRows(rows, maxRows, 0)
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
}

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
	if len(s.rawColumns) == 0 {
		return rawColumnTypes
	}
	var columns []rawColumn
	for _, column := range rawColumnTypes {
		if slices.Contains(s.rawColumns, column.name) {
			columns = append(columns, column)
		}
	}
	return columns
}

// logsSandbox is a single-use DuckDB handle holding the "logs" table.
type logsSandbox struct {
	db       *sql.DB
	spillDir string
	// release returns the sandbox's memory to the gate.
	release func()
}

func (s *logsSandbox) close() {
	telemetry.UnregisterDuckDB(s.db)
	_ = s.db.Close()
	_ = os.RemoveAll(s.spillDir)
	s.release()
}

// openLogsSandbox materializes the project's segments for [from, to] into a
// TEMP "logs" table on a fresh DuckDB handle with external access disabled and
// configuration locked. The table exists even when empty. scanBudget (0: none)
// refuses a larger range.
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
	var planned int64
	for _, record := range records {
		planned += record.SizeBytes
	}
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

	sandboxDB, err := sql.Open("duckdb", "")
	if err != nil {
		release()
		return nil, fmt.Errorf("failed to open sandboxed duckdb handle: %w", err)
	}
	// TEMP tables and SET are per connection: one keeps every step on it.
	sandboxDB.SetMaxOpenConns(1)
	// Before prepareLogsTable turns off external access (temp_directory
	// can't be set after that). Each sandbox spills to its own directory.
	spillDir, err := segments.ConfigureBudgetedMemory(sandboxDB, limit, filepath.Join(q.queryDir, "spill"))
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
	sandbox := &logsSandbox{db: sandboxDB, spillDir: spillDir, release: release}
	if err := q.prepareLogsTable(ctx, sandboxDB, records, projectID, from, to, shape); err != nil {
		sandbox.close()
		return nil, err
	}

	return sandbox, nil
}

func (q *LogQuerier) prepareLogsTable(
	ctx context.Context,
	sandboxDB *sql.DB,
	records []*segments.SegmentRecord,
	projectID uuid.UUID,
	from, to time.Time,
	shape tableShape,
) error {
	if err := segments.RegisterNormalizationFunctions(sandboxDB); err != nil {
		return fmt.Errorf("failed to prepare sandboxed duckdb handle: %w", err)
	}

	paths := q.queryFiles(ctx, projectID, records, from, to)
	// ResolveFiles skips a segment it couldn't fetch: past the deadline
	// that would silently be most of the range.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("failed to prepare logs table: %w", err)
	}
	var empty, names []string
	for _, column := range shape.columns() {
		empty = append(empty, "CAST(NULL AS "+column.sqlType+") AS "+column.name)
		names = append(names, column.name)
	}
	rawSQL := "SELECT " + strings.Join(empty, ", ") + " WHERE false"
	var rawArgs []any
	if len(paths) > 0 {
		fromExpr, fileArgs := segments.SourceExpr(q.stream, paths)
		rawSQL = "SELECT " + strings.Join(names, ", ") + " FROM " + fromExpr +
			" WHERE project_id = ? AND timestamp >= ? AND timestamp <= ?"
		rawArgs = append(append([]any{}, fileArgs...), projectID.String(), from, to)
		if shape.messagePrefix != "" {
			rawSQL += " AND starts_with(message, ?)"
			rawArgs = append(rawArgs, shape.messagePrefix)
		}
		if shape.rawFilter != "" {
			rawSQL += " AND (" + shape.rawFilter + ")"
			rawArgs = append(rawArgs, shape.rawFilterArgs...)
		}
	}
	if shape.table == "" {
		if _, err := sandboxDB.ExecContext(ctx, "CREATE TEMP TABLE logs AS "+rawSQL, rawArgs...); err != nil {
			return fmt.Errorf("failed to prepare logs table: %w", err)
		}
	} else if err := createShapedTable(ctx, sandboxDB, rawSQL, rawArgs, shape); err != nil {
		return fmt.Errorf("failed to prepare logs table: %w", err)
	}

	// lock_configuration last: it also blocks enable_external_access.
	for _, setting := range []string{"SET enable_external_access=false", "SET lock_configuration=true"} {
		if _, err := sandboxDB.ExecContext(ctx, setting); err != nil {
			return fmt.Errorf("failed to sandbox query connection: %w", err)
		}
	}

	return nil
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

// ScanResultRows reads up to maxRows rows, and at most maxBytes of values
// (0: no byte budget), as JSON-safe values (time as RFC3339Nano, bytes as
// strings); truncated is true when more were left.
func ScanResultRows(
	rows *sql.Rows, maxRows int, maxBytes int64,
) (columns []string, values [][]any, truncated bool, err error) {
	return scanSQLRows(rows, maxRows, maxBytes)
}

func scanSQLRows(rows *sql.Rows, maxRows int, maxBytes int64) ([]string, [][]any, bool, error) {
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
	for rows.Next() {
		if len(resultRows) >= maxRows {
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
			if maxBytes > 0 {
				v = capValue(v)
			}
			values[i] = jsonSafeValue(v)
			rowBytes += valueBytes(values[i])
		}
		if maxBytes > 0 && totalBytes+rowBytes > maxBytes {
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
// RFC3339Nano, []byte as a string, DECIMAL as a number.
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
		return v
	}
}

// userSQLError tells a mistake in the user's SQL ("invalid query", 400) and a
// query that ran out of memory (422) from a failure of ours (500): a typo
// answered 500 "Failed to execute query".
func userSQLError(err error) error {
	var duckErr *duckdb.Error
	if errors.As(err, &duckErr) && userSQLErrorTypes[duckErr.Type] {
		// A conversion error quotes the value, which is log content: keep it short.
		message := duckErr.Msg
		if len(message) > maxSQLErrorBytes {
			message = cutUTF8(message, maxSQLErrorBytes) + "..."
		}
		if strings.Contains(duckErr.Msg, "Malformed JSON") {
			message += malformedJSONHint
		}
		return fmt.Errorf("invalid query: %s", message)
	}
	if wrapped := outOfMemoryError(err); wrapped != err {
		return wrapped
	}
	return fmt.Errorf("query execution failed: %w", err)
}

// outOfMemoryError marks err as logs_core.ErrSQLOutOfMemory when DuckDB ran
// out of the sandbox's memory, spilling included.
func outOfMemoryError(err error) error {
	var duckErr *duckdb.Error
	if errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeOutOfMemory {
		return fmt.Errorf("%w: %w", logs_core.ErrSQLOutOfMemory, err)
	}
	return err
}
