package metrics_compactor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
)

const (
	// partialsBudget: hours a project gets partials for per pass, newest
	// first (what dashboards read); none is started after
	// partialsPassTime, so a backfill takes a few passes. An hour that
	// can't be folded leaves the others theirs (foldRetry).
	partialsBudget   = 24
	partialsPassTime = time.Minute
	// partialsCloseDelay: an hour is folded once this long has passed
	// since its end, when its samples are flushed; later ones make it
	// stale (a new L0 among its segments) until the next fold.
	partialsCloseDelay = 10 * time.Minute
)

// BuildPartials folds closed hours into partials (every
// segments.MetricPartialTiers stream) from every metrics segment
// overlapping each - any level, so the last day's L0 and L1 hours are
// covered too - and deletes partials whose segments have changed since
// (merged, joined by late samples or gone). An hour is folded again
// whenever its set of segments changes, or a tier it should have is
// missing; past METRICS_PARTIALS_1M_DAYS it has only the 5-minute tier.
func (c *MetricCompactor) BuildPartials(projectID uuid.UUID) error {
	records, err := c.segmentRepo.ListSlim(projectID, "metrics")
	if err != nil {
		return fmt.Errorf("failed to list segments: %w", err)
	}
	return c.buildPartials(projectID, records)
}

func (c *MetricCompactor) buildPartials(projectID uuid.UUID, records []*segments.SegmentRecord) error {
	now := time.Now().UTC()
	closedBefore := now.Add(-partialsCloseDelay).UnixMilli()
	periods := periodSources(records, closedBefore)
	tiersOf := func(end int64) []segments.MetricPartialTier {
		return segments.MetricPartialTiersFor(time.UnixMilli(end).UTC(), now)
	}

	kept := map[int64][]*segments.SegmentRecord{}
	var stale []*segments.SegmentRecord
	for _, tier := range segments.MetricPartialTiers {
		built, err := c.segmentRepo.ListSlim(projectID, tier.Stream)
		if err != nil {
			return fmt.Errorf("failed to list metric partials: %w", err)
		}
		seen := map[int64]bool{}
		for _, partial := range built {
			end := partial.MaxTime.UnixMilli()
			if !slices.Contains(tiersOf(end), tier) {
				// Past the tier's retention: neither needed nor stale (the
				// retention pass deletes it).
				continue
			}
			sources, ok := periods[end]
			if seen[end] || !ok || partial.Stats == nil ||
				partial.Stats.Source != segments.MetricPartialsSourceKey(sources) {
				stale = append(stale, partial)
				continue
			}
			seen[end] = true
			kept[end] = append(kept[end], partial)
		}
	}
	current := map[int64]bool{}
	for end, partials := range kept {
		if len(partials) == len(tiersOf(end)) {
			current[end] = true
		} else {
			stale = append(stale, partials...)
		}
	}
	if len(stale) > 0 {
		if err := c.deleteSegments(stale); err != nil {
			return err
		}
	}

	var missing []int64
	for end := range periods {
		if !current[end] {
			missing = append(missing, end)
		}
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i] > missing[j] })
	retries := c.foldRetriesOf(projectID, periods, missing)
	defer c.foldRetries.Store(projectID, retries)
	downloaded := map[string]string{}
	defer func() {
		for _, path := range downloaded {
			_ = os.Remove(path)
		}
	}()
	var errs []error
	folded := 0
	started := time.Now()
	for _, end := range missing {
		if folded >= partialsBudget || time.Since(started) > partialsPassTime {
			break
		}
		if retries[end].empty || now.Before(retries[end].at) {
			continue
		}
		empty, err := c.buildPeriod(projectID, periods[end], time.UnixMilli(end).UTC(), tiersOf(end), downloaded)
		if errors.Is(err, errNotReadable) {
			continue
		}
		folded++
		if err != nil {
			errs = append(errs, err)
			retries[end] = retries[end].failed(segments.MetricPartialsSourceKey(periods[end]), err)
			continue
		}
		delete(retries, end)
		if empty {
			retries[end] = foldRetry{sources: segments.MetricPartialsSourceKey(periods[end]), empty: true}
		}
	}
	return errors.Join(errs...)
}

// foldRetry is a period whose partials failed tries times: from
// segments.MaxCompactionAttempts on it waits until at, so that it takes none
// of the other periods' turns. An empty one, without samples though segments
// span it, stays so until those change. In memory only: a restart just tries
// it again.
type foldRetry struct {
	sources string
	empty   bool
	tries   int
	at      time.Time
}

// failed counts another failure, but no more than MaxCompactionAttempts of an
// outage, which says nothing about the period's files.
func (r foldRetry) failed(sources string, err error) foldRetry {
	r.sources = sources
	r.tries++
	if errors.Is(err, errFoldOutage) {
		r.tries = min(r.tries, segments.MaxCompactionAttempts)
	}
	r.at = time.Now().Add(segments.FailedRetryWait(r.tries))
	return r
}

// errFoldOutage: object storage or the catalog failed, not the fold.
var errFoldOutage = errors.New("storage or catalog unavailable")

// foldRetriesOf is the project's foldRetries still missing and made of the
// same segments: a changed period is tried at once.
func (c *MetricCompactor) foldRetriesOf(
	projectID uuid.UUID, periods map[int64][]*segments.SegmentRecord, missing []int64,
) map[int64]foldRetry {
	kept := map[int64]foldRetry{}
	stored, _ := c.foldRetries.Load(projectID)
	previous, _ := stored.(map[int64]foldRetry)
	for _, end := range missing {
		if retry, ok := previous[end]; ok && retry.sources == segments.MetricPartialsSourceKey(periods[end]) {
			kept[end] = retry
		}
	}
	return kept
}

// periodSources maps the end (ms) of every period that closed before
// closedBefore and holds samples to the segments overlapping it.
func periodSources(records []*segments.SegmentRecord, closedBefore int64) map[int64][]*segments.SegmentRecord {
	period := segments.MetricPartialsPeriod.Milliseconds()
	periods := map[int64][]*segments.SegmentRecord{}
	for _, record := range records {
		first := segments.MetricPartialsPeriodEnd(record.MinTime.UnixMilli())
		last := segments.MetricPartialsPeriodEnd(record.MaxTime.UnixMilli())
		for end := first; end <= last && end <= closedBefore; end += period {
			periods[end] = append(periods[end], record)
		}
	}
	return periods
}

// buildPeriod folds one period (true: it has no samples), downloading the segments not on this disk
// once per pass (downloaded, removed at its end).
func (c *MetricCompactor) buildPeriod(
	projectID uuid.UUID, sources []*segments.SegmentRecord, end time.Time, tiers []segments.MetricPartialTier,
	downloaded map[string]string,
) (bool, error) {
	defer segments.HoldLocalFiles(sources...)()
	var remote []*segments.SegmentRecord
	for _, source := range sources {
		if _, err := os.Stat(source.Path); err == nil {
			continue
		}
		if c.objectStore == nil || source.ObjectKey == "" {
			return false, fmt.Errorf("segment %s: %w", source.ID, errNotReadable)
		}
		remote = append(remote, source)
	}
	for _, source := range remote {
		ready, err := segments.EnsureLocalFiles(context.Background(), c.objectStore, []*segments.SegmentRecord{source})
		if err != nil && !segments.IsNotFound(err) {
			return false, fmt.Errorf("%w: %w", errFoldOutage, err)
		}
		if err != nil {
			return false, err
		}
		if !ready {
			return false, fmt.Errorf("segment %s: %w", source.ID, errNotReadable)
		}
		downloaded[source.ID.String()] = source.Path
	}
	partials, err := c.compactor.BuildMetricPartials(projectID, sources, end, c.dataDir, tiers)
	if err != nil {
		return false, err
	}
	// A tier recorded without the other is refolded on the next pass.
	for i, partial := range partials {
		if err := c.segmentRepo.Create(segments.FromSegment(*partial)); err != nil {
			for _, unrecorded := range partials[i:] {
				_ = os.Remove(unrecorded.Path)
			}
			return false, fmt.Errorf("%w: failed to record metric partials: %w", errFoldOutage, err)
		}
	}
	return len(partials) == 0, nil
}
