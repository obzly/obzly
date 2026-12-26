package segments

import (
	"context"
	"errors"
	"time"

	"obzly/internal/util/logger"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MaxCompactionAttempts: a segment whose merge failed, or crashed the process,
// this many times waits before each further try, so one bad file can't stall a
// project's compaction every pass.
const MaxCompactionAttempts = 3

// The wait doubles with every further try, but is never final: most causes
// (storage or disk trouble, restarts) pass. A merge that took the process down
// waits far longer than one that only failed, since its next try may do so
// again.
const (
	failedMergeWait     = time.Hour
	maxFailedMergeWait  = 24 * time.Hour
	crashedMergeWait    = 24 * time.Hour
	maxCrashedMergeWait = 7 * 24 * time.Hour
)

// Compactable drops the segments waiting for their next merge or rollup
// (MaxCompactionAttempts). They stay queryable meanwhile.
func Compactable(records []*SegmentRecord, now time.Time) []*SegmentRecord {
	kept := make([]*SegmentRecord, 0, len(records))
	var waiting []string
	var nextRetry time.Time
	for _, record := range records {
		if !awaitsRetry(record, now) {
			kept = append(kept, record)
			continue
		}
		waiting = append(waiting, record.ID.String())
		if nextRetry.IsZero() || record.CompactionRetryAt.Before(nextRetry) {
			nextRetry = *record.CompactionRetryAt
		}
	}
	if len(waiting) > 0 {
		logger.GetLogger().Warn("segments left out of compaction for now after repeated failures",
			"stream", records[0].Stream, "projectId", records[0].ProjectID, "count", len(waiting),
			"nextRetry", nextRetry.UTC(), "segmentIds", waiting[:min(len(waiting), 10)])
	}
	return kept
}

func awaitsRetry(record *SegmentRecord, now time.Time) bool {
	return record.CompactionAttempts >= MaxCompactionAttempts &&
		record.CompactionRetryAt != nil && now.Before(*record.CompactionRetryAt)
}

var errMergeTooLarge = errors.New(
	"a merge is larger than the data volume has room for: raise worker.dataSizeLimit or SCRATCH_DISK_LIMIT")

// EnsureMergeFiles is EnsureLocalFiles for a merge of group. A failed download
// counts as a failed merge, so that one missing object doesn't hold up the
// project's other merges every pass. The files are held, and room for the
// merged one kept, until release (never nil) is called.
func EnsureMergeFiles(
	ctx context.Context, repo *SegmentRepository, store *ObjectStore, group []*SegmentRecord,
) (release func(), ready bool, err error) {
	var output int64
	for _, record := range group {
		output += record.SizeBytes
	}
	letGo := HoldLocalFiles(group...)
	releaseOutput, ready, err := ensureLocalFiles(ctx, store, group, output)
	release = func() {
		releaseOutput()
		letGo()
	}
	if err == nil && !ready && neverFits(2*output) {
		// Refused every pass, it would take the turn of merges that fit: it
		// waits as a failed one, and is split.
		return release, false, errors.Join(errMergeTooLarge,
			repo.RecordCompactionAttempt(group), repo.RecordCompactionFailure(group))
	}
	if err == nil {
		return release, ready, nil
	}
	record := repo.RecordCompactionOutage
	if IsNotFound(err) {
		record = repo.RecordCompactionFailure
	}
	return release, false, errors.Join(err, repo.RecordCompactionAttempt(group), record(group))
}

// FailedRetryWait is how long something without a catalog row to count on
// waits after failing tries times: none before MaxCompactionAttempts, then as
// RecordCompactionFailure.
func FailedRetryWait(tries int) time.Duration {
	if tries < MaxCompactionAttempts {
		return 0
	}
	return min(failedMergeWait<<min(tries-MaxCompactionAttempts, 10), maxFailedMergeWait)
}

// retryAfter is the time of the next merge of a segment tried attempts (an SQL
// expression) times: first after MaxCompactionAttempts, then doubling to most.
func retryAfter(attempts string, first, most time.Duration) clause.Expr {
	return gorm.Expr(
		"now() + interval '1 second' * least(? * power(2, least(greatest("+attempts+" - ?, 0), 10)), ?)",
		first.Seconds(), MaxCompactionAttempts, most.Seconds())
}
