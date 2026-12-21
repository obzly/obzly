package logs_queryjobs

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	logs_querier "obzly/internal/features/logs/querier"
)

// hotResult is the start of a just-finished job's rows, kept in memory so
// the answer that waited for the job (and the next pages) skip reading the
// Parquet file back.
type hotResult struct {
	columns []string
	types   []string
	// lines are the first rows as written (NDJSON, see resultWriter.add).
	lines [][]byte
	// complete: lines hold every row of the result.
	complete bool
	expires  time.Time
}

const (
	// hotRows and hotBytes cap one job's rows kept in memory, and
	// maxHotResults the jobs: at most 32 MiB on a replica.
	hotRows       = MaxPageRows
	hotBytes      = 1 << 20
	maxHotResults = 32
	// hotFor is how long they stay: long enough for the first polls.
	hotFor = 2 * time.Minute
)

// keepHot keeps the writer's first rows in memory for the job.
func (r *resultStore) keepHot(id string, w *resultWriter) {
	if w.hotLines == nil && w.rows > 0 {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hot == nil {
		r.hot = map[string]*hotResult{}
	}
	for key, entry := range r.hot {
		if now.After(entry.expires) {
			delete(r.hot, key)
		}
	}
	if len(r.hot) >= maxHotResults {
		var oldest string
		for key, entry := range r.hot {
			if oldest == "" || entry.expires.Before(r.hot[oldest].expires) {
				oldest = key
			}
		}
		delete(r.hot, oldest)
	}
	r.hot[id] = &hotResult{columns: w.columns, types: w.types, lines: w.hotLines,
		complete: len(w.hotLines) == w.rows, expires: now.Add(hotFor)}
}

func (r *resultStore) dropHot(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.hot, id)
}

// hotPage is rows [offset, offset+limit) from memory, exactly as page reads
// them from the Parquet file; false when they aren't all in memory or a
// value's type has no exact in-memory form.
func (r *resultStore) hotPage(job *Job, offset, limit int) (*PageDTO, bool) {
	r.mu.Lock()
	entry := r.hot[job.ID]
	r.mu.Unlock()
	if entry == nil || time.Now().After(entry.expires) {
		return nil, false
	}
	end := offset + limit
	if end > len(entry.lines) {
		if !entry.complete {
			return nil, false
		}
		end = len(entry.lines)
	}
	rows := make([][]any, 0, max(end-offset, 0))
	var total int64
	for i := offset; i < end; i++ {
		row, size, ok := hotRow(entry.lines[i], entry.columns, entry.types)
		if !ok {
			return nil, false
		}
		// The page's byte cap, as ScanResultRows applies it.
		if total+size > logs_querier.MaxSQLResultBytes {
			break
		}
		total += size
		rows = append(rows, row)
	}
	page := &PageDTO{Columns: displayNames(entry.columns, job.Columns), ColumnTypes: job.ColumnTypes,
		Rows: rows, Offset: offset}
	if next := offset + len(rows); next < job.Rows {
		page.NextOffset = &next
	}
	return page, true
}

// hotRow decodes one stored line into the values DuckDB would read back for
// the columns' stored types, and their size under the page's byte cap.
func hotRow(line []byte, columns, types []string) ([]any, int64, bool) {
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	var stored map[string]any
	if err := decoder.Decode(&stored); err != nil {
		return nil, 0, false
	}
	row := make([]any, len(columns))
	var size int64
	for i, column := range columns {
		value, ok := hotValue(stored[column], types[i])
		if !ok {
			return nil, 0, false
		}
		if types[i] == "UUID" && value != nil {
			// ScanResultRows counts a UUID as its 36 characters.
			row[i], size = value, size+36
			continue
		}
		capped, bytes := logs_querier.CapResultValue(value)
		row[i], size = capped, size+bytes
	}
	return row, size, true
}

// hotValue is a decoded JSON value (numbers as json.Number) as it reads back
// from a column of the stored type (storedTypes).
func hotValue(value any, storedType string) (any, bool) {
	if value == nil {
		return nil, true
	}
	switch {
	case storedType == "JSON":
		// DuckDB hands JSON back decoded with plain float64 numbers.
		return plainNumbers(value), true
	case storedType == "VARCHAR" || storedType == "UUID":
		text, ok := value.(string)
		return text, ok
	case storedType == "BOOLEAN":
		flag, ok := value.(bool)
		return flag, ok
	case isIntegerType(storedType):
		number, ok := value.(json.Number)
		if !ok || strings.ContainsAny(string(number), ".eE") {
			return nil, false
		}
		if n, err := number.Int64(); err == nil {
			return n, true
		}
		// A UBIGINT past int64: the same digits either way.
		return number, true
	case storedType == "FLOAT" || storedType == "DOUBLE" || strings.HasPrefix(storedType, "DECIMAL("):
		// Written from the value's shortest form, which reads back the same.
		number, ok := value.(json.Number)
		return number, ok
	case strings.HasPrefix(storedType, "TIMESTAMP"):
		return hotTimestamp(value, storedType)
	default:
		// DATE, TIME: no exact in-memory form; read from Parquet.
		return nil, false
	}
}

func hotTimestamp(value any, storedType string) (any, bool) {
	text, ok := value.(string)
	if !ok {
		return nil, false
	}
	stamp, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return nil, false
	}
	// Finer than the column keeps: DuckDB would round it.
	precision := map[string]time.Duration{
		"TIMESTAMP_NS": time.Nanosecond, "TIMESTAMP_MS": time.Millisecond, "TIMESTAMP_S": time.Second,
	}[storedType]
	if precision == 0 {
		precision = time.Microsecond
	}
	if stamp.Nanosecond()%int(precision) != 0 {
		return nil, false
	}
	return stamp.UTC().Format(time.RFC3339Nano), true
}

func isIntegerType(storedType string) bool {
	switch storedType {
	// Not HUGEINT: Parquet has no 128-bit integer, so those read back changed.
	case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "UTINYINT", "USMALLINT", "UINTEGER", "UBIGINT":
		return true
	}
	return false
}

func plainNumbers(value any) any {
	switch typed := value.(type) {
	case json.Number:
		n, err := typed.Float64()
		if err != nil {
			return typed
		}
		return n
	case []any:
		for i, item := range typed {
			typed[i] = plainNumbers(item)
		}
		return typed
	case map[string]any:
		for key, item := range typed {
			typed[key] = plainNumbers(item)
		}
		return typed
	default:
		return value
	}
}
