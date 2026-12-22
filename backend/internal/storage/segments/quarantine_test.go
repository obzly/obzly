package segments_test

import (
	"context"
	"testing"
	"time"

	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_Compactable_LeavesOutOnlySegmentsWaitingForTheirRetry(t *testing.T) {
	now := time.Now().UTC()
	at := func(attempts int, retryAt *time.Time) *segments.SegmentRecord {
		return &segments.SegmentRecord{ID: uuid.New(), CompactionAttempts: attempts, CompactionRetryAt: retryAt}
	}
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	neverTried := at(0, nil)
	triedTwice := at(segments.MaxCompactionAttempts-1, &future)
	waiting := at(segments.MaxCompactionAttempts, &future)
	due := at(segments.MaxCompactionAttempts, &now)
	overdue := at(segments.MaxCompactionAttempts+4, &past)
	withoutRetryTime := at(segments.MaxCompactionAttempts, nil)

	kept := segments.Compactable([]*segments.SegmentRecord{
		neverTried, triedTwice, waiting, due, overdue, withoutRetryTime,
	}, now)

	require.Equal(t, idsOf([]*segments.SegmentRecord{
		neverTried, triedTwice, due, overdue, withoutRetryTime,
	}), idsOf(kept))
}

// A crash is only known by the failure that was never recorded.
func Test_RecordCompactionAttempt_WaitsLongerAfterACrashThanAfterAFailure(t *testing.T) {
	const day = 24 * time.Hour
	repo := &segments.SegmentRepository{}
	for _, tt := range []struct {
		attemptsBefore      int
		afterCrash, failure time.Duration
	}{
		{0, day, time.Hour},
		{2, day, time.Hour},
		{3, 2 * day, 2 * time.Hour},
		{4, 4 * day, 4 * time.Hour},
		{5, 7 * day, 8 * time.Hour},
		{7, 7 * day, day},
		{5000, 7 * day, day},
	} {
		projectID := uuid.New()
		record := createAtLevel(t, repo, projectID, time.Now().UTC().Add(-time.Hour), segments.LevelFlush)
		require.NoError(t, storage.GetDb().Exec(
			"UPDATE stream_segments SET compaction_attempts = ? WHERE id = ?", tt.attemptsBefore, record.ID).Error)
		retryIn := func() time.Duration {
			stored, err := repo.ListCompactable(projectID, "logs")
			require.NoError(t, err)
			require.Len(t, stored, 1)
			require.Equal(t, tt.attemptsBefore+1, stored[0].CompactionAttempts)
			require.NotNil(t, stored[0].CompactionRetryAt)
			return time.Until(*stored[0].CompactionRetryAt)
		}

		require.NoError(t, repo.RecordCompactionAttempt([]*segments.SegmentRecord{record}))
		require.InDelta(t, tt.afterCrash, retryIn(), float64(time.Minute), "crash, attempts %d", tt.attemptsBefore)

		require.NoError(t, repo.RecordCompactionFailure([]*segments.SegmentRecord{record}))
		require.InDelta(t, tt.failure, retryIn(), float64(time.Minute), "failure, attempts %d", tt.attemptsBefore)
	}
}

// Trouble with storage or the catalog says nothing about the files.
func Test_RecordCompactionOutage_NeverWaitsLongerNorCountsPastTheLimit(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	record := createAtLevel(t, repo, projectID, time.Now().UTC().Add(-time.Hour), segments.LevelFlush)
	for try := 1; try <= segments.MaxCompactionAttempts+3; try++ {
		require.NoError(t, repo.RecordCompactionAttempt([]*segments.SegmentRecord{record}))
		require.NoError(t, repo.RecordCompactionOutage([]*segments.SegmentRecord{record}))

		stored, err := repo.ListCompactable(projectID, "logs")
		require.NoError(t, err)
		require.Len(t, stored, 1)
		require.Equal(t, min(try, segments.MaxCompactionAttempts), stored[0].CompactionAttempts)
		require.NotNil(t, stored[0].CompactionRetryAt)
		require.WithinDuration(t, time.Now().Add(time.Hour), *stored[0].CompactionRetryAt, time.Minute)
	}
}

func Test_CommitMerge_ASourceIsGone_TheOthersDoNotWaitAsAfterACrash(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	start := time.Now().UTC().Add(-time.Hour)
	gone := createAtLevel(t, repo, projectID, start, segments.LevelFlush)
	kept := createAtLevel(t, repo, projectID, start, segments.LevelFlush)
	sources := []*segments.SegmentRecord{gone, kept}
	require.NoError(t, repo.RecordCompactionAttempt(sources))
	require.NoError(t, repo.DeleteRecords([]*segments.SegmentRecord{gone}))
	discarded := 0
	discard := func([]*segments.SegmentRecord) error { discarded++; return nil }
	retire := func([]*segments.SegmentRecord) error { t.Fatal("the sources stay"); return nil }

	committed, err := segments.CommitMerge(context.Background(), repo, nil, discard, retire, sources,
		segments.FromSegment(sampleSegment(projectID, "logs", start, start.Add(time.Hour))))

	require.NoError(t, err)
	require.False(t, committed)
	require.Equal(t, 1, discarded)
	stored, err := repo.ListCompactable(projectID, "logs")
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{kept.ID}, idsOf(stored))
	require.NotNil(t, stored[0].CompactionRetryAt)
	require.WithinDuration(t, time.Now().Add(time.Hour), *stored[0].CompactionRetryAt, time.Minute)
}

func Test_FailedRetryWait_StartsAfterMaxAttemptsAndDoublesToADay(t *testing.T) {
	for tries, want := range map[int]time.Duration{
		0: 0, segments.MaxCompactionAttempts - 1: 0, segments.MaxCompactionAttempts: time.Hour,
		segments.MaxCompactionAttempts + 1: 2 * time.Hour, segments.MaxCompactionAttempts + 5: 24 * time.Hour,
		1000: 24 * time.Hour,
	} {
		require.Equal(t, want, segments.FailedRetryWait(tries), "tries %d", tries)
	}
}
