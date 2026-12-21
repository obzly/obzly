package segments_test

import (
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func createAtLevel(
	t *testing.T, repo *segments.SegmentRepository, projectID uuid.UUID, minTime time.Time, level int,
) *segments.SegmentRecord {
	t.Helper()
	segment := sampleSegment(projectID, "logs", minTime, minTime.Add(time.Hour))
	segment.Level = level
	segment.Stats = &segments.SegmentStats{Services: []string{"checkout", "cart"}, TokenBloom: true}
	record := segments.FromSegment(segment)
	require.NoError(t, repo.Create(record))
	return record
}

func idsOf(records []*segments.SegmentRecord) []uuid.UUID {
	ids := make([]uuid.UUID, len(records))
	for i, record := range records {
		ids[i] = record.ID
	}
	return ids
}

// Compaction plans without cold segments (they never merge again) and
// without the distinct-value lists, which are most of a row.
func Test_ListCompactable_LeavesOutColdSegmentsAndValueLists(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	flush := createAtLevel(t, repo, projectID, base.Add(2*time.Hour), segments.LevelFlush)
	compacted := createAtLevel(t, repo, projectID, base.Add(time.Hour), segments.LevelCompacted)
	createAtLevel(t, repo, projectID, base, segments.LevelCold)

	records, err := repo.ListCompactable(projectID, "logs")

	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{compacted.ID, flush.ID}, idsOf(records))
	require.Nil(t, records[0].Stats.Services)
	require.True(t, records[0].Stats.TokenBloom, "small keys stay: deletes need the token filter's key")
}

// A merge's stats are its inputs', so slim records must be loaded first:
// merging them as listed would record "unknown" lists and lose pruning.
func Test_LoadStats_SlimRecords_GetTheStoredListsBack(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	createAtLevel(t, repo, projectID, base, segments.LevelFlush)
	records, err := repo.ListCompactable(projectID, "logs")
	require.NoError(t, err)
	compactor, err := segments.NewCompactor(segments.WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()

	_, mergeErr := compactor.MergeSegmentsAt(records, t.TempDir(), segments.LevelCompacted)
	require.ErrorContains(t, mergeErr, "slim stats")

	require.NoError(t, repo.LoadStats(records))
	require.Equal(t, []string{"checkout", "cart"}, records[0].Stats.Services)
}

// Retention reads only the segments past its cutoff.
func Test_ListExpired_ReturnsOnlySegmentsEndingBeforeTheCutoff(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	old := createAtLevel(t, repo, projectID, base, segments.LevelCold)
	createAtLevel(t, repo, projectID, base.Add(48*time.Hour), segments.LevelCold)

	records, err := repo.ListExpired(projectID, "logs", base.Add(24*time.Hour))

	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{old.ID}, idsOf(records))
}

func Test_CompactionBacklog_CountsBytesBelowTheColdLevel(t *testing.T) {
	repo := &segments.SegmentRepository{}
	projectID := uuid.New()
	base := time.Now().UTC().Truncate(time.Hour).Add(-48 * time.Hour)
	createAtLevel(t, repo, projectID, base, segments.LevelFlush)
	createAtLevel(t, repo, projectID, base.Add(time.Hour), segments.LevelCompacted)
	createAtLevel(t, repo, projectID, base.Add(2*time.Hour), segments.LevelCold)

	backlog, err := repo.CompactionBacklog("logs")

	require.NoError(t, err)
	require.Equal(t, int64(2*1024), backlog[projectID])
}
