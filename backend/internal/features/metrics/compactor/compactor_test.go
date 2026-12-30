package metrics_compactor_test

import (
	"database/sql"
	"os"
	"testing"
	"time"

	metrics_compactor "obzly/internal/features/metrics/compactor"
	metrics_core "obzly/internal/features/metrics/core"
	metrics_ingester "obzly/internal/features/metrics/ingester"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// seedTinySegments ingests one sample at a time with maxRows(1), so each
// flushes to its own segment file.
func seedTinySegments(t *testing.T, dataDir string, projectID uuid.UUID, count int, startTime time.Time) {
	t.Helper()

	ingester, err := metrics_ingester.NewMetricIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })

	for i := range count {
		start := startTime.Add(time.Duration(i) * time.Minute)
		s := &metrics_core.MetricSample{
			ID: uuid.New(), ProjectID: projectID,
			MetricName: "cpu_usage", Value: float64(i), Timestamp: start,
			Type: metrics_core.MetricTypeGauge,
		}
		require.NoError(t, ingester.StoreSamplesBatch(map[uuid.UUID][]*metrics_core.MetricSample{projectID: {s}}))
	}
}

func Test_EnforceRetention_DeletesSegmentsOlderThanCutoff(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	startTime := time.Now().UTC().Add(-48 * time.Hour)

	seedTinySegments(t, dataDir, projectID, 10, startTime)

	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	deleted, err := compactor.EnforceRetention(projectID, 1)
	require.NoError(t, err)
	require.Equal(t, 20, deleted, "all 10 sample segments and their 10 series segments are older than 1 day")

	segmentRepo := &segments.SegmentRepository{}
	for _, stream := range []string{"metrics", "metrics_series"} {
		remaining, err := segmentRepo.ListByProject(projectID, stream)
		require.NoError(t, err)
		require.Empty(t, remaining, stream)
	}
}

func Test_EnforceRetention_ZeroMaxLifeDays_IsNoOp(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC().Add(-100*24*time.Hour))

	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	deleted, err := compactor.EnforceRetention(projectID, 0)
	require.NoError(t, err)
	require.Equal(t, 0, deleted)
}

func Test_DeleteAllForProject_RemovesEverySegmentRegardlessOfAge(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 5, time.Now().UTC())

	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	deleted, err := compactor.DeleteAllForProject(projectID)
	require.NoError(t, err)
	require.Equal(t, 10, deleted, "5 sample segments and their 5 series segments")

	segmentRepo := &segments.SegmentRepository{}
	for _, stream := range []string{"metrics", "metrics_series"} {
		remaining, err := segmentRepo.ListByProject(projectID, stream)
		require.NoError(t, err)
		require.Empty(t, remaining, stream)
	}
}

func Test_CompactSmallSegments_MergesConsecutiveSmallSegmentsIntoOne(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 4, time.Now().UTC())

	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	test_utils.AgeSegments(t, projectID, "metrics", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)
	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, 4, result.SegmentsRemoved)
	require.Equal(t, 1, result.SegmentsCreated)

	segmentRepo := &segments.SegmentRepository{}
	remaining, err := segmentRepo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.EqualValues(t, 4, remaining[0].RowCount)
}

func Test_CompactSmallSegments_ColdMergeOfABatchStoredTwice_KeepsEachSampleOnce(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	sample := &metrics_core.MetricSample{
		ID: uuid.New(), ProjectID: projectID, MetricName: "cpu_usage", Value: 1,
		Timestamp: time.Now().UTC().AddDate(0, 0, -3), Type: metrics_core.MetricTypeGauge,
	}
	ingester, err := metrics_ingester.NewMetricIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	for range 2 {
		require.NoError(t, ingester.StoreSamplesBatch(map[uuid.UUID][]*metrics_core.MetricSample{projectID: {sample}}))
	}
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.NoError(t, repo.SetLevel(records, segments.LevelCompacted))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	_, err = compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	cold, err := repo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, cold, 1)
	require.Equal(t, segments.LevelCold, cold[0].Level)
	require.EqualValues(t, 1, cold[0].RowCount)
}

func Test_CompactSmallSegments_MergeFails_RetriesSoonerThanAfterACrash(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	segmentRepo := &segments.SegmentRepository{}
	records, err := segmentRepo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(records[0].Path, []byte("not parquet"), 0o644))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	test_utils.AgeSegments(t, projectID, "metrics", 48*time.Hour)
	test_utils.AgeSegments(t, projectID, "metrics_series", 48*time.Hour)

	result, err := compactor.CompactSmallSegments(projectID)

	require.Error(t, err)
	require.Equal(t, 1, result.MergedGroups, "the series stream still merges")
	after, err := segmentRepo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, after, 3)
	for _, record := range after {
		require.Equal(t, 1, record.CompactionAttempts)
		require.NotNil(t, record.CompactionRetryAt)
		require.WithinDuration(t, time.Now().Add(time.Hour), *record.CompactionRetryAt, time.Minute)
	}
}

// coldSegments seeds count cold one-sample segments, oldest first, a day apart.
func coldSegments(t *testing.T, dataDir string, projectID uuid.UUID, count int) []*segments.SegmentRecord {
	t.Helper()
	for i := range count {
		seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC().AddDate(0, 0, i-10))
	}
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, records, count)
	require.NoError(t, repo.SetLevel(records, segments.LevelCold))
	return records
}

// rolledUp is the segments that have a rollup of stream.
func rolledUp(t *testing.T, projectID uuid.UUID, stream string) []string {
	t.Helper()
	rollups, err := (&segments.SegmentRepository{}).ListByProject(projectID, stream)
	require.NoError(t, err)
	sources := []string{}
	for _, rollup := range rollups {
		sources = append(sources, rollup.Stats.Source)
	}
	return sources
}

// A pass rolls up one segment, the oldest first: one that always failed took
// every pass, and no newer segment was ever rolled up.
func Test_RollupColdSegments_OneCannotBeBuilt_TheNewerOnesStillAre(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	records := coldSegments(t, dataDir, projectID, 2)
	require.NoError(t, os.WriteFile(records[0].Path, []byte("not parquet"), 0o644))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	for range segments.MaxCompactionAttempts {
		require.Error(t, compactor.RollupColdSegments(projectID))
	}
	require.NoError(t, compactor.RollupColdSegments(projectID))

	for stream := range segments.RollupStreams {
		require.Equal(t, []string{records[1].ID.String()}, rolledUp(t, projectID, stream))
	}
	after, err := (&segments.SegmentRepository{}).ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Equal(t, segments.MaxCompactionAttempts, after[0].CompactionAttempts)
	require.WithinDuration(t, time.Now().Add(time.Hour), *after[0].CompactionRetryAt, time.Minute)
	require.Zero(t, after[1].CompactionAttempts)
	require.Nil(t, after[1].CompactionRetryAt)
}

func Test_RollupColdSegments_OneIsNotReadableYet_TheNextIsBuiltAtOnce(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	records := coldSegments(t, dataDir, projectID, 2)
	require.NoError(t, os.Remove(records[0].Path))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	require.NoError(t, compactor.RollupColdSegments(projectID))

	require.Equal(t, []string{records[1].ID.String()}, rolledUp(t, projectID, "metrics_1h"))
	after, err := (&segments.SegmentRepository{}).ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Zero(t, after[0].CompactionAttempts, "waiting for an upload is no failure")
}

// A segment without rows gets no rollup, so it lacks one every pass.
func Test_RollupColdSegments_OneHasNoRows_TheNewerOnesStillAreBuilt(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	records := coldSegments(t, dataDir, projectID, 2)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	empty := records[0].Path + ".empty"
	_, err = db.Exec("COPY (SELECT * FROM read_parquet(?) WHERE false) TO '"+empty+"' (FORMAT parquet)", records[0].Path)
	require.NoError(t, err)
	require.NoError(t, os.Rename(empty, records[0].Path))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	for range segments.MaxCompactionAttempts + 1 {
		require.NoError(t, compactor.RollupColdSegments(projectID))
	}

	require.Equal(t, []string{records[1].ID.String()}, rolledUp(t, projectID, "metrics_1h"))
}

func Test_AgeOut_ASegmentsRollupsKeepFailing_IsKeptAndTheOthersAge(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	records := coldSegments(t, dataDir, projectID, 2)
	require.NoError(t, os.WriteFile(records[0].Path, []byte("not parquet"), 0o644))
	compactor, err := metrics_compactor.NewMetricCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	for range segments.MaxCompactionAttempts {
		_, err := compactor.AgeOut(projectID, time.Now().UTC(), time.Now().UTC().AddDate(0, 0, -30))
		require.Error(t, err)
	}

	_, err = compactor.AgeOut(projectID, time.Now().UTC(), time.Now().UTC().AddDate(0, 0, -30))

	require.NoError(t, err, "not tried again before its wait is over")
	after, err := (&segments.SegmentRepository{}).ListByProject(projectID, "metrics")
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.Equal(t, records[0].ID, after[0].ID)
	require.Equal(t, segments.MaxCompactionAttempts, after[0].CompactionAttempts)
	require.Equal(t, []string{records[1].ID.String()}, rolledUp(t, projectID, "metrics_1h"))
}
