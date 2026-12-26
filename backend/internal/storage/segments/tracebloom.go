package segments

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"obzly/internal/util/logger"
)

// FilterBackfillBatch: segments given a filter per reconcile pass (every 10
// minutes), at most; FilterBackfillTimeout bounds the pass (a large cold file
// takes about a minute).
const (
	FilterBackfillBatch   = 20
	FilterBackfillTimeout = 5 * time.Minute
)

// UploadTraceBloom builds the trace filter of record's file at path and
// uploads it as key+TraceBloomSuffix, before the segment itself, so a
// segment recorded with one never lacks it. It returns the flag to record:
// true when uploaded, false when the file has too many trace ids for one,
// nil when the stream keeps none or it failed (the backfill retries; lookups
// read the segment meanwhile).
func UploadTraceBloom(
	ctx context.Context, blooms *TokenBlooms, store *ObjectStore, record *SegmentRecord, path, key string,
	timeout time.Duration,
) *bool {
	if blooms == nil || store == nil {
		return nil
	}
	built, err := blooms.BuildTraces(ctx, record.Stream, path)
	switch {
	case errors.Is(err, ErrTooManyTraceIDs):
		return new(false)
	case err != nil:
		logger.GetLogger().Warn("Failed to build a segment's trace filter - trace lookups will read it",
			"segmentId", record.ID, "error", err)
		return nil
	case !built:
		return nil
	}
	uploadCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := store.Upload(uploadCtx, key+TraceBloomSuffix, TraceBloomPath(path)); err != nil {
		logger.GetLogger().Warn("Failed to upload a segment's trace filter - trace lookups will read it",
			"segmentId", record.ID, "error", err)
		return nil
	}
	return new(true)
}

// SetTraceBloom records present (UploadTraceBloom's result) in record's
// stats, a copy: for a segment whose catalog row is written after.
func SetTraceBloom(record *SegmentRecord, present *bool) {
	if present == nil {
		return
	}
	stats := SegmentStats{}
	if record.Stats != nil {
		stats = *record.Stats
	}
	stats.TraceBloom = present
	record.Stats = &stats
}

// SaveTraceBloom records present in record's catalog row (and in record).
func (r *SegmentRepository) SaveTraceBloom(record *SegmentRecord, present *bool) {
	if present == nil {
		return
	}
	if err := setStatsFlag(record, "trace_bloom", *present); err == nil {
		SetTraceBloom(record, present)
	}
}

// BackfillTraceBlooms gives up to limit uploaded segments of stream without
// a trace filter one, newest first: those from before trace filters, and
// first-level flushes promoted without a rewrite. A file not on local disk
// is fetched into workDir for its trace id column only (FetchColumns). A
// segment it can't do is marked without one, so it isn't retried every
// pass. Returns how many got one.
func BackfillTraceBlooms(
	ctx context.Context, blooms *TokenBlooms, store *ObjectStore, stream string, limit int, workDir string,
	timeout time.Duration,
) (int, error) {
	if _, ok := TraceBloomColumns[stream]; !ok || blooms == nil || store == nil {
		return 0, nil
	}
	repo := &SegmentRepository{}
	records, err := repo.ListUploadedWithoutTraceBloom(stream, limit)
	if err != nil {
		return 0, fmt.Errorf("failed to list segments without trace filters: %w", err)
	}
	done := 0
	for _, record := range records {
		if ctx.Err() != nil {
			break
		}
		present, err := backfillTraceBloom(ctx, blooms, store, record, workDir, timeout)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrScratchFull) {
				break // out of time or room: the next pass retries it
			}
			logger.GetLogger().Warn("Failed to backfill a segment's trace filter - trace lookups will read it",
				"segmentId", record.ID, "error", err)
		}
		if err := setStatsFlag(record, "trace_bloom", present); err != nil {
			return done, err
		}
		if present {
			done++
		}
	}
	return done, nil
}

func backfillTraceBloom(
	ctx context.Context, blooms *TokenBlooms, store *ObjectStore, record *SegmentRecord, workDir string,
	timeout time.Duration,
) (bool, error) {
	defer HoldLocalFiles(record)()
	path := record.Path
	if !fileExists(path) {
		path = filepath.Join(workDir, record.ID.String()+".parquet")
		defer func() { _ = os.Remove(path) }()
		fetchCtx, cancel := context.WithTimeout(ctx, TransferTimeout(record.SizeBytes))
		defer cancel()
		if err := FetchColumns(fetchCtx, store, record, []string{TraceBloomColumns[record.Stream]}, path); err != nil {
			return false, err
		}
	}
	defer func() {
		if path != record.Path {
			_ = os.Remove(TraceBloomPath(path))
		}
	}()
	built, err := blooms.BuildTraces(ctx, record.Stream, path)
	if errors.Is(err, ErrTooManyTraceIDs) {
		return false, nil
	}
	if err != nil || !built {
		return false, err
	}
	uploadCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := store.Upload(uploadCtx, record.ObjectKey+TraceBloomSuffix, TraceBloomPath(path)); err != nil {
		return false, err
	}
	return true, nil
}
