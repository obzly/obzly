package logs_queryjobs

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	logs_querier "obzly/internal/features/logs/querier"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	_ "github.com/marcboeker/go-duckdb/v2"
)

// resultStore keeps finished jobs' rows as Parquet files: in object storage
// (any replica can serve a page) with a local copy, or only on local disk
// when the Site has no object storage (then it has one replica).
type resultStore struct {
	mu      sync.Mutex
	dir     string
	store   *segments.ObjectStore
	ttl     time.Duration
	pending map[string]*sync.Mutex
	// usage caches diskUsage for usageCacheFor.
	usage   int64
	usageAt time.Time
}

// resultWriter collects rows as newline-delimited JSON until finish turns
// them into Parquet.
type resultWriter struct {
	path    string
	file    *os.File
	buffer  *bufio.Writer
	columns []string
	types   []string
	rows    int
	// bytes written so far; add refuses a row past maxBytes (0: no limit).
	bytes    int64
	maxBytes int64
}

const (
	resultPrefix = "query-results/"
	// resultMemoryLimit caps the DuckDB handles that write and read results.
	resultMemoryLimit = "512MB"
	resultThreads     = 2
	// usageCacheFor: how long a measured disk usage stands for new starts.
	usageCacheFor = 10 * time.Second
)

// errResultFull: a row would take the result past its byte budget; the job
// keeps the rows before it.
var errResultFull = errors.New("the result reached its size limit")

// searchColumns are a search result's columns, named as in SQL mode's "logs" table.
var (
	searchColumns = []string{"timestamp", "level", "message", "fields", "trace_id", "span_id", "client_ip", "id"}
	searchTypes   = []string{"TIMESTAMP_NS", "VARCHAR", "VARCHAR", "JSON", "VARCHAR", "VARCHAR",
		"VARCHAR", "VARCHAR"}
)

// scalarTypes keep their DuckDB type in a stored result; anything else
// (lists, structs, maps, intervals) is stored as JSON.
var scalarTypes = regexp.MustCompile(`^(BOOLEAN|TINYINT|SMALLINT|INTEGER|BIGINT|HUGEINT|UTINYINT|USMALLINT|` +
	`UINTEGER|UBIGINT|UHUGEINT|FLOAT|DOUBLE|DECIMAL\(\d+,\s*\d+\)|VARCHAR|UUID|DATE|TIME|TIMESTAMP|` +
	`TIMESTAMP WITH TIME ZONE|TIMESTAMP_NS|TIMESTAMP_MS|TIMESTAMP_S|JSON)$`)

func (r *resultStore) localPath(projectID uuid.UUID, id string) string {
	return filepath.Join(r.dir, projectID.String(), id+".parquet")
}

func objectKey(projectID uuid.UUID, id string) string {
	return resultPrefix + projectID.String() + "/" + id + ".parquet"
}

func (r *resultStore) documentPath(projectID uuid.UUID, id string) string {
	return filepath.Join(r.dir, projectID.String(), id+".json")
}

func documentKey(projectID uuid.UUID, id string) string {
	return resultPrefix + projectID.String() + "/" + id + ".json"
}

func (r *resultStore) newWriter(
	projectID uuid.UUID, id string, columns, types []string, maxBytes int64,
) (*resultWriter, error) {
	if err := os.MkdirAll(filepath.Join(r.dir, projectID.String()), 0o755); err != nil {
		return nil, fmt.Errorf("failed to create the result directory: %w", err)
	}
	path := r.localPath(projectID, id) + ".ndjson"
	file, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("failed to create the result file: %w", err)
	}
	return &resultWriter{path: path, file: file, buffer: bufio.NewWriterSize(file, 1<<20),
		columns: uniqueNames(columns), types: storedTypes(types, len(columns)), maxBytes: maxBytes}, nil
}

// add appends one row, its values in the writer's column order.
func (w *resultWriter) add(values []any) error {
	row := make(map[string]any, len(values)+1)
	for i, value := range values {
		row[w.columns[i]] = value
	}
	row[rowColumn] = w.rows
	encoded, err := json.Marshal(row)
	if err != nil {
		return fmt.Errorf("failed to encode a result row: %w", err)
	}
	if w.maxBytes > 0 && w.bytes+int64(len(encoded))+1 > w.maxBytes {
		return errResultFull
	}
	if _, err := w.buffer.Write(append(encoded, '\n')); err != nil {
		return fmt.Errorf("failed to write a result row: %w", err)
	}
	w.bytes += int64(len(encoded)) + 1
	w.rows++
	return nil
}

func (w *resultWriter) discard() {
	_ = w.file.Close()
	_ = os.Remove(w.path)
}

// finish writes the rows as Parquet next to the JSON (which it removes) and
// uploads it when there is object storage.
func (r *resultStore) finish(ctx context.Context, w *resultWriter, projectID uuid.UUID, id string) error {
	defer func() { _ = os.Remove(w.path) }()
	if err := w.buffer.Flush(); err != nil {
		_ = w.file.Close()
		return fmt.Errorf("failed to write the result: %w", err)
	}
	if err := w.file.Close(); err != nil {
		return fmt.Errorf("failed to write the result: %w", err)
	}

	db, err := openResultDB(filepath.Join(r.dir, "spill"))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	target := r.localPath(projectID, id)
	var statement string
	if w.rows == 0 {
		// read_json can't infer an empty file: write the typed, empty table.
		statement = fmt.Sprintf("COPY (SELECT * FROM (SELECT %s) WHERE false) TO %s (FORMAT parquet)",
			emptySelectList(w.columns, w.types), quote(target))
	} else {
		statement = fmt.Sprintf("COPY (SELECT * FROM read_json(%s, format = 'newline_delimited', "+
			"columns = %s)) TO %s (FORMAT parquet, COMPRESSION zstd)",
			quote(w.path), columnSpec(w.columns, w.types), quote(target))
	}
	if _, err := db.ExecContext(ctx, statement); err != nil {
		_ = os.Remove(target)
		return fmt.Errorf("failed to write the result as Parquet: %w", err)
	}
	if r.store != nil {
		if err := r.store.Upload(ctx, objectKey(projectID, id), target); err != nil {
			_ = os.Remove(target)
			return fmt.Errorf("failed to store the result: %w", err)
		}
	}
	return nil
}

// saveDocument keeps a document job's answer, like finish keeps rows.
func (r *resultStore) saveDocument(ctx context.Context, projectID uuid.UUID, id string, document []byte) error {
	if err := os.MkdirAll(filepath.Join(r.dir, projectID.String()), 0o755); err != nil {
		return fmt.Errorf("failed to create the result directory: %w", err)
	}
	path := r.documentPath(projectID, id)
	if err := os.WriteFile(path, document, 0o644); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("failed to write the result: %w", err)
	}
	if r.store != nil {
		if err := r.store.Upload(ctx, documentKey(projectID, id), path); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("failed to store the result: %w", err)
		}
	}
	return nil
}

// document reads a done document job's answer.
func (r *resultStore) document(ctx context.Context, job *Job) (json.RawMessage, error) {
	path, err := r.ensureLocalAt(ctx, job, r.documentPath(job.ProjectID, job.ID), documentKey(job.ProjectID, job.ID))
	if err != nil {
		return nil, err
	}
	document, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errResultGone, err)
	}
	return document, nil
}

// ensureLocal returns the result's local file, downloading it once per replica.
func (r *resultStore) ensureLocal(ctx context.Context, job *Job) (string, error) {
	return r.ensureLocalAt(ctx, job, r.localPath(job.ProjectID, job.ID), objectKey(job.ProjectID, job.ID))
}

func (r *resultStore) ensureLocalAt(ctx context.Context, job *Job, path, key string) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if r.store == nil {
		return "", errResultGone
	}
	lock := r.lockFor(job.ID)
	lock.Lock()
	defer lock.Unlock()
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := r.store.Download(ctx, key, path); err != nil {
		return "", fmt.Errorf("%w: %w", errResultGone, err)
	}
	return path, nil
}

var errResultGone = errors.New("the query's result is no longer stored; run the query again")

func (r *resultStore) lockFor(id string) *sync.Mutex {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending == nil {
		r.pending = map[string]*sync.Mutex{}
	}
	lock, ok := r.pending[id]
	if !ok {
		lock = &sync.Mutex{}
		r.pending[id] = lock
	}
	return lock
}

// page reads rows [offset, offset+limit) of a stored result.
func (r *resultStore) page(ctx context.Context, job *Job, offset, limit int) (*PageDTO, error) {
	path, err := r.ensureLocal(ctx, job)
	if err != nil {
		return nil, err
	}
	db, err := openResultDB(filepath.Join(r.dir, "spill"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(ctx, fmt.Sprintf(
		"SELECT * EXCLUDE (%s) FROM read_parquet(%s) WHERE %s >= ? ORDER BY %s LIMIT ?",
		rowColumn, quote(path), rowColumn, rowColumn), offset, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to read the result: %w", err)
	}
	defer func() { _ = rows.Close() }()
	columns, values, _, err := logs_querier.ScanResultRows(rows, limit, logs_querier.MaxSQLResultBytes)
	if err != nil {
		return nil, err
	}
	page := &PageDTO{Columns: displayNames(columns, job.Columns), ColumnTypes: job.ColumnTypes,
		Rows: values, Offset: offset}
	if next := offset + len(values); next < job.Rows {
		page.NextOffset = &next
	}
	return page, nil
}

// query runs a user's SELECT over a stored result in a sandbox: the result is
// loaded as table "result", then file access and settings are locked.
func (r *resultStore) query(ctx context.Context, job *Job, statement string) (*PageDTO, bool, error) {
	statement, err := segments.ValidateSingleStatementSelect(statement)
	if err != nil {
		return nil, false, fmt.Errorf("invalid query: %w", err)
	}
	path, err := r.ensureLocal(ctx, job)
	if err != nil {
		return nil, false, err
	}

	want := segments.MemoryLimitBytes(resultMemoryLimit)
	admitted, release, err := segments.QueryMemoryGate().Admit(ctx, want)
	if err != nil {
		return nil, false, err
	}
	defer release()
	limit := resultMemoryLimit
	if admitted < want {
		limit = fmt.Sprintf("%dMB", admitted/1_000_000)
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, false, fmt.Errorf("failed to open a sandbox: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	spillDir, err := segments.ConfigureBudgetedMemory(db, limit, filepath.Join(r.dir, "spill"))
	if spillDir != "" {
		defer func() { _ = os.RemoveAll(spillDir) }()
	}
	if err == nil {
		err = segments.SetHandleLimits(db, "", resultThreads)
	}
	if err != nil {
		return nil, false, err
	}
	setup := []string{
		fmt.Sprintf("CREATE TEMP TABLE result AS SELECT * EXCLUDE (%s) FROM read_parquet(%s) ORDER BY %s",
			rowColumn, quote(path), rowColumn),
		"SET enable_external_access = false",
		"SET lock_configuration = true",
	}
	for _, step := range setup {
		if _, err := db.ExecContext(ctx, step); err != nil {
			return nil, false, fmt.Errorf("failed to load the result: %w", err)
		}
	}
	if err := segments.ParsesAsSingleSelect(db, statement, "result"); err != nil {
		return nil, false, fmt.Errorf("invalid query: %w", err)
	}

	queryCtx, cancel := context.WithTimeout(ctx, resultSQLTimeout)
	defer cancel()
	rows, err := db.QueryContext(queryCtx, statement)
	if err != nil {
		return nil, false, fmt.Errorf("invalid query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	columns, values, truncated, err := logs_querier.ScanResultRows(rows, resultSQLMaxRows,
		logs_querier.MaxSQLResultBytes)
	if err != nil {
		return nil, false, fmt.Errorf("invalid query: %w", err)
	}
	return &PageDTO{Columns: columns, Rows: values}, truncated, nil
}

// size is the bytes of the job's local result file.
func (r *resultStore) size(projectID uuid.UUID, id string) int64 {
	info, err := os.Stat(r.localPath(projectID, id))
	if err != nil {
		return 0
	}
	return info.Size()
}

// diskUsage is the bytes under this replica's result directory (results,
// local copies, files being written), measured at most every usageCacheFor.
func (r *resultStore) diskUsage() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.usageAt.IsZero() && time.Since(r.usageAt) < usageCacheFor {
		return r.usage
	}
	var total int64
	_ = filepath.WalkDir(r.dir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	r.usage, r.usageAt = total, time.Now()
	return total
}

// remove deletes a job's result (a document's, or rows) everywhere.
func (r *resultStore) remove(ctx context.Context, projectID uuid.UUID, id string, document bool) {
	path, key := r.localPath(projectID, id), objectKey(projectID, id)
	if document {
		path, key = r.documentPath(projectID, id), documentKey(projectID, id)
	}
	_ = os.Remove(path)
	if r.store != nil {
		_ = r.store.Delete(ctx, key)
	}
}

// expire deletes results older than the TTL: local copies on this replica,
// and (shared) objects when shared is set.
func (r *resultStore) expire(ctx context.Context, shared bool) error {
	cutoff := time.Now().Add(-r.ttl)
	_ = filepath.WalkDir(r.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
		return nil
	})
	if !shared || r.store == nil {
		return nil
	}
	var expired []string
	err := r.store.List(ctx, resultPrefix, func(object segments.ObjectInfo) error {
		if object.ModTime.Before(cutoff) {
			expired = append(expired, object.Key)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to list stored query results: %w", err)
	}
	if len(expired) == 0 {
		return nil
	}
	return r.store.DeleteBatch(ctx, expired)
}

func openResultDB(spillRoot string) (*sql.DB, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, fmt.Errorf("failed to open duckdb: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := segments.ConfigureMemory(db, resultMemoryLimit, spillRoot); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := segments.SetHandleLimits(db, "", resultThreads); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// uniqueNames renames repeated columns (two "count" columns become count and
// count_2), since each row is stored as one JSON object.
func uniqueNames(columns []string) []string {
	seen := map[string]int{rowColumn: 1}
	names := make([]string, len(columns))
	for i, name := range columns {
		seen[name]++
		names[i] = name
		if seen[name] > 1 {
			names[i] = fmt.Sprintf("%s_%d", name, seen[name])
			seen[names[i]]++
		}
	}
	return names
}

// displayNames gives a page the names the job's columns were stored under.
func displayNames(read, stored []string) []string {
	if len(stored) == len(read) {
		return stored
	}
	return read
}

func storedTypes(types []string, n int) []string {
	stored := make([]string, n)
	for i := range stored {
		stored[i] = "JSON"
		if i < len(types) && scalarTypes.MatchString(strings.ToUpper(strings.TrimSpace(types[i]))) {
			stored[i] = strings.ToUpper(strings.TrimSpace(types[i]))
		}
	}
	return stored
}

func columnSpec(columns, types []string) string {
	parts := make([]string, 0, len(columns)+1)
	for i, name := range columns {
		parts = append(parts, quote(name)+": "+quote(types[i]))
	}
	parts = append(parts, quote(rowColumn)+": 'BIGINT'")
	return "{" + strings.Join(parts, ", ") + "}"
}

func emptySelectList(columns, types []string) string {
	parts := make([]string, 0, len(columns)+1)
	for i, name := range columns {
		parts = append(parts, "NULL::"+types[i]+" AS "+quoteIdentifier(name))
	}
	parts = append(parts, "NULL::BIGINT AS "+rowColumn)
	return strings.Join(parts, ", ")
}

func quote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
