package logs_compactor_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	logs_compactor "obzly/internal/features/logs/compactor"
	logs_core "obzly/internal/features/logs/core"
	logs_ingester "obzly/internal/features/logs/ingester"
	logs_uploader "obzly/internal/features/logs/uploader"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/storage/segments/storetest"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// seedTinySegments ingests count items with maxRows(1), one segment each,
// timestamps one minute apart from startTime.
func seedTinySegments(t *testing.T, dataDir string, projectID uuid.UUID, count int, startTime time.Time) {
	t.Helper()

	ingester, err := logs_ingester.NewLogIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })

	for i := range count {
		item := &logs_core.LogItem{
			ID:        uuid.New(),
			ProjectID: projectID,
			Timestamp: startTime.Add(time.Duration(i) * time.Minute),
			Level:     logs_core.LogLevelInfo,
			Message:   "msg",
		}
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: {item}}))
	}
}

// seedTinySegmentsWithMessage is seedTinySegments with a given message, so a
// test can control on-disk size.
func seedTinySegmentsWithMessage(
	t *testing.T,
	dataDir string,
	projectID uuid.UUID,
	count int,
	startTime time.Time,
	message string,
) {
	t.Helper()

	ingester, err := logs_ingester.NewLogIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })

	for i := range count {
		item := &logs_core.LogItem{
			ID:        uuid.New(),
			ProjectID: projectID,
			Timestamp: startTime.Add(time.Duration(i) * time.Minute),
			Level:     logs_core.LogLevelInfo,
			Message:   message,
		}
		require.NoError(t, ingester.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{projectID: {item}}))
	}
}

func randomHex(t *testing.T, byteLen int) string {
	t.Helper()
	buf := make([]byte, byteLen)
	_, err := rand.Read(buf)
	require.NoError(t, err)
	return hex.EncodeToString(buf)
}

func totalRows(t *testing.T, repo *segments.SegmentRepository, projectID uuid.UUID) int64 {
	t.Helper()
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)

	var total int64
	for _, r := range records {
		total += r.RowCount
	}
	return total
}

func Test_CompactSmallSegments_MergesConsecutiveSmallSegments(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 5, time.Now().UTC())

	repo := &segments.SegmentRepository{}
	before, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, before, 5, "maxRows=1 should have produced 5 separate segments")
	require.Equal(t, segments.LevelFlush, before[0].Level)

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, 5, result.SegmentsRemoved)
	require.Equal(t, 1, result.SegmentsCreated)

	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 1, "the 5 small segments should have collapsed into 1")
	require.Equal(t, segments.LevelCompacted, after[0].Level, "the level is saved in the catalog")
	require.Equal(t, int64(5), after[0].RowCount, "no rows should be lost during compaction")
	require.Equal(t, int64(5), totalRows(t, repo, projectID))
}

func Test_CompactSmallSegments_NoSegments_ReturnsEmptyResult(t *testing.T) {
	compactor, err := logs_compactor.NewLogCompactor(t.TempDir())
	require.NoError(t, err)
	defer compactor.Close()

	result, err := compactor.CompactSmallSegments(uuid.New())

	require.NoError(t, err)
	require.Equal(t, 0, result.MergedGroups)
}

func Test_EnforceRetention_DeletesSegmentsOlderThanCutoff(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	// One segment 10 days old, one recent — 5-day retention should drop only the old one.
	seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC().AddDate(0, 0, -10))
	seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC())

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceRetention(projectID, 5)

	require.NoError(t, err)
	require.Equal(t, 1, deleted)

	repo := &segments.SegmentRepository{}
	remaining, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, remaining, 1)
}

func Test_EnforceRetention_KeepsAllSegmentsWithinWindow(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceRetention(projectID, 30)

	require.NoError(t, err)
	require.Equal(t, 0, deleted)
}

func Test_EnforceRetention_NoOpWhenMaxLifeDaysNotPositive(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC().AddDate(-1, 0, 0))

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceRetention(projectID, 0)

	require.NoError(t, err)
	require.Equal(t, 0, deleted, "maxLifeDays<=0 means unlimited retention")
}

func Test_EnforceCountQuota_DeletesOldestSegmentsUntilUnderLimit(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 5, time.Now().UTC().Add(-time.Hour))

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceCountQuota(projectID, 2, nil)

	require.NoError(t, err)
	require.Equal(t, 3, deleted, "5 rows over a 2-row quota should evict the 3 oldest segments")
	require.Equal(t, int64(2), totalRows(t, &segments.SegmentRepository{}, projectID))
}

func Test_EnforceCountQuota_NoOpWhenUnderLimit(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 2, time.Now().UTC())

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceCountQuota(projectID, 10, nil)

	require.NoError(t, err)
	require.Equal(t, 0, deleted)
}

func Test_EnforceCountQuota_NoOpWhenMaxAmountNotPositive(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 2, time.Now().UTC())

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceCountQuota(projectID, 0, nil)

	require.NoError(t, err)
	require.Equal(t, 0, deleted)
}

func Test_EnforceSizeQuota_DeletesOldestSegmentsUntilUnderTarget(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	// High-entropy content, so 5 segments exceed 1MB even after Parquet
	// compression (repeated text compresses to almost nothing).
	seedTinySegmentsWithMessage(t, dataDir, projectID, 5, time.Now().UTC().Add(-time.Hour), randomHex(t, 300_000))

	repo := &segments.SegmentRepository{}
	before, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	var totalBytes int64
	for _, r := range before {
		totalBytes += r.SizeBytes
	}
	require.Greater(t, totalBytes, int64(1024*1024), "test setup should produce more than 1MB of segments")

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceSizeQuota(projectID, 1, nil)

	require.NoError(t, err)
	require.Positive(t, deleted)

	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Less(t, len(after), len(before))
}

func Test_EnforceSizeQuota_NoOpWhenUnderLimit(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 2, time.Now().UTC())

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceSizeQuota(projectID, 10_000, nil) // 10GB, way over tiny test data

	require.NoError(t, err)
	require.Equal(t, 0, deleted)
}

// uploadOneSegment seeds and uploads one segment, returning its object key.
// The isolated writer keeps other packages' pending rows out of the upload.
func uploadOneSegment(t *testing.T, dataDir string, projectID uuid.UUID, store *segments.ObjectStore) string {
	t.Helper()
	test_utils.UseIsolatedSegmentWriter(t)
	seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC().AddDate(0, 0, -10))

	uploader := logs_uploader.NewLogUploader(store)
	uploaded, err := uploader.UploadPending(context.Background(), 10)
	require.NoError(t, err)
	require.Equal(t, 1, uploaded)

	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.NotEmpty(t, records[0].ObjectKey, "upload should have recorded an object key")

	return records[0].ObjectKey
}

func Test_EnforceRetention_WithObjectStore_DeletesObjectStorageCopyAfterGrace(t *testing.T) {
	storetest.Each(t, testRetentionDeletesObject)
}

func testRetentionDeletesObject(t *testing.T, bucketURL string) {
	dataDir := t.TempDir()
	projectID := uuid.New()

	store, err := segments.NewObjectStore(context.Background(), bucketURL)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	objectKey := uploadOneSegment(t, dataDir, projectID, store)
	exists, err := store.Exists(context.Background(), objectKey)
	require.NoError(t, err)
	require.True(t, exists, "test setup should have actually uploaded the object")

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceRetention(projectID, 1)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)

	requireDeletedAfterGrace(t, store, objectKey)
}

func Test_DeleteAllForProject_WithObjectStore_DeletesObjectStorageCopyAfterGrace(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()

	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	objectKey := uploadOneSegment(t, dataDir, projectID, store)

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.DeleteAllForProject(projectID)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)

	requireDeletedAfterGrace(t, store, objectKey)
}

// requireDeletedAfterGrace: an object whose row is gone stays readable for
// queries planned before, and the first sweep past the grace deletes it.
func requireDeletedAfterGrace(t *testing.T, store *segments.ObjectStore, objectKey string) {
	t.Helper()
	ctx := context.Background()
	exists, err := store.Exists(ctx, objectKey)
	require.NoError(t, err)
	require.True(t, exists, "the object should outlive its row for queries already planned")

	_, err = segments.SweepDeletions(ctx, store, []string{"logs"}, time.Now().UTC())
	require.NoError(t, err)
	exists, err = store.Exists(ctx, objectKey)
	require.NoError(t, err)
	require.True(t, exists, "a sweep inside the grace should keep the object")

	// Other tests' queued deletions can fill a whole sweep.
	afterGrace := time.Now().UTC().Add(segments.DeleteGrace)
	for swept := 1; swept > 0; {
		swept, err = segments.SweepDeletions(ctx, store, []string{"logs"}, afterGrace)
		require.NoError(t, err)
	}
	exists, err = store.Exists(ctx, objectKey)
	require.NoError(t, err)
	require.False(t, exists, "the sweep after the grace should delete the object")
}

func Test_DeleteAllForProject_WithObjectStore_SegmentNeverUploaded_IsUnaffected(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 1, time.Now().UTC())

	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()

	// The segment's ObjectKey is empty (never uploaded) - deletion must
	// not attempt (and fail on) an object storage call for it.
	deleted, err := compactor.DeleteAllForProject(projectID)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
}

func Test_EnforceRetention_WithObjectStore_AlreadyMissingObject_DoesNotError(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()

	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	objectKey := uploadOneSegment(t, dataDir, projectID, store)
	// Simulate a retry after a partially completed prior delete: the
	// object is already gone, but the catalog row still has the key.
	require.NoError(t, store.Delete(context.Background(), objectKey))

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()

	deleted, err := compactor.EnforceRetention(projectID, 1)
	require.NoError(t, err)
	require.Equal(t, 1, deleted, "an already-missing object storage copy should not block segment deletion")
}

// Another replica wrote and uploaded one of the segments, so its file is not
// on this disk: the merge must download it.
func Test_CompactSmallSegments_InputOnlyInObjectStorage_DownloadsItAndMerges(t *testing.T) {
	storetest.Each(t, testCompactionDownloadsInput)
}

func testCompactionDownloadsInput(t *testing.T, bucketURL string) {
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	store, err := segments.NewObjectStore(context.Background(), bucketURL)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	uploaded, err := logs_uploader.NewLogUploader(store).UploadPending(context.Background(), 10)
	require.NoError(t, err)
	require.Equal(t, 3, uploaded)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.NoError(t, os.Remove(records[0].Path))

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, int64(3), totalRows(t, repo, projectID), "the downloaded segment's row is kept")
}

// A download failure ended the pass uncounted, so one lost object stopped
// every later merge of its project.
func Test_CompactSmallSegments_InputCannotBeDownloaded_CountsTheAttemptAndOtherGroupsMerge(t *testing.T) {
	for _, tt := range []struct {
		name         string
		breakIt      func(t *testing.T, store *segments.ObjectStore, record *segments.SegmentRecord)
		wantAttempts int
		wantWait     time.Duration
	}{
		{"object lost", func(t *testing.T, store *segments.ObjectStore, record *segments.SegmentRecord) {
			require.NoError(t, store.Delete(context.Background(), record.ObjectKey))
		}, segments.MaxCompactionAttempts + 1, 2 * time.Hour},
		{"download fails", func(t *testing.T, _ *segments.ObjectStore, record *segments.SegmentRecord) {
			require.NoError(t, os.MkdirAll(filepath.Join(record.Path+".tmp", "in the way"), 0o755))
		}, segments.MaxCompactionAttempts, time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test_utils.UseIsolatedSegmentWriter(t)
			dataDir := t.TempDir()
			projectID := uuid.New()
			dayOne := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour).Add(time.Hour)
			seedTinySegments(t, dataDir, projectID, 2, dayOne)
			seedTinySegments(t, dataDir, projectID, 2, dayOne.AddDate(0, 0, 1))
			store, err := segments.NewObjectStore(context.Background(), "mem://")
			require.NoError(t, err)
			defer func() { _ = store.Close() }()
			_, err = logs_uploader.NewLogUploader(store).UploadPending(context.Background(), 10)
			require.NoError(t, err)
			repo := &segments.SegmentRepository{}
			records, err := repo.ListByProject(projectID, "logs")
			require.NoError(t, err)
			require.Len(t, records, 4)
			require.NoError(t, repo.SetLevel(records, segments.LevelCompacted))
			require.NoError(t, storage.GetDb().Exec(
				"UPDATE stream_segments SET compaction_attempts = ? WHERE id IN ?",
				segments.MaxCompactionAttempts, []uuid.UUID{records[0].ID, records[1].ID}).Error)
			require.NoError(t, os.Remove(records[0].Path))
			tt.breakIt(t, store, records[0])
			compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
			require.NoError(t, err)
			defer compactor.Close()

			result, err := compactor.CompactSmallSegments(projectID)

			require.Error(t, err, "the failed group is still reported")
			require.Equal(t, 1, result.MergedGroups)
			after, err := repo.ListByProject(projectID, "logs")
			require.NoError(t, err)
			require.Len(t, after, 3)
			for _, record := range after[:2] {
				require.Equal(t, tt.wantAttempts, record.CompactionAttempts)
				require.NotNil(t, record.CompactionRetryAt)
				require.WithinDuration(t, time.Now().Add(tt.wantWait), *record.CompactionRetryAt, time.Minute)
			}
		})
	}
}

func Test_CompactSmallSegments_InputNeitherLocalNorUploaded_SkipsTheGroup(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.NoError(t, os.Remove(records[0].Path))

	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err, "a segment still pending on another replica is retried next pass")
	require.Zero(t, result.MergedGroups)
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 3)
}

func Test_CompactSmallSegments_MergeFails_CountsTheAttemptAndKeepsTheSegments(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(records[0].Path, []byte("not parquet"), 0o644))

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)

	require.Error(t, err)
	require.Zero(t, result.MergedGroups)
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 3)
	for _, record := range after {
		require.Equal(t, 1, record.CompactionAttempts)
		require.NotNil(t, record.CompactionRetryAt)
		require.WithinDuration(t, time.Now().Add(time.Hour), *record.CompactionRetryAt, time.Minute)
	}
	files, err := os.ReadDir(filepath.Dir(records[0].Path))
	require.NoError(t, err)
	require.Len(t, files, 3, "the failed merge's partial output is removed")
}

// A merge that crashes the process is counted before it runs, so after
// MaxCompactionAttempts passes its segments are left out instead of taking
// the worker down every pass.
func Test_CompactSmallSegments_SegmentsAtMaxAttempts_AreLeftOutAndTheRestMerge(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 5, time.Now().UTC())
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	quarantined := []uuid.UUID{records[0].ID, records[1].ID}
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE stream_segments SET compaction_attempts = ?, compaction_retry_at = now() + interval '1 hour' "+
			"WHERE id IN ?", segments.MaxCompactionAttempts, quarantined).Error)

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, 3, result.SegmentsRemoved)
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 3)
	var kept []uuid.UUID
	for _, record := range after {
		if record.CompactionAttempts == segments.MaxCompactionAttempts {
			kept = append(kept, record.ID)
		}
	}
	require.ElementsMatch(t, quarantined, kept)
	require.Equal(t, int64(5), totalRows(t, repo, projectID), "left-out segments stay queryable")
}

// A worker still on the old version during an upgrade counts attempts without
// setting a retry time.
func Test_CompactSmallSegments_SegmentsAtMaxAttemptsWithoutARetryTime_Merge(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE stream_segments SET compaction_attempts = ? WHERE project_id = ?",
		segments.MaxCompactionAttempts, projectID).Error)
	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)

	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, 3, result.SegmentsRemoved)
}

func Test_CompactSmallSegments_OneGroupFails_OtherGroupsStillMerge(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	dayOne := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour).Add(time.Hour)
	seedTinySegments(t, dataDir, projectID, 2, dayOne)
	seedTinySegments(t, dataDir, projectID, 2, dayOne.AddDate(0, 0, 1))
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, records, 4)
	require.NoError(t, repo.SetLevel(records, segments.LevelCompacted))
	require.NoError(t, os.WriteFile(records[0].Path, []byte("not parquet"), 0o644))

	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	result, err := compactor.CompactSmallSegments(projectID)

	require.Error(t, err, "the failed group is still reported")
	require.Equal(t, 1, result.MergedGroups, "the second day merges although the first failed")
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 3)
}

// A worker's disk is not durable: a merge that replaced its sources before
// it was uploaded lost its rows when the worker restarted in between.
func Test_CompactSmallSegments_WithPublisher_MergeIsUploadedBeforeItReplacesItsSources(t *testing.T) {
	storetest.Each(t, testCompactionUploadsMerge)
}

func testCompactionUploadsMerge(t *testing.T, bucketURL string) {
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	store, err := segments.NewObjectStore(context.Background(), bucketURL)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	uploader := logs_uploader.NewLogUploader(store)
	_, err = uploader.UploadPending(context.Background(), 10)
	require.NoError(t, err)
	repo := &segments.SegmentRepository{}
	sources, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	compactor, err := logs_compactor.NewLogCompactor(dataDir, logs_compactor.WithObjectStore(store))
	require.NoError(t, err)
	defer compactor.Close()
	compactor.SetPublisher(uploader)
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)

	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, 1)
	require.NotNil(t, after[0].UploadedAt, "the merge is recorded as uploaded")
	exists, err := store.Exists(context.Background(), after[0].ObjectKey)
	require.NoError(t, err)
	require.True(t, exists, "the merge's rows survive losing this worker's disk")
	require.Len(t, sources, 3)
	requireDeletedAfterGrace(t, store, sources[0].ObjectKey)
	for _, source := range sources[1:] {
		exists, err := store.Exists(context.Background(), source.ObjectKey)
		require.NoError(t, err)
		require.False(t, exists, "the merged-away sources' objects are deleted")
	}
}

func Test_CompactSmallSegments_PublishFails_KeepsTheSources(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	repo := &segments.SegmentRepository{}
	before, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	compactor.SetPublisher(failingPublisher{})
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)

	result, err := compactor.CompactSmallSegments(projectID)

	require.ErrorIs(t, err, segments.ErrMergeNotPublished)
	require.Zero(t, result.MergedGroups)
	after, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, after, len(before), "the sources stay until a merge is uploaded")
	for _, record := range after {
		require.FileExists(t, record.Path)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(before[0].Path), "*.parquet"))
	require.NoError(t, err)
	require.Len(t, files, len(before), "the discarded merge leaves no file behind")
}

// An outage longer than MaxCompactionAttempts passes left its segments
// unmerged for good.
func Test_CompactSmallSegments_PublishFailsPastMaxAttempts_MergesOnceStorageIsBack(t *testing.T) {
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 3, time.Now().UTC())
	repo := &segments.SegmentRepository{}
	compactor, err := logs_compactor.NewLogCompactor(dataDir)
	require.NoError(t, err)
	defer compactor.Close()
	compactor.SetPublisher(failingPublisher{})
	test_utils.AgeSegments(t, projectID, "logs", 48*time.Hour)
	for range segments.MaxCompactionAttempts {
		_, err = compactor.CompactSmallSegments(projectID)
		require.ErrorIs(t, err, segments.ErrMergeNotPublished, "tried again every pass at first")
	}

	_, err = compactor.CompactSmallSegments(projectID)
	require.NoError(t, err, "then not every pass")
	waiting, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, waiting, 3)
	for _, record := range waiting {
		require.Equal(t, segments.MaxCompactionAttempts, record.CompactionAttempts)
		require.NotNil(t, record.CompactionRetryAt)
		require.WithinDuration(t, time.Now().Add(time.Hour), *record.CompactionRetryAt, time.Minute)
	}

	compactor.SetPublisher(nil)
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE stream_segments SET compaction_retry_at = now() - interval '1 minute' WHERE project_id = ?",
		projectID).Error)
	result, err := compactor.CompactSmallSegments(projectID)

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, 3, result.SegmentsRemoved)
	merged, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, merged, 1)
	require.Zero(t, merged[0].CompactionAttempts)
	require.Equal(t, int64(3), totalRows(t, repo, projectID))
}

type failingPublisher struct{}

func (failingPublisher) Publish(context.Context, *segments.SegmentRecord) error {
	return errors.New("object storage unreachable")
}

func (failingPublisher) Published(*segments.SegmentRecord) error { return nil }
