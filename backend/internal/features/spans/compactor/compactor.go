// Package spans_compactor merges and retires the spans stream's segments,
// as logs_compactor does. There is no count/size quota: retention alone
// bounds span disk use.
package spans_compactor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"
	obzly_sampling "obzly/internal/util/sampling"

	"github.com/google/uuid"
)

const streamSpans = "spans"

type CompactionResult struct {
	MergedGroups    int
	SegmentsRemoved int
	SegmentsCreated int
}

type SpanCompactor struct {
	dataDir     string
	segmentRepo *segments.SegmentRepository
	compactor   *segments.Compactor
	// objectStore is nil unless object storage is configured (WithObjectStore).
	objectStore *segments.ObjectStore
	// publisher uploads each merge before it replaces its sources (nil
	// without object storage).
	publisher segments.Publisher
}

type Option func(*options)

type options struct {
	objectStore *segments.ObjectStore
}

// WithObjectStore makes segment deletion also remove the cold-tier copy.
func WithObjectStore(store *segments.ObjectStore) Option {
	return func(o *options) {
		o.objectStore = store
	}
}

func NewSpanCompactor(dataDir string, opts ...Option) (*SpanCompactor, error) {
	var cfg options
	for _, opt := range opts {
		opt(&cfg)
	}

	compactor, err := segments.NewCompactor(
		segments.WithSpillDir(filepath.Join(dataDir, "spill")), segments.WithSharedHandle(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create segment compactor: %w", err)
	}

	return &SpanCompactor{
		dataDir:     dataDir,
		segmentRepo: &segments.SegmentRepository{},
		compactor:   compactor,
		objectStore: cfg.objectStore,
	}, nil
}

// SetPublisher uploads each merge before it replaces its sources.
func (c *SpanCompactor) SetPublisher(publisher segments.Publisher) {
	c.publisher = publisher
}

func (c *SpanCompactor) Close() error {
	return c.compactor.Close()
}

// CompactSmallSegments merges runs of consecutive (by time) small segments
// for a project into fewer, larger ones.
func (c *SpanCompactor) CompactSmallSegments(
	projectID uuid.UUID, sampling spans_core.SpanSampling,
) (*CompactionResult, error) {
	segments.SweepDue(c.objectStore, []string{streamSpans})
	records, err := c.segmentRepo.ListCompactable(projectID, streamSpans)
	if err != nil {
		return nil, fmt.Errorf("failed to list segments: %w", err)
	}

	result := &CompactionResult{}

	now := time.Now().UTC()
	plan := segments.PlanCompaction(segments.Compactable(records, now), now)
	if err := c.segmentRepo.SetLevel(plan.Promote, segments.LevelCompacted); err != nil {
		return result, fmt.Errorf("failed to promote segments: %w", err)
	}

	var mergeErrs []error
	unreadable := map[uuid.UUID]bool{}
	for _, planned := range plan.Merges {
		group := planned.Records
		ready, err := segments.EnsureMergeFiles(context.Background(), c.segmentRepo, c.objectStore, group)
		if err != nil {
			mergeErrs = append(mergeErrs, err)
			continue
		}
		if !ready {
			// Another replica's segment, not uploaded yet: next pass.
			continue
		}

		sampled := planned.Level == segments.LevelCold && sampling.Active()
		var siblings []*segments.SegmentRecord
		if sampled {
			siblings, err = c.daySiblings(projectID, dayOf(group[0]))
			if err != nil {
				return result, err
			}
			for _, record := range group {
				// Fetched just now, and samplingFilter must see its spans. One
				// that is damaged after all fails its own merge.
				delete(unreadable, record.ID)
			}
			ready, err := c.ensureSiblings(siblings, unreadable)
			if err != nil {
				// The group's own files are here, so it isn't to blame.
				mergeErrs = append(mergeErrs, err,
					c.segmentRepo.RecordCompactionAttempt(group), c.segmentRepo.RecordCompactionOutage(group))
				continue
			}
			if !ready {
				continue
			}
		}

		if err := c.segmentRepo.LoadStats(group); err != nil {
			return result, err
		}
		if err := c.segmentRepo.RecordCompactionAttempt(group); err != nil {
			return result, fmt.Errorf("failed to record compaction attempt: %w", err)
		}
		merge := func() (*segments.Segment, error) {
			var where string
			var whereArgs []any
			if sampled {
				where, whereArgs = samplingFilter(siblings, unreadable, sampling)
			}
			return c.compactor.MergeSegmentsWhere(group, c.dataDir, planned.Level, where, whereArgs)
		}
		merged, err := merge()
		recordFailure := c.segmentRepo.RecordCompactionFailure
		if err != nil {
			found, checkErr := c.findUnreadable(siblings, group, unreadable)
			if checkErr != nil {
				err = errors.Join(err, checkErr)
				recordFailure = c.segmentRepo.RecordCompactionOutage
			} else if found {
				merged, err = merge()
			}
		}
		if err != nil {
			// The other groups still merge; this one is retried (MaxCompactionAttempts).
			mergeErrs = append(mergeErrs, fmt.Errorf("failed to merge segment group: %w", err),
				recordFailure(group))
			continue
		}
		if sampled {
			var inputRows int64
			for _, record := range group {
				inputRows += record.RowCount
			}
			telemetry.SpansSampledOut.Add(float64(max(inputRows-int64(merged.RowCount), 0)))
		}

		committed, err := segments.CommitMerge(context.Background(), c.segmentRepo, c.publisher,
			c.discardSegmentData, c.deleteSegmentData, group, segments.FromSegment(*merged))
		if errors.Is(err, segments.ErrMergeNotPublished) {
			mergeErrs = append(mergeErrs, err)
			continue
		}
		if err != nil {
			return result, err
		}
		if !committed {
			continue
		}

		result.MergedGroups++
		result.SegmentsRemoved += len(group)
		result.SegmentsCreated++
	}

	return result, errors.Join(mergeErrs...)
}

// daySiblings is every file of day, at any level: cold ones too, which the
// compaction listing leaves out.
func (c *SpanCompactor) daySiblings(projectID uuid.UUID, day time.Time) ([]*segments.SegmentRecord, error) {
	records, err := c.segmentRepo.ListSlimBetween(projectID, streamSpans, day, day.Add(24*time.Hour))
	if err != nil {
		return nil, fmt.Errorf("failed to list the day's segments: %w", err)
	}
	var siblings []*segments.SegmentRecord
	for _, record := range records {
		if dayOf(record).Equal(day) {
			siblings = append(siblings, record)
		}
	}
	return siblings, nil
}

// ensureSiblings is EnsureLocalFiles for a day's files, adding the ones that
// are gone for good to unreadable. False too when one was replaced since the
// day was listed: the next pass lists it again.
func (c *SpanCompactor) ensureSiblings(
	siblings []*segments.SegmentRecord, unreadable map[uuid.UUID]bool,
) (bool, error) {
	for _, record := range siblings {
		if unreadable[record.ID] {
			continue
		}
		ready, err := segments.EnsureLocalFiles(context.Background(), c.objectStore, []*segments.SegmentRecord{record})
		switch {
		case segments.IsNotFound(err), !ready && err == nil && c.objectStore == nil:
			if listed, err := c.segmentRepo.Exists(record); err != nil || !listed {
				return false, err
			}
			markUnreadable(record, unreadable)
		case err != nil || !ready:
			return false, err
		}
	}
	return true, nil
}

// findUnreadable adds the damaged ones among siblings, group's own aside, to
// unreadable, and reports whether there are any new. It reads the files, so
// only after a failed merge. An error when one was replaced since the day was
// listed (the legacy rewrite deletes its source at once).
func (c *SpanCompactor) findUnreadable(
	siblings, group []*segments.SegmentRecord, unreadable map[uuid.UUID]bool,
) (bool, error) {
	own := make(map[uuid.UUID]bool, len(group))
	for _, record := range group {
		own[record.ID] = true
	}
	found := false
	for _, record := range siblings {
		if own[record.ID] || unreadable[record.ID] ||
			!c.compactor.Unreadable(record, "trace_id", "status_code", "start_time", "end_time") {
			continue
		}
		listed, err := c.segmentRepo.Exists(record)
		if err != nil {
			return false, fmt.Errorf("failed to look up segment %s: %w", record.ID, err)
		}
		if !listed {
			return false, fmt.Errorf("segment %s of the day was replaced meanwhile", record.ID)
		}
		markUnreadable(record, unreadable)
		found = true
	}
	return found, nil
}

func markUnreadable(record *segments.SegmentRecord, unreadable map[uuid.UUID]bool) {
	unreadable[record.ID] = true
	logger.GetLogger().Warn("Spans segment can't be read - traces of its time are kept without sampling",
		"segmentId", record.ID, "projectId", record.ProjectID, "from", record.MinTime, "to", record.MaxTime)
}

// EnforceRetention deletes every segment for the project whose newest span
// is older than maxLifeDays. A no-op if maxLifeDays <= 0 (unlimited).
func (c *SpanCompactor) EnforceRetention(projectID uuid.UUID, maxLifeDays int) (int, error) {
	if maxLifeDays <= 0 {
		return 0, nil
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -maxLifeDays)
	return c.DeleteSegmentsOlderThan(projectID, cutoff)
}

func (c *SpanCompactor) DeleteSegmentsOlderThan(projectID uuid.UUID, cutoff time.Time) (int, error) {
	expired, err := c.segmentRepo.ListExpired(projectID, streamSpans, cutoff)
	if err != nil {
		return 0, fmt.Errorf("failed to list segments: %w", err)
	}
	if len(expired) == 0 {
		return 0, nil
	}

	return len(expired), c.deleteSegments(expired)
}

// DeleteAllForProject deletes every segment of a project being deleted.
func (c *SpanCompactor) DeleteAllForProject(projectID uuid.UUID) (int, error) {
	records, err := c.segmentRepo.DeleteByProject(projectID, streamSpans)
	if err != nil {
		return 0, fmt.Errorf("failed to delete segments: %w", err)
	}
	for _, stream := range spans_core.SpanRollupStreams {
		rollups, err := c.segmentRepo.DeleteByProject(projectID, stream)
		if err != nil {
			return 0, fmt.Errorf("failed to delete %s rollups: %w", stream, err)
		}
		if err := c.deleteSegmentData(rollups); err != nil {
			return 0, err
		}
	}

	return len(records), c.deleteSegmentData(records)
}

// deleteSegments removes catalog rows before files: a stale catalog row
// fails every query, a stale file only leaks disk.
func (c *SpanCompactor) deleteSegments(records []*segments.SegmentRecord) error {
	if err := c.segmentRepo.DeleteRecords(records); err != nil {
		return err
	}

	return c.deleteSegmentData(records)
}

// deleteSegmentData removes the files and object-storage copies of segments
// whose catalog rows are already gone, after segments.DeleteGrace: queries
// planned before the rows went may still read them.
func (c *SpanCompactor) deleteSegmentData(records []*segments.SegmentRecord) error {
	return segments.DeleteLater(c.compactor, c.objectStore, records, nil)
}

// discardSegmentData removes data no catalog row ever listed (a merge
// dropped before it replaced its sources) at once.
func (c *SpanCompactor) discardSegmentData(records []*segments.SegmentRecord) error {
	return segments.DeleteNow(context.Background(), c.compactor, c.objectStore, records, nil)
}

// MigrateLegacySegment rewrites one version 1 segment with normalized names
// (see segments.MigrateLegacySegment).
func (c *SpanCompactor) MigrateLegacySegment(ctx context.Context, record *segments.SegmentRecord) error {
	return segments.MigrateLegacySegment(ctx, c.segmentRepo, c.compactor, c.objectStore, c.dataDir, record)
}

// samplingFilter keeps a span when its trace hashes under the rate, has no
// id, or - anywhere in its day's files (siblings, every level) - has an
// error or slow span. Every merge of that day, in any pass or replica,
// decides each trace the same way, so a trace is kept or dropped whole.
// The hash (util/sampling) is the one log head sampling uses, and unlike
// DuckDB's hash() the same on every version.
//
// An unreadable sibling may hold a trace's only error, so every trace with a
// readable span overlapping its time is kept too: failing instead would keep
// the day from ever merging.
func samplingFilter(
	siblings []*segments.SegmentRecord, unreadable map[uuid.UUID]bool, sampling spans_core.SpanSampling,
) (string, []any) {
	var paths []string
	keep := "status_code = ?"
	keepArgs := []any{string(spans_core.StatusCodeError)}
	if sampling.SlowMs > 0 {
		keep += " OR date_diff('millisecond', start_time, end_time) >= ?"
		keepArgs = append(keepArgs, sampling.SlowMs)
	}
	for _, record := range siblings {
		if !unreadable[record.ID] {
			paths = append(paths, record.Path)
			continue
		}
		// The catalog's times are rounded to microseconds, start_time isn't.
		keep += " OR (greatest(start_time, end_time) >= ? AND start_time <= ?)"
		keepArgs = append(keepArgs, record.MinTime.Add(-time.Millisecond), record.MaxTime.Add(time.Millisecond))
	}
	dayFiles, dayArgs := segments.ParquetFilesExpr(paths)
	args := append([]any{obzly_sampling.Threshold(sampling.Rate)}, dayArgs...)
	return "coalesce(trace_id, '') = '' OR " + obzly_sampling.SQLBucket("trace_id") + " < ? " +
		"OR trace_id IN (SELECT trace_id FROM " + dayFiles + " WHERE " + keep + ")", append(args, keepArgs...)
}

// dayOf is the UTC day a cold file holds: that of its earliest row.
func dayOf(record *segments.SegmentRecord) time.Time {
	return record.MinTime.UTC().Truncate(24 * time.Hour)
}
