package segments

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// parquetCopyOptions is how every segment file is written, beside its
// ROW_GROUP_SIZE: ZSTD and V2 data pages, about 48% smaller than DuckDB's
// defaults on logs. Old Snappy files stay readable. format_test.go fails if a
// go-duckdb bump ignores them.
const parquetCopyOptions = "FORMAT PARQUET, COMPRESSION ZSTD, COMPRESSION_LEVEL 3, PARQUET_VERSION V2"

const (
	// maxRowGroupRows is every segment's ROW_GROUP_SIZE, enough for min/max
	// pruning after compaction. Only a sort of wide rows on several threads
	// uses fewer (rowGroupRows).
	maxRowGroupRows = 262_144
	// rowGroupRowStep is DuckDB's vector size: it writes whole vectors.
	rowGroupRowStep = 2_048
)

// compactionRowGroupMB bounds the rows a merge buffers while writing: 262,144
// rows of ~1 KB logs would be ~256 MB. On one thread it is the size of a row
// group, on several that of one row group per thread. It is 64 but on small
// pods, whose merges would run out of memory with it.
var compactionRowGroupMB = min(max(MemoryLimitBytes(compactorMemoryLimit)/10_000_000, 16), 64)

// CompactionSortColumns orders the rows of every compacted file, per stream,
// so row-group min/max stats can skip data. Nothing relies on file order -
// queries always ORDER BY. project_id is constant per file, so not a key.
// Rows are sorted within CompactionTimeBucket buckets of CompactionTimeColumn
// so a row group covers about a bucket; sorting by service first made each
// row group of a multi-day file span all of it.
var CompactionSortColumns = map[string][]string{
	"logs":    {"service_name", "timestamp"},
	"ai_logs": {"service_name", "timestamp"},
	"rum":     {"service_name", "timestamp"},
	"spans":   {"service_name", "start_time"},
	// Name plus canonical label JSON keeps each series together.
	"metrics": {"metric_name", "series_id", "timestamp"},
}

// DeduplicatingMerges are streams whose merges collapse rows instead of
// keeping them all (any level): a metrics_series row per series, with the
// earliest first_seen and latest last_seen of its inputs. %s is the source.
var DeduplicatingMerges = map[string]string{
	"metrics_series": "SELECT project_id, series_id, any_value(metric_name) AS metric_name, " +
		"any_value(labels) AS labels, max_by(type, last_seen) AS type, min(first_seen) AS first_seen, " +
		"max(last_seen) AS last_seen FROM %s GROUP BY project_id, series_id ORDER BY metric_name, series_id",
}

// CompactionUniqueColumn is each stream's row id. Ingest assigns it before
// the broker, so a batch redelivered after it was already persisted (a
// worker or broker restart between upload and ack) repeats its ids. Every
// merge in which both copies meet keeps one row per id.
var CompactionUniqueColumn = map[string]string{
	"logs":    "id",
	"ai_logs": "id",
	"rum":     "id",
	"spans":   "id",
	"metrics": "id",
}

// CompactionTimeColumn is each stream's row time, the first sort key in
// CompactionTimeBucket buckets.
var CompactionTimeColumn = map[string]string{
	"logs":    "timestamp",
	"ai_logs": "timestamp",
	"rum":     "timestamp",
	"spans":   "start_time",
	"metrics": "timestamp",
}

// CompactionTimeBucket is each stream's first sort key width. With hour
// buckets a busy project's row groups each spanned the hour, so a
// 15-minute search read the whole hour; 10 minutes cuts that to about two
// row groups. Metrics keep the hour: their queries filter on metric_name
// over hours, and short buckets would scatter a metric across row groups.
// Only file order changes; old files read the same.
var CompactionTimeBucket = map[string]time.Duration{
	"logs":    10 * time.Minute,
	"ai_logs": 10 * time.Minute,
	"rum":     10 * time.Minute,
	"spans":   10 * time.Minute,
	"metrics": time.Hour,
}

// copyToParquetSQL builds the COPY statement that writes query's rows to
// path with parquetCopyOptions.
func copyToParquetSQL(query, path string) string {
	return fmt.Sprintf(`COPY (%s) TO '%s' (%s, ROW_GROUP_SIZE %d)`, query, path, parquetCopyOptions, maxRowGroupRows)
}

// compactionCopySQL is copyToParquetSQL for the compactor's handle, with the
// row groups bounded in bytes too. DuckDB rejects ROW_GROUP_SIZE_BYTES unless
// preserve_insertion_order is off, which it is only on that handle, and
// ignores it for an ordered COPY on several threads (sizedCompactionCopySQL).
func compactionCopySQL(query, path string) string {
	return sizedCompactionCopySQL(query, path, compactorBaseThreads, 0)
}

// sizedCompactionCopySQL is compactionCopySQL for a sort on threads of rows
// that average rowBytes raw bytes (0: unknown).
func sizedCompactionCopySQL(query, path string, threads int, rowBytes int64) string {
	return fmt.Sprintf(`COPY (%s) TO '%s' (%s, ROW_GROUP_SIZE %d, ROW_GROUP_SIZE_BYTES '%dMB')`,
		query, path, parquetCopyOptions, rowGroupRows(threads, rowBytes), compactionRowGroupMB)
}

// rowGroupRows is the ROW_GROUP_SIZE that keeps the row groups of all threads
// together within compactionRowGroupMB. It stays at maxRowGroupRows on one
// thread, where ROW_GROUP_SIZE_BYTES does this, for rows of unknown size and
// for rows so narrow that a full row group fits.
func rowGroupRows(threads int, rowBytes int64) int64 {
	bound := compactionRowGroupMB << 20
	if threads <= 1 || rowBytes <= bound/maxRowGroupRows {
		return maxRowGroupRows
	}
	rows := bound / int64(threads) / rowBytes
	return min(max(rows/rowGroupRowStep*rowGroupRowStep, rowGroupRowStep), maxRowGroupRows)
}

// sortedSelect returns a SELECT over fromExpr ordered by the sort columns
// fromExpr has: older segments lack some, and ORDER BY a missing column fails.
// fillSeriesID computes series_id for current-version metrics rows written
// before the column existed (legacy names aren't normalized, so their hash
// wouldn't match).
func sortedSelect(db *sql.DB, stream, fromExpr string, args []any, fillSeriesID bool) (string, error) {
	query := "SELECT * FROM " + fromExpr
	wanted := CompactionSortColumns[stream]
	if len(wanted) == 0 {
		return query, nil
	}

	present, err := columnsOf(db, fromExpr, args)
	if err != nil {
		return "", err
	}
	if fillSeriesID && stream == "metrics" && present["metric_name"] && present["labels"] {
		const computed = "obzly_series_id(metric_name, labels)"
		if present["series_id"] {
			query = "SELECT * REPLACE (coalesce(series_id, " + computed + ") AS series_id) FROM " + fromExpr
		} else {
			query = "SELECT *, " + computed + " AS series_id FROM " + fromExpr
		}
		present["series_id"] = true
	}

	var orderBy []string
	if timeColumn := CompactionTimeColumn[stream]; present[timeColumn] {
		bucket := CompactionTimeBucket[stream]
		if bucket <= 0 {
			bucket = time.Hour
		}
		orderBy = append(orderBy, fmt.Sprintf(`time_bucket(INTERVAL '%d seconds', "%s"::TIMESTAMP)`,
			int64(bucket.Seconds()), timeColumn))
	}
	for _, column := range wanted {
		if present[column] {
			orderBy = append(orderBy, `"`+column+`"`)
		}
	}
	if len(orderBy) == 0 {
		return query, nil
	}
	return query + " ORDER BY " + strings.Join(orderBy, ", "), nil
}
