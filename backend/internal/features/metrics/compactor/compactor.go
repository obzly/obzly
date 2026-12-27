// Package metrics_compactor is the metrics stream's maintenance path
// (compaction, rollups, retention), mirroring spans_compactor.
package metrics_compactor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

// streams: samples and their series, compacted, expired and deleted alike.
var streams = []string{"metrics", "metrics_series"}

// allStreams adds the rollups and partials, which are expired and deleted
// but never merged: each stays tied to the segment it was built from.
var allStreams = []string{
	"metrics",
	"metrics_series",
	"metrics_5m",
	"metrics_1h",
	segments.MetricPartialsStream,
	segments.MetricPartials1mStream,
}

// rollupBudget: cold segments rolled up per project per pass (each is up to
// L2MaxBytes; the backlog of existing ones drains over passes).
const rollupBudget = 1

type CompactionResult struct {
	MergedGroups    int
	SegmentsRemoved int
	SegmentsCreated int
}

type MetricCompactor struct {
	dataDir     string
	segmentRepo *segments.SegmentRepository
	compactor   *segments.Compactor
	// objectStore is nil unless object storage is configured (WithObjectStore).
	objectStore *segments.ObjectStore
	// publisher uploads each merge before it replaces its sources (nil
	// without object storage).
	publisher segments.Publisher
	// foldRetries: per project, the periods whose partials failed.
	foldRetries sync.Map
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

func NewMetricCompactor(dataDir string, opts ...Option) (*MetricCompactor, error) {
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

	return &MetricCompactor{
		dataDir:     dataDir,
		segmentRepo: &segments.SegmentRepository{},
		compactor:   compactor,
		objectStore: cfg.objectStore,
	}, nil
}

// SetPublisher uploads each merge before it replaces its sources.
func (c *MetricCompactor) SetPublisher(publisher segments.Publisher) {
	c.publisher = publisher
}

func (c *MetricCompactor) Close() error {
	return c.compactor.Close()
}

// CompactSmallSegments merges runs of consecutive (by time) small segments
// into fewer, larger ones, then builds missing rollups and partials.
func (c *MetricCompactor) CompactSmallSegments(projectID uuid.UUID) (*CompactionResult, error) {
	segments.SweepDue(c.objectStore, allStreams)
	result := &CompactionResult{}
	var errs []error
	for _, stream := range streams {
		// A failed merge holds up neither the other stream nor the rollups.
		errs = append(errs, c.compactStream(projectID, stream, result))
	}
	// One listing (after the merges) serves both.
	records, err := c.segmentRepo.ListSlim(projectID, "metrics")
	if err != nil {
		return result, errors.Join(append(errs, fmt.Errorf("failed to list segments: %w", err))...)
	}
	return result, errors.Join(append(errs,
		c.rollupColdSegments(projectID, records), c.buildPartials(projectID, records))...)
}

// RollupColdSegments builds the 5m and 1h rollups of cold (L2) metrics
// segments that lack them, up to rollupBudget segments a pass. A cold
// segment is final, so its rollups never go stale; a missing one is built
// on a later pass.
func (c *MetricCompactor) RollupColdSegments(projectID uuid.UUID) error {
	records, err := c.segmentRepo.ListSlim(projectID, "metrics")
	if err != nil {
		return fmt.Errorf("failed to list segments: %w", err)
	}
	return c.rollupColdSegments(projectID, records)
}

func (c *MetricCompactor) rollupColdSegments(projectID uuid.UUID, records []*segments.SegmentRecord) error {
	built, err := c.rollupsBySource(projectID)
	if err != nil {
		return err
	}
	if err := c.deleteOrphanRollups(records, built); err != nil {
		return err
	}

	var lacking []*segments.SegmentRecord
	for _, record := range records {
		if record.Level == segments.LevelCold && len(missingRollups(built, record)) > 0 {
			lacking = append(lacking, record)
		}
	}
	var errs []error
	done := 0
	// One that keeps failing waits (Compactable), so the others get their turn.
	for _, record := range segments.Compactable(lacking, time.Now().UTC()) {
		if done >= rollupBudget {
			break
		}
		err := c.rollUp(record, missingRollups(built, record))
		if errors.Is(err, errNotReadable) {
			continue
		}
		done++
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// AgeOut retires raw samples older than rawBefore, 1-minute partials past
// METRICS_PARTIALS_1M_DAYS, and rollups and the series stream older than
// rollupsBefore (the same time for no aging). A raw segment aging out gets its
// rollups first, marked aged so queries read them as the only data for that
// time. It is kept until it has them, and tried again as merges are
// (MaxCompactionAttempts).
func (c *MetricCompactor) AgeOut(projectID uuid.UUID, rawBefore, rollupsBefore time.Time) (int, error) {
	if rollupsBefore.After(rawBefore) {
		rollupsBefore = rawBefore
	}
	partials1mBefore := segments.MetricPartials1mCutoff(time.Now().UTC())
	var expired, aging []*segments.SegmentRecord
	for _, stream := range allStreams {
		// Only rows the switch below can pick: the newest bound it uses
		// for stream.
		before := rollupsBefore
		if stream == "metrics" || isPartials(stream) {
			before = rawBefore
		}
		if stream == segments.MetricPartials1mStream {
			before = latest(before, partials1mBefore.Add(time.Microsecond))
		}
		records, err := c.segmentRepo.ListExpired(projectID, stream, before)
		if err != nil {
			return 0, fmt.Errorf("failed to list segments: %w", err)
		}
		for _, record := range records {
			switch {
			case record.MaxTime.Before(rollupsBefore),
				isPartials(stream) && record.MaxTime.Before(rawBefore),
				stream == segments.MetricPartials1mStream && !record.MaxTime.After(partials1mBefore):
				expired = append(expired, record)
			case stream == "metrics" && record.MaxTime.Before(rawBefore):
				aging = append(aging, record)
			}
		}
	}

	var errs []error
	if len(aging) > 0 {
		built, err := c.rollupsBySource(projectID)
		if err != nil {
			return 0, err
		}
		var aged []string
		var lacking, rolledUp []*segments.SegmentRecord
		for _, record := range aging {
			if len(missingRollups(built, record)) > 0 {
				lacking = append(lacking, record)
			} else {
				rolledUp = append(rolledUp, record)
			}
		}
		for _, record := range segments.Compactable(lacking, time.Now().UTC()) {
			if err := c.rollUp(record, missingRollups(built, record)); err != nil {
				errs = append(errs, fmt.Errorf("segment %s kept until its rollups exist: %w", record.ID, err))
				continue
			}
			rolledUp = append(rolledUp, record)
		}
		for _, record := range rolledUp {
			aged = append(aged, record.ID.String())
			expired = append(expired, record)
		}
		if err := c.segmentRepo.MarkRollupsAged(projectID, aged); err != nil {
			return 0, fmt.Errorf("failed to mark rollups aged: %w", err)
		}
	}
	if len(expired) > 0 {
		errs = append(errs, c.deleteSegments(expired))
	}
	return len(expired), errors.Join(errs...)
}

// errNotReadable: a segment neither on this disk nor uploaded yet (another
// replica wrote it); its rollups wait for the upload.
var errNotReadable = errors.New("neither local nor uploaded yet")

// rollupsBySource: per rollup stream, the source ids that have a rollup.
func (c *MetricCompactor) rollupsBySource(projectID uuid.UUID) (map[string]map[string]*segments.SegmentRecord, error) {
	built := map[string]map[string]*segments.SegmentRecord{}
	for stream := range segments.RollupStreams {
		rollups, err := c.segmentRepo.ListSlim(projectID, stream)
		if err != nil {
			return nil, fmt.Errorf("failed to list rollups: %w", err)
		}
		built[stream] = map[string]*segments.SegmentRecord{}
		for _, rollup := range rollups {
			if rollup.Stats != nil {
				built[stream][rollup.Stats.Source] = rollup
			}
		}
	}
	return built, nil
}

// deleteOrphanRollups deletes rollups whose source is gone without aging
// (e.g. rewritten by the data migration), which would otherwise count its
// samples twice once read beside the rewrite's own rollups.
func (c *MetricCompactor) deleteOrphanRollups(
	records []*segments.SegmentRecord, built map[string]map[string]*segments.SegmentRecord,
) error {
	present := make(map[string]bool, len(records))
	for _, record := range records {
		present[record.ID.String()] = true
	}
	var orphans []*segments.SegmentRecord
	for _, bySource := range built {
		for source, rollup := range bySource {
			if !present[source] && !rollup.Stats.Aged {
				orphans = append(orphans, rollup)
				delete(bySource, source)
			}
		}
	}
	if len(orphans) == 0 {
		return nil
	}
	return c.deleteSegments(orphans)
}

func missingRollups(built map[string]map[string]*segments.SegmentRecord, record *segments.SegmentRecord) []string {
	var missing []string
	for stream := range segments.RollupStreams {
		if built[stream][record.ID.String()] == nil {
			missing = append(missing, stream)
		}
	}
	return missing
}

// rollUp builds record's missing rollups, counting the try on record as a
// merge does (RecordCompactionAttempt).
func (c *MetricCompactor) rollUp(record *segments.SegmentRecord, missing []string) error {
	counted := []*segments.SegmentRecord{record}
	release, ready, err := segments.EnsureMergeFiles(context.Background(), c.segmentRepo, c.objectStore, counted)
	defer release()
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("segment %s: %w", record.ID, errNotReadable)
	}
	if err := c.segmentRepo.RecordCompactionAttempt(counted); err != nil {
		return fmt.Errorf("failed to record rollup attempt: %w", err)
	}
	empty := false
	for _, stream := range missing {
		rollup, err := c.compactor.BuildRollup(record, stream, c.dataDir)
		if err != nil {
			return errors.Join(err, c.segmentRepo.RecordCompactionFailure(counted))
		}
		if rollup == nil {
			empty = true
			continue
		}
		if err := c.segmentRepo.Create(segments.FromSegment(*rollup)); err != nil {
			_ = os.Remove(rollup.Path)
			return errors.Join(fmt.Errorf("failed to record rollup: %w", err),
				c.segmentRepo.RecordCompactionOutage(counted))
		}
	}
	if empty {
		// Still missing next pass: it waits like a failed one, or it would
		// take every pass's turn.
		return c.segmentRepo.RecordCompactionFailure(counted)
	}
	return c.segmentRepo.ResetCompactionAttempts(record)
}

func (c *MetricCompactor) compactStream(projectID uuid.UUID, stream string, result *CompactionResult) error {
	records, err := c.segmentRepo.ListCompactable(projectID, stream)
	if err != nil {
		return fmt.Errorf("failed to list segments: %w", err)
	}

	now := time.Now().UTC()
	plan := segments.PlanCompaction(segments.Compactable(records, now), now)
	if err := c.segmentRepo.SetLevel(plan.Promote, segments.LevelCompacted); err != nil {
		return fmt.Errorf("failed to promote segments: %w", err)
	}

	var mergeErrs []error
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

		if err := c.segmentRepo.LoadStats(group); err != nil {
			return err
		}
		if err := c.segmentRepo.RecordCompactionAttempt(group); err != nil {
			return fmt.Errorf("failed to record compaction attempt: %w", err)
		}
		merged, err := c.compactor.MergeSegmentsAt(group, c.dataDir, planned.Level)
		if err != nil {
			// The other groups still merge; this one is retried (MaxCompactionAttempts).
			mergeErrs = append(mergeErrs, fmt.Errorf("failed to merge segment group: %w", err),
				c.segmentRepo.RecordCompactionFailure(group))
			continue
		}

		committed, err := segments.CommitMerge(context.Background(), c.segmentRepo, c.publisher,
			c.discardSegmentData, c.deleteSegmentData, group, segments.FromSegment(*merged))
		if errors.Is(err, segments.ErrMergeNotPublished) {
			mergeErrs = append(mergeErrs, err)
			continue
		}
		if err != nil {
			return err
		}
		if !committed {
			continue
		}

		result.MergedGroups++
		result.SegmentsRemoved += len(group)
		result.SegmentsCreated++
	}

	return errors.Join(mergeErrs...)
}

// EnforceRetention deletes every segment for the project whose newest
// sample is older than maxLifeDays. A no-op if maxLifeDays <= 0 (unlimited).
func (c *MetricCompactor) EnforceRetention(projectID uuid.UUID, maxLifeDays int) (int, error) {
	if maxLifeDays <= 0 {
		return 0, nil
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -maxLifeDays)
	return c.DeleteSegmentsOlderThan(projectID, cutoff)
}

func (c *MetricCompactor) DeleteSegmentsOlderThan(projectID uuid.UUID, cutoff time.Time) (int, error) {
	return c.AgeOut(projectID, cutoff, cutoff)
}

// DeleteAllForProject deletes every segment of a project, regardless of age.
func (c *MetricCompactor) DeleteAllForProject(projectID uuid.UUID) (int, error) {
	var all []*segments.SegmentRecord
	for _, stream := range allStreams {
		records, err := c.segmentRepo.DeleteByProject(projectID, stream)
		if err != nil {
			return 0, fmt.Errorf("failed to delete segments: %w", err)
		}
		all = append(all, records...)
	}
	c.foldRetries.Delete(projectID)
	return len(all), c.deleteSegmentData(all)
}

// deleteSegments removes catalog rows before files: a stale catalog row
// fails every future query, a stale file only leaks disk.
func (c *MetricCompactor) deleteSegments(records []*segments.SegmentRecord) error {
	if err := c.segmentRepo.DeleteRecords(records); err != nil {
		return err
	}

	return c.deleteSegmentData(records)
}

// deleteSegmentData removes the files and object-storage copies of segments
// whose catalog rows are already gone, after segments.DeleteGrace: queries
// planned before the rows went may still read them.
func (c *MetricCompactor) deleteSegmentData(records []*segments.SegmentRecord) error {
	return segments.DeleteLater(c.compactor, c.objectStore, records, nil)
}

// discardSegmentData removes data no catalog row ever listed (a merge
// dropped before it replaced its sources) at once.
func (c *MetricCompactor) discardSegmentData(records []*segments.SegmentRecord) error {
	return segments.DeleteNow(context.Background(), c.compactor, c.objectStore, records, nil)
}

// MigrateLegacySegment rewrites one version 1 segment with normalized names
// (see segments.MigrateLegacySegment).
func (c *MetricCompactor) MigrateLegacySegment(ctx context.Context, record *segments.SegmentRecord) error {
	return segments.MigrateLegacySegment(ctx, c.segmentRepo, c.compactor, c.objectStore, c.dataDir, record)
}

func isPartials(stream string) bool {
	for _, tier := range segments.MetricPartialTiers {
		if tier.Stream == stream {
			return true
		}
	}
	return false
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
