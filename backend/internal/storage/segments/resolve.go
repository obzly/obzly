package segments

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// ErrNotUploadedYet: the segment is on the disk of the replica that wrote it
// and hasn't reached object storage yet.
var ErrNotUploadedYet = errors.New("not uploaded yet by the replica that wrote it")

// ErrStaleSegments: a segment a query was planned with has since left the
// catalog (merged away, retired) and its data is gone, so the answer would
// silently miss its rows. Planning again finds what replaced it.
var ErrStaleSegments = errors.New("segments were replaced after the query was planned")

// errFileMissing: neither a local file nor an object holds the segment.
var errFileMissing = errors.New("segment file is missing")

// SegmentCatalog tells which segments the catalog still lists.
type SegmentCatalog interface {
	Listed(records []*SegmentRecord) (map[uuid.UUID]bool, error)
}

// resolveConcurrency: cold segments are fetched this many at a time. One by
// one, a week of them on a freshly started pod outlasted a 30 s query.
const resolveConcurrency = 8

const (
	// maxDetachedFetches: fetches a cancelled query leaves running so they
	// land in the cache, process-wide; past it a cancelled fetch stops.
	// A query that timed out on cold segments timed out again on every
	// retry when its downloads died with it.
	maxDetachedFetches = 16
	// detachedFetchTimeout bounds a fetch once its query has gone.
	detachedFetchTimeout = 2 * time.Minute
)

var detachedFetches = make(chan struct{}, maxDetachedFetches)

// downloadLocks serializes whole-file downloads of one cache path, so a
// retry waits for the download already running instead of starting another.
var downloadLocks sync.Map // path -> *sync.Mutex

// ResolveFiles maps each record to a locally readable file, downloading cold
// segments from store (nil for local-disk-only) into cacheDir.
//
// An unresolvable record is skipped rather than failing the query: the
// catalog can still reference a segment that is gone (an interrupted delete,
// a restored data directory), and losing its rows beats failing every query.
func ResolveFiles(ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord) []ResolvedFile {
	files, _ := ResolveFilesReading(ctx, store, cacheDir, records, nil)
	return files
}

// ResolveFilesReading is ResolveFiles for a query reading only columns (nil:
// all); a large cold segment is fetched column by column (partial.go).
// ErrScratchFull fails it: those rows are there, for a narrower query. So does
// any segment that can't be fetched when the query must not miss rows (TailRead).
func ResolveFilesReading(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, columns []string,
) ([]ResolvedFile, error) {
	files, failed := resolveFiles(ctx, store, cacheDir, records, columns)
	for _, failure := range failed {
		if errors.Is(failure.err, ErrScratchFull) {
			return nil, ErrScratchFull
		}
		if TailReadOf(ctx) != nil && !errors.Is(failure.err, ErrNotUploadedYet) &&
			!errors.Is(failure.err, errFileMissing) {
			return nil, fmt.Errorf("segment %s: %w", failure.record.ID, failure.err)
		}
	}
	for _, failure := range failed {
		logSkipped(failure)
	}
	return files, nil
}

// ResolveFilesChecked is ResolveFilesReading for a query fragment, which
// must not lose rows without saying so: a segment the catalog no longer
// lists returns ErrStaleSegments, and any other fetch failure an error, so
// the fragment is retried. Only a segment the catalog still lists whose
// file is gone everywhere (lost; reconcile retires it) is skipped, as is
// one not uploaded yet. A nil catalog counts every segment as listed.
func ResolveFilesChecked(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, columns []string,
	catalog SegmentCatalog,
) ([]ResolvedFile, error) {
	files, failed := resolveFiles(ctx, store, cacheDir, records, columns)
	var missing []*SegmentRecord
	for _, failure := range failed {
		switch {
		case errors.Is(failure.err, ErrNotUploadedYet):
			logSkipped(failure)
		case errors.Is(failure.err, errFileMissing):
			missing = append(missing, failure.record)
		default:
			return nil, fmt.Errorf("segment %s: %w", failure.record.ID, failure.err)
		}
	}
	listed := map[uuid.UUID]bool{}
	if len(missing) > 0 && catalog == nil {
		for _, record := range missing {
			listed[record.ID] = true
		}
	} else if len(missing) > 0 {
		var err error
		if listed, err = catalog.Listed(missing); err != nil {
			return nil, fmt.Errorf("failed to check the catalog for missing segments: %w", err)
		}
	}
	stale := 0
	for _, failure := range failed {
		if !errors.Is(failure.err, errFileMissing) {
			continue
		}
		if listed[failure.record.ID] {
			logSkipped(failure)
		} else {
			stale++
		}
	}
	if stale > 0 {
		return nil, fmt.Errorf("%d of %d: %w", stale, len(records), ErrStaleSegments)
	}
	return files, nil
}

// resolveFailure is a record that couldn't be made readable.
type resolveFailure struct {
	record *SegmentRecord
	err    error
}

// resolveFiles resolves records concurrently: the readable files, in
// record order, and the records that failed. Nothing fails once ctx has
// ended (the caller checks it).
func resolveFiles(
	ctx context.Context, store *ObjectStore, cacheDir string, records []*SegmentRecord, columns []string,
) ([]ResolvedFile, []resolveFailure) {
	if len(records) > 0 {
		telemetry.QuerySegmentsPerRequest.WithLabelValues(records[0].Stream).Observe(float64(len(records)))
	}

	type resolved struct {
		path, source string
		err          error
	}
	results := make([]resolved, len(records))
	hold := holdUntilDone(ctx)
	var wg sync.WaitGroup
	slots := make(chan struct{}, resolveConcurrency)
	for i, record := range records {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			// Held before fetching: a file downloaded for this query must not
			// be evicted by a sibling download before the query holds it, nor
			// a local copy between finding it and reading it.
			hold(record.Path)
			hold(wholeCachePath(cacheDir, record))
			hold(partialCachePath(cacheDir, record))
			path, source, err := resolveDetached(ctx, func(fetchCtx context.Context) (string, string, error) {
				return resolveFileReading(fetchCtx, store, cacheDir, record, columns)
			})
			if err == nil {
				hold(path)
			}
			results[i] = resolved{path, source, err}
		}()
	}
	wg.Wait()

	files := make([]ResolvedFile, 0, len(records))
	var failed []resolveFailure
	for i, record := range records {
		path, source, err := results[i].path, results[i].source, results[i].err
		if err != nil && ctx.Err() != nil {
			// The query is over (its caller checks ctx); nothing is unreadable.
			continue
		}
		telemetry.QuerySegmentReads.WithLabelValues(record.Stream, source).Inc()
		if err != nil {
			failed = append(failed, resolveFailure{record, err})
			continue
		}
		telemetry.QueryScannedBytes.WithLabelValues(record.Stream).Add(float64(record.SizeBytes))
		files = append(files, ResolvedFile{Path: path, Legacy: record.IsLegacy()})
	}
	return files, failed
}

func logSkipped(failure resolveFailure) {
	record := failure.record
	if errors.Is(failure.err, ErrNotUploadedYet) {
		// Expected for a few seconds after another replica writes a
		// segment; AppendTail serves its rows from JetStream meanwhile.
		logger.GetLogger().Debug("skipping a segment not uploaded yet",
			"stream", record.Stream, "segmentId", record.ID, "projectId", record.ProjectID)
		return
	}
	logger.GetLogger().Error(
		"skipping unreadable segment",
		"stream", record.Stream, "segmentId", record.ID, "projectId", record.ProjectID, "error", failure.err,
	)
}

// EnsureLocalFiles puts every record's file at its catalog path (the same on
// every replica), downloading ones another replica uploaded. False when one
// is neither local nor uploaded yet, so the caller skips it this pass.
//
// Under a scratch limit it is also false when they don't fit: past the limit
// the pod is evicted, with every other merge. The caller holds the files while
// it reads them (HoldLocalFiles).
func EnsureLocalFiles(ctx context.Context, store *ObjectStore, records []*SegmentRecord) (bool, error) {
	release, ready, err := ensureLocalFiles(ctx, store, records, 0)
	release()
	return ready, err
}

// ensureLocalFiles is EnsureLocalFiles with room for output more bytes, kept
// until release is called.
func ensureLocalFiles(
	ctx context.Context, store *ObjectStore, records []*SegmentRecord, output int64,
) (release func(), ready bool, err error) {
	defer HoldLocalFiles(records...)()
	var missing []*SegmentRecord
	var bytes int64
	for _, record := range records {
		if fileExists(record.Path) {
			continue
		}
		if store == nil || record.ObjectKey == "" {
			return func() {}, false, nil
		}
		missing = append(missing, record)
		bytes += record.SizeBytes
	}
	releaseOutput, fits := makeRoomForSegments(ctx, output)
	if !fits {
		return releaseOutput, false, nil
	}
	downloaded, fits := makeRoomForSegments(ctx, bytes)
	defer downloaded()
	if !fits {
		releaseOutput()
		return releaseOutput, false, nil
	}
	for _, record := range missing {
		// Download is not atomic; the rename keeps a partial file from
		// passing for the segment. CleanupStaleTempFiles sweeps leftovers.
		tempPath := record.Path + ".tmp"
		if err := store.DownloadSized(ctx, record.ObjectKey, tempPath, record.SizeBytes); err != nil {
			_ = os.Remove(tempPath)
			releaseOutput()
			return releaseOutput, false, fmt.Errorf("failed to download segment %s: %w", record.ID, err)
		}
		if err := os.Rename(tempPath, record.Path); err != nil {
			_ = os.Remove(tempPath)
			releaseOutput()
			return releaseOutput, false, fmt.Errorf("failed to place downloaded segment %s: %w", record.ID, err)
		}
	}
	useLocalSegments(records)
	return releaseOutput, true, nil
}

// resolveFileReading is resolveFile, fetching a large cold segment column
// by column when columns are few (partial.go).
func resolveFileReading(
	ctx context.Context, store *ObjectStore, cacheDir string, record *SegmentRecord, columns []string,
) (string, string, error) {
	if columns != nil && store != nil && record.ObjectKey != "" {
		if _, err := os.Stat(record.Path); err != nil {
			whole := wholeCachePath(cacheDir, record)
			if info, err := os.Stat(whole); err != nil || (record.SizeBytes > 0 && info.Size() != record.SizeBytes) {
				path, err := resolvePartial(ctx, store, cacheDir, record, columns)
				if err == nil {
					return path, telemetry.SourcePartial, nil
				}
				if errors.Is(err, ErrScratchFull) {
					return "", telemetry.SourceMissing, err
				}
				if !errors.Is(err, errWholeFile) {
					logger.GetLogger().Warn("column-only read failed - downloading the segment whole",
						"segmentId", record.ID, "error", err)
				}
			}
		}
	}
	return resolveFile(ctx, store, cacheDir, record)
}

func resolveFile(
	ctx context.Context,
	store *ObjectStore,
	cacheDir string,
	record *SegmentRecord,
) (string, string, error) {
	if _, err := os.Stat(record.Path); err == nil {
		return record.Path, telemetry.SourceLocal, nil
	}

	if store == nil {
		return "", telemetry.SourceMissing, fmt.Errorf(
			"segment %s is not on local disk and no object storage is configured to fetch it from: %w",
			record.ID, errFileMissing,
		)
	}
	if record.ObjectKey == "" {
		return "", telemetry.SourcePending, fmt.Errorf("segment %s: %w", record.ID, ErrNotUploadedYet)
	}

	cachePath := wholeCachePath(cacheDir, record)
	lock, _ := downloadLocks.LoadOrStore(cachePath, &sync.Mutex{})
	mutex, _ := lock.(*sync.Mutex)
	mutex.Lock()
	defer mutex.Unlock()
	defer holdWhile(cachePath)()
	if info, err := os.Stat(cachePath); err == nil {
		if record.SizeBytes <= 0 || info.Size() == record.SizeBytes {
			// mtime is the cache's recency (EvictColdCache): a file read
			// now must not be the first evicted while the query opens it.
			now := time.Now()
			_ = os.Chtimes(cachePath, now, now)
			noteCacheUse(cacheDir, cachePath, now)
			return cachePath, telemetry.SourceCache, nil
		}
		// A copy cut short by a restart mid-download fails every query; refetch it.
		logger.GetLogger().Warn("replacing cached segment of the wrong size",
			"segmentId", record.ID, "size", info.Size(), "want", record.SizeBytes)
		_ = os.Remove(cachePath)
	}

	done, err := makeRoom(cacheDir, record.SizeBytes)
	if err != nil {
		return "", telemetry.SourceMissing, err
	}
	defer done()
	if err := store.DownloadSized(ctx, record.ObjectKey, cachePath, record.SizeBytes); err != nil {
		if IsNotFound(err) {
			err = fmt.Errorf("%w: %w", errFileMissing, err)
		}
		return "", telemetry.SourceMissing, fmt.Errorf(
			"failed to download segment %s from object storage: %w", record.ID, err,
		)
	}
	noteCacheWrite(cacheDir, cachePath, time.Now())

	return cachePath, telemetry.SourceObjectStore, nil
}

// resolveDetached runs fetch so that it outlives ctx: when ctx ends first
// the caller gets ctx's error at once, and fetch keeps going into the cache
// (up to detachedFetchTimeout) if a detached slot is free, else it stops.
// Nothing new starts once ctx has ended.
func resolveDetached(
	ctx context.Context, fetch func(context.Context) (string, string, error),
) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", telemetry.SourceMissing, err
	}
	fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), detachedFetchTimeout)
	type result struct {
		path, source string
		err          error
	}
	done := make(chan result, 1)
	go func() {
		path, source, err := fetch(fetchCtx)
		done <- result{path, source, err}
	}()
	select {
	case r := <-done:
		cancel()
		return r.path, r.source, r.err
	case <-ctx.Done():
	}
	select {
	case detachedFetches <- struct{}{}:
		go func() {
			<-done
			cancel()
			<-detachedFetches
		}()
	default:
		cancel()
	}
	return "", telemetry.SourceMissing, ctx.Err()
}

// wholeCachePath is where record's whole file is cached.
func wholeCachePath(cacheDir string, record *SegmentRecord) string {
	return filepath.Join(cacheDir, record.Stream, record.ProjectID.String(), record.ID.String()+".parquet")
}

// partialCachePath is where record's column-only file is cached.
func partialCachePath(cacheDir string, record *SegmentRecord) string {
	return filepath.Join(cacheDir, record.Stream, record.ProjectID.String(), record.ID.String()+partialSuffix)
}
