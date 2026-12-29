package segments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"github.com/marcboeker/go-duckdb/v2"
	"golang.org/x/sync/semaphore"
)

// Compactor holds the schema-agnostic mechanics of merging segment files and
// deleting them. Which segments to merge or expire is per-stream policy
// (e.g. logs/compactor.LogCompactor).
type Compactor struct {
	db *sql.DB
	// handle is this compactor's own (nil on the shared one).
	handle *Handle
	// gate admits one sorting statement, or several streaming ones, at a
	// time on db (shared by every compactor on the shared handle).
	gate *semaphore.Weighted
}

// CompactorOption adjusts a Compactor.
type CompactorOption func(*compactorOptions)

type compactorOptions struct {
	spillDir string
	shared   bool
}

// compactorMemoryLimit bounds a merge: DuckDB defaults to 80% of RAM per
// handle, and in-memory sorts of L0->L1 merges OOM-killed the worker. Past the
// limit a merge fails instead; L1MaxRawBytes keeps sorted merges inside it and
// cold merges don't sort.
const compactorMemoryLimit = "1GB"

// A compaction handle runs on one thread, so that each streaming statement
// (several run at once, see compactorGateSlots) buffers one row group while
// writing: a cold merge on 4 threads needs over 480 MB. A sorting statement,
// which runs alone on its handle and is CPU-bound, gets compactionThreads()
// for its duration; one thread left every core but one idle.
const (
	compactorBaseThreads = 1
	maxCompactorThreads  = 4
)

// compactorThreads is what sorting statements run on (SetCompactionThreads).
var compactorThreads atomic.Int64

// SetCompactionThreads sets the threads of sorting compaction statements:
// 0 is the process's CPU share (GOMAXPROCS, which follows the container's
// limit) up to maxCompactorThreads.
func SetCompactionThreads(threads int) {
	if threads <= 0 {
		threads = min(runtime.GOMAXPROCS(0), maxCompactorThreads)
	}
	compactorThreads.Store(int64(threads))
}

func compactionThreads() int {
	if threads := compactorThreads.Load(); threads > 0 {
		return int(threads)
	}
	return min(runtime.GOMAXPROCS(0), maxCompactorThreads)
}

// A sorting statement (an L1 merge, a legacy rewrite, an ordered rollup)
// sorts in memory and may need the whole limit, so it holds every slot of
// its handle's gate; a streaming one (a cold concatenation, a grouped
// rollup, which spill) holds one. On the shared handle three cleanup loops
// and the segment rewrite compact at once: their cold merges, the long
// I/O-bound ones, still overlap, but two sorts never split the limit.
const (
	compactorGateSlots = 4
	sortingWeight      = compactorGateSlots
	streamingWeight    = 1
)

// compactorHandle and compactorGate back every WithSharedHandle compactor.
var (
	compactorHandle = &sharedHandle{
		kind: "compactor", limit: compactorMemoryLimit, threads: compactorBaseThreads,
		setup: setUpCompactor,
	}
	compactorGate = semaphore.NewWeighted(compactorGateSlots)
)

// placeSegmentFile moves a finished temp file to its segment name; a
// variable so tests can stop a merge at the point a crash would.
var placeSegmentFile = os.Rename

// WithSpillDir is DuckDB's temp_directory for operators that can spill
// (default: the OS temp directory).
func WithSpillDir(dir string) CompactorOption {
	return func(o *compactorOptions) { o.spillDir = dir }
}

// WithSharedHandle merges on the process's one compactor database, capped at
// compactorMemoryLimit for all streams together, instead of a database per
// stream (4 GB on a worker).
func WithSharedHandle() CompactorOption {
	return func(o *compactorOptions) { o.shared = true }
}

func NewCompactor(opts ...CompactorOption) (*Compactor, error) {
	cfg := compactorOptions{spillDir: filepath.Join(os.TempDir(), "obzly-compaction-spill")}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.shared {
		db, err := compactorHandle.acquire(cfg.spillDir)
		if err != nil {
			return nil, fmt.Errorf("failed to open the shared compaction duckdb handle: %w", err)
		}
		return &Compactor{db: db, gate: compactorGate}, nil
	}
	// Each stream's compactor spills to its own directory (NewSpillDir).
	handle, err := OpenHandle(HandleOptions{
		Kind: "compactor", MemoryLimit: compactorMemoryLimit, SpillRoot: cfg.spillDir, Threads: compactorBaseThreads,
		Setup: setUpCompactor,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open the compaction duckdb handle: %w", err)
	}
	return &Compactor{db: handle.DB, handle: handle, gate: semaphore.NewWeighted(compactorGateSlots)}, nil
}

func setUpCompactor(db *sql.DB) error {
	if _, err := db.Exec("SET preserve_insertion_order = false"); err != nil {
		return err
	}
	return RegisterNormalizationFunctions(db)
}

func (c *Compactor) Close() error {
	if c.handle == nil {
		return compactorHandle.release()
	}
	return c.handle.Close()
}

// MergeSegments concatenates records' files into one new file under
// dataDir/<stream>/<project_id>/. All records must share ProjectID and Stream.
// Rows are sorted by CompactionSortColumns for row-group pruning only; queries
// never rely on file order.
func (c *Compactor) MergeSegments(records []*SegmentRecord, dataDir string) (*Segment, error) {
	return c.MergeSegmentsAt(records, dataDir, 0)
}

// MergeSegmentsAt merges records into one file at level (0: one above the
// inputs, at least LevelCompacted). LevelCold merges concatenate instead of
// sorting: their inputs are sorted L1 files, and a sort of 512 MB-1 GB
// would need several GB of memory.
func (c *Compactor) MergeSegmentsAt(records []*SegmentRecord, dataDir string, level int) (*Segment, error) {
	return c.MergeSegmentsWhere(records, dataDir, level, "", nil)
}

// MergeSegmentsWhere is MergeSegmentsAt keeping only the rows where holds
// (e.g. trace sampling into cold files; "" keeps all). Its arguments bind
// after the input files.
func (c *Compactor) MergeSegmentsWhere(
	records []*SegmentRecord, dataDir string, level int, where string, whereArgs []any,
) (*Segment, error) {
	if len(records) == 0 {
		return nil, errors.New("no segments to merge")
	}

	projectID := records[0].ProjectID
	stream := records[0].Stream
	paths := make([]string, len(records))
	inputStats := make([]*SegmentStats, len(records))
	var totalRows int64
	var totalRawBytes int64
	minTime, maxTime := records[0].MinTime, records[0].MaxTime
	inputLevel := LevelCompacted
	version := records[0].SchemaVersion

	for i, record := range records {
		if record.ProjectID != projectID || record.Stream != stream {
			return nil, errors.New("cannot merge segments across different projects or streams")
		}
		if record.IsLegacy() != records[0].IsLegacy() {
			return nil, errors.New("cannot merge legacy segments with current ones")
		}
		if record.slimStats {
			return nil, errors.New("segment listed with slim stats: LoadStats before merging it")
		}
		version = max(version, record.SchemaVersion)
		paths[i] = record.Path
		inputStats[i] = record.Stats
		inputLevel = max(inputLevel, record.Level)
		totalRows += record.RowCount
		totalRawBytes += record.RawSizeBytes
		if record.MinTime.Before(minTime) {
			minTime = record.MinTime
		}
		if record.MaxTime.After(maxTime) {
			maxTime = record.MaxTime
		}
	}

	segmentDir := filepath.Join(dataDir, stream, projectID.String())
	if err := os.MkdirAll(segmentDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create project segment directory: %w", err)
	}

	outputPath := filepath.Join(
		segmentDir,
		fmt.Sprintf("%d_%s.parquet", time.Now().UnixNano(), uuid.NewString()[:8]),
	)

	if level == 0 {
		level = inputLevel
	}
	fromExpr, args := ParquetFilesExpr(paths)
	query := "SELECT * FROM " + fromExpr
	_, deduplicates := DeduplicatingMerges[stream]
	sorts := deduplicates || level < LevelCold
	recount := false
	if deduplicates {
		query = fmt.Sprintf(DeduplicatingMerges[stream], fromExpr)
	} else if level < LevelCold {
		source, err := c.withoutRepeatedIDs(stream, fromExpr, args)
		if err != nil {
			return nil, err
		}
		recount = source != fromExpr
		sorted, err := sortedSelect(c.db, stream, source, args, !records[0].IsLegacy())
		if err != nil {
			return nil, err
		}
		query = sorted
	}
	if where != "" {
		query = "SELECT * FROM (" + query + ") WHERE " + where
		args = append(append([]any{}, args...), whereArgs...)
	}
	if err := c.copyToSegment(query, args, outputPath, sorts, averageRowBytes(totalRawBytes, totalRows)); err != nil {
		return nil, fmt.Errorf("failed to merge %d segments from %s: %w", len(records), records[0].ID, err)
	}

	fileInfo, err := os.Stat(outputPath)
	if err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("failed to stat merged segment: %w", err)
	}
	if deduplicates || recount || where != "" {
		if err := c.db.QueryRow("SELECT count(*) FROM read_parquet(?)", outputPath).Scan(&totalRows); err != nil {
			_ = os.Remove(outputPath)
			return nil, fmt.Errorf("failed to count merged segment rows: %w", err)
		}
	}

	return &Segment{
		Path:          outputPath,
		ProjectID:     projectID,
		Stream:        stream,
		RowCount:      int(totalRows),
		SizeBytes:     fileInfo.Size(),
		RawSizeBytes:  totalRawBytes,
		MinTime:       minTime,
		MaxTime:       maxTime,
		CreatedAt:     time.Now().UTC(),
		SchemaVersion: version,
		Stats:         mergeStats(stream, inputStats),
		Level:         level,
	}, nil
}

// RewriteLegacySegment copies a version 1 segment (read from sourcePath,
// which may be a downloaded copy) to a new current-version file with names
// normalized - the same rewrite queries apply on read.
func (c *Compactor) RewriteLegacySegment(record *SegmentRecord, sourcePath, dataDir string) (*Segment, error) {
	segmentDir := filepath.Join(dataDir, record.Stream, record.ProjectID.String())
	if err := os.MkdirAll(segmentDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create project segment directory: %w", err)
	}
	outputPath := filepath.Join(
		segmentDir,
		fmt.Sprintf("%d_%s.parquet", time.Now().UnixNano(), uuid.NewString()[:8]),
	)

	fromExpr, args := SourceExpr(record.Stream, []ResolvedFile{{Path: sourcePath, Legacy: true}})
	query, err := sortedSelect(c.db, record.Stream, fromExpr, args, true)
	if err != nil {
		return nil, err
	}
	rowBytes := averageRowBytes(record.RawSizeBytes, record.RowCount)
	if err := c.copyToSegment(query, args, outputPath, true, rowBytes); err != nil {
		return nil, fmt.Errorf("failed to rewrite segment: %w", err)
	}

	fileInfo, err := os.Stat(outputPath)
	if err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("failed to stat rewritten segment: %w", err)
	}
	stats, err := computeStats(c.db, record.Stream, "read_parquet(?)", []any{outputPath})
	if err != nil {
		_ = os.Remove(outputPath)
		return nil, err
	}
	return &Segment{
		Path: outputPath, ProjectID: record.ProjectID, Stream: record.Stream,
		RowCount: int(record.RowCount), SizeBytes: fileInfo.Size(), RawSizeBytes: record.RawSizeBytes,
		MinTime: record.MinTime, MaxTime: record.MaxTime, CreatedAt: time.Now().UTC(),
		SchemaVersion: CurrentSchemaVersion, Stats: stats, Level: record.Level,
	}, nil
}

// DeleteSegmentFiles removes the segments' local files; an already-missing
// file is not an error. Callers remove the catalog rows (DeleteByIDs).
func (c *Compactor) DeleteSegmentFiles(records []*SegmentRecord) error {
	for _, record := range records {
		if err := os.Remove(record.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete segment file %s: %w", record.Path, err)
		}
		_ = os.Remove(BloomPath(record.Path))
		_ = os.Remove(TraceBloomPath(record.Path))
	}
	return nil
}

// copyToSegment writes query's rows to a temp file beside outputPath and
// renames it into place, as Writer.writeSegment does: a crash mid-COPY
// leaves only a ".parquet.tmp" (swept by CleanupStaleTempFiles), never a
// truncated file under a segment's name. A failed merge is retried
// (MaxCompactionAttempts), so the temp file is removed on failure. rowBytes is
// the average raw row, 0 when unknown: it sizes the row groups of a sort.
func (c *Compactor) copyToSegment(query string, args []any, outputPath string, sorts bool, rowBytes int64) error {
	tempPath := outputPath + ".tmp"
	statement := func(threads int) string { return sizedCompactionCopySQL(query, tempPath, threads, rowBytes) }
	if err := c.execGatedOn(sorts, statement, args...); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := placeSegmentFile(tempPath, outputPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("failed to finalize segment file: %w", err)
	}
	return nil
}

// CopyQuery writes query's rows to a Parquet file at path, whole or not at
// all, also when another pass writes the same one.
func (c *Compactor) CopyQuery(query string, args []any, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	own := strings.TrimSuffix(path, ".parquet") + "_" + uuid.NewString()[:8] + ".parquet"
	if err := c.copyToSegment(query, args, own, false, 0); err != nil {
		return err
	}
	if err := os.Rename(own, path); err != nil {
		_ = os.Remove(own)
		return err
	}
	return nil
}

// Unreadable reports whether reading columns of record's local file fails: a
// damaged file, not a statement that ran out of memory or was cancelled.
func (c *Compactor) Unreadable(record *SegmentRecord, columns ...string) bool {
	if err := c.gate.Acquire(context.Background(), streamingWeight); err != nil {
		return false
	}
	defer c.gate.Release(streamingWeight)
	// The hash makes DuckDB read every value; a count needs only the footer.
	var hash sql.NullString
	err := c.db.QueryRow("SELECT bit_xor(hash("+strings.Join(columns, ", ")+"))::VARCHAR FROM read_parquet(?)",
		record.Path).Scan(&hash)
	var duckErr *duckdb.Error
	if isOutOfMemory(err) || (errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeInterrupt) {
		return false
	}
	return err != nil
}

func isOutOfMemory(err error) bool {
	var duckErr *duckdb.Error
	return errors.As(err, &duckErr) && duckErr.Type == duckdb.ErrorTypeOutOfMemory
}

// withoutRepeatedIDs is fromExpr keeping one row per CompactionUniqueColumn
// value, or fromExpr itself when no id repeats. The check reads only the id
// column, so a merge without repeats (nearly all) costs little more.
func (c *Compactor) withoutRepeatedIDs(stream, fromExpr string, args []any) (string, error) {
	column := CompactionUniqueColumn[stream]
	if column == "" {
		return fromExpr, nil
	}
	present, err := columnsOf(c.db, fromExpr, args)
	if err != nil {
		return "", err
	}
	if !present[column] {
		return fromExpr, nil
	}
	if err := c.gate.Acquire(context.Background(), streamingWeight); err != nil {
		return "", err
	}
	var repeated int64
	query := `SELECT count("` + column + `") - count(DISTINCT "` + column + `") FROM ` + fromExpr
	err = c.db.QueryRow(query, args...).Scan(&repeated)
	c.gate.Release(streamingWeight)
	if err != nil {
		return "", fmt.Errorf("failed to check merge for repeated ids: %w", err)
	}
	if repeated == 0 {
		return fromExpr, nil
	}
	telemetry.CompactionRepeatedRows.WithLabelValues(stream).Add(float64(repeated))
	return `(SELECT * FROM ` + fromExpr + ` QUALIFY "` + column + `" IS NULL OR row_number() OVER (PARTITION BY "` +
		column + `") = 1)`, nil
}

// averageRowBytes is 0 (unknown) for segments recorded without a raw size.
func averageRowBytes(rawBytes, rows int64) int64 {
	if rows <= 0 {
		return 0
	}
	return rawBytes / rows
}

// execGated is execGatedOn for a statement that is the same on any threads.
func (c *Compactor) execGated(sorts bool, statement string, args ...any) error {
	return c.execGatedOn(sorts, func(int) string { return statement }, args...)
}

// execGatedOn runs a COPY that reads or writes whole segments once the gate
// admits it (see sortingWeight); statement returns it for the threads it runs
// on. On several, DuckDB writes ordered rows in batches that ignore
// ROW_GROUP_SIZE_BYTES, holding a few whole row groups: with full ones of
// 262,144 rows, merges of ~1 KB logs ran out of memory every time, so
// copyToSegment sizes them by the average row (rowGroupRows). A sorting
// statement that still runs out (callers that don't know their rows, rows far
// from the average) runs again on one thread, which needs a fraction of it.
func (c *Compactor) execGatedOn(sorts bool, statement func(threads int) string, args ...any) error {
	weight := int64(streamingWeight)
	if sorts {
		weight = sortingWeight
	}
	if err := c.gate.Acquire(context.Background(), weight); err != nil {
		return err
	}
	defer c.gate.Release(weight)
	if threads := compactionThreads(); sorts && threads != compactorBaseThreads {
		err := c.execOnThreads(threads, statement(threads), args...)
		if !isOutOfMemory(err) {
			return err
		}
		logger.GetLogger().Info("compaction ran out of memory, trying again on one thread", "threads", threads)
	}
	_, err := c.db.Exec(statement(compactorBaseThreads), args...)
	return err
}

// execOnThreads needs every slot of the gate: threads are database-wide in
// DuckDB, so statement has to be the only one they apply to.
func (c *Compactor) execOnThreads(threads int, statement string, args ...any) error {
	if _, err := c.db.Exec(fmt.Sprintf("SET threads = %d", threads)); err != nil {
		return fmt.Errorf("failed to set compaction threads: %w", err)
	}
	defer func() { _, _ = c.db.Exec(fmt.Sprintf("SET threads = %d", compactorBaseThreads)) }()
	_, err := c.db.Exec(statement, args...)
	return err
}
