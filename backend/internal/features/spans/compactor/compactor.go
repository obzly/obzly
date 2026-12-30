// Package spans_compactor merges and retires the spans stream's segments,
// as logs_compactor does. There is no count/size quota: retention alone
// bounds span disk use.
package spans_compactor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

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
	// traceListsSwept is when deleteOldTraceLists last ran (Unix ns).
	traceListsSwept atomic.Int64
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
	c.deleteOldTraceLists()
	release := func() {}
	defer func() { release() }()
	for _, planned := range plan.Merges {
		group := planned.Records
		release() // the previous merge's files
		var ready bool
		release, ready, err = segments.EnsureMergeFiles(context.Background(), c.segmentRepo, c.objectStore, group)
		if err != nil {
			mergeErrs = append(mergeErrs, err)
			continue
		}
		if !ready {
			// Another replica's segment, not uploaded yet: next pass.
			continue
		}

		sampled := planned.Level == segments.LevelCold && sampling.Active()
		var where string
		var whereArgs []any
		var traceLists []string
		if sampled {
			siblings, err := c.daySiblings(projectID, dayOf(group[0]))
			if err != nil {
				return result, err
			}
			for _, record := range group {
				// Fetched just now, and sampling must see its spans. One that is
				// damaged after all fails its own merge.
				delete(unreadable, record.ID)
			}
			where, whereArgs, traceLists, err = c.samplingFilter(siblings, group, unreadable, sampling)
			if errors.Is(err, errDayChanged) {
				continue
			}
			if err != nil {
				// The group's own files are here: only a day that can't be read for
				// want of memory or disk waits longer each time.
				recordFailure := c.segmentRepo.RecordCompactionOutage
				if errors.Is(err, segments.ErrScratchFull) || errors.Is(err, errTraceList) {
					recordFailure = c.segmentRepo.RecordCompactionFailure
				}
				mergeErrs = append(mergeErrs, err, c.segmentRepo.RecordCompactionAttempt(group), recordFailure(group))
				continue
			}
		}

		if err := c.segmentRepo.LoadStats(group); err != nil {
			return result, err
		}
		if err := c.segmentRepo.RecordCompactionAttempt(group); err != nil {
			return result, fmt.Errorf("failed to record compaction attempt: %w", err)
		}
		merged, err := c.compactor.MergeSegmentsWhere(group, c.dataDir, planned.Level, where, whereArgs)
		if err != nil {
			// A damaged list would fail every retry too; they are made again.
			for _, list := range traceLists {
				_ = os.Remove(list)
			}
			// The other groups still merge; this one is retried (MaxCompactionAttempts).
			mergeErrs = append(mergeErrs, fmt.Errorf("failed to merge segment group: %w", err),
				c.segmentRepo.RecordCompactionFailure(group))
			continue
		}
		if sampled {
			inputRows := -merged.RepeatedRows // copies aren't sampled out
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

	return len(records), errors.Join(c.deleteSegmentData(records), os.RemoveAll(c.traceListDir(projectID)))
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

// dayOf is the UTC day a cold file holds: that of its earliest row.
func dayOf(record *segments.SegmentRecord) time.Time {
	return record.MinTime.UTC().Truncate(24 * time.Hour)
}
