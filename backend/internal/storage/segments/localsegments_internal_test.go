package segments

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/storage"
)

const (
	localTestStream = "logs"
	localTestSize   = 100 << 10
)

// workerVolume is a data directory under a scratch limit of limit bytes, half
// of it for segments.
func workerVolume(t *testing.T, limit int64) string {
	t.Helper()
	dir := t.TempDir()
	scratch.Store(&ScratchShares{Limit: limit, Cache: limit / 4, Segments: limit / 2, dataDir: dir})
	otherScratch.Store(0)
	t.Cleanup(func() {
		scratch.Store(nil)
		otherScratch.Store(0)
	})
	return dir
}

// localFile writes a segment file last used age ago, with a catalog row
// unless uploaded is nil.
func localFile(t *testing.T, dir string, projectID uuid.UUID, age time.Duration, uploaded *bool) *SegmentRecord {
	t.Helper()
	record := &SegmentRecord{
		ID: uuid.New(), ProjectID: projectID, Stream: localTestStream, SizeBytes: localTestSize,
		MinTime: time.Now().UTC(), MaxTime: time.Now().UTC(), CreatedAt: time.Now().UTC(),
		SchemaVersion: CurrentSchemaVersion,
	}
	record.Path = filepath.Join(dir, record.Stream, projectID.String(), record.ID.String()+".parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(record.Path), 0o755))
	require.NoError(t, os.WriteFile(record.Path, make([]byte, localTestSize), 0o644))
	at := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(record.Path, at, at))
	if uploaded == nil {
		return record
	}
	if *uploaded {
		now := time.Now().UTC()
		record.UploadedAt, record.ObjectKey = &now, ObjectKeyFor(record)
	}
	require.NoError(t, (&SegmentRepository{}).Create(record))
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM stream_segments WHERE project_id = ?", projectID) })
	return record
}

func Test_FreeLocalSegments_DeletesOnlyUnusedCopiesOfUploadedSegments(t *testing.T) {
	dir, projectID := workerVolume(t, 1<<30), uuid.New()
	yes, no := true, false
	uploaded := localFile(t, dir, projectID, 3*time.Hour, &yes)
	require.NoError(t, os.WriteFile(BloomPath(uploaded.Path), []byte("x"), 0o644))
	mergedElsewhere := localFile(t, dir, projectID, 3*time.Hour, nil)
	held := localFile(t, dir, projectID, 3*time.Hour, &yes)
	defer holdWhile(held.Path)()
	kept := map[string]string{
		held.Path: "a query reads it",
		localFile(t, dir, projectID, 3*time.Hour, &no).Path:    "the only copy",
		localFile(t, dir, projectID, time.Minute, &yes).Path:   "a merge may be reading it",
		localFile(t, dir, projectID, 45*time.Minute, nil).Path: "a merge being uploaded has no row yet",
	}
	cached := filepath.Join(CacheDir(dir), "logs", projectID.String(), "a.parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o755))
	require.NoError(t, os.WriteFile(cached, []byte("x"), 0o644))
	old := time.Now().Add(-5 * time.Hour)
	require.NoError(t, os.Chtimes(cached, old, old))
	kept[cached] = "the cache has its own eviction"
	result := filepath.Join(QueryJobsDir(dir), projectID.String(), "a.parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(result), 0o755))
	require.NoError(t, os.WriteFile(result, []byte("x"), 0o644))
	require.NoError(t, os.Chtimes(result, old, old))
	kept[result] = "query results expire on their own"

	require.NoError(t, freeLocalSegments(context.Background(), dir, 1<<40, localCopyGrace))

	assert.NoFileExists(t, uploaded.Path)
	assert.NoFileExists(t, BloomPath(uploaded.Path))
	assert.NoFileExists(t, mergedElsewhere.Path)
	for path, why := range kept {
		assert.FileExists(t, path, why)
	}
}

// A worker kept every segment it wrote until retention, and was evicted.
func Test_TrimSegments_WhenTheyOutgrowTheirShare_DeletesTheOldestCopies(t *testing.T) {
	dir, projectID := workerVolume(t, 1000<<10), uuid.New()
	yes := true
	var records []*SegmentRecord
	for i := range 8 { // 800 KiB, of which 500 are the segments' share
		records = append(records, localFile(t, dir, projectID, time.Duration(20-i)*time.Hour, &yes))
	}

	scratch.Load().trimSegments(context.Background())

	assert.LessOrEqual(t, otherScratch.Load(), int64(450<<10))
	for i, record := range records {
		if i < 4 {
			assert.NoFileExists(t, record.Path)
		} else {
			assert.FileExists(t, record.Path)
		}
	}
	scratch.Load().trimSegments(context.Background())
	assert.FileExists(t, records[4].Path, "within their share nothing goes")
}

// 15 minutes of ingest were more than a small volume holds, and all of it was
// too recent to go.
func Test_TrimSegments_WhenRecentFilesFillTheVolume_DeletesUploadedOnes(t *testing.T) {
	dir, projectID := workerVolume(t, 1000<<10), uuid.New()
	yes, no := true, false
	pending := localFile(t, dir, projectID, 14*time.Minute, &no)
	merging := localFile(t, dir, projectID, 14*time.Minute, nil)
	var records []*SegmentRecord
	for i := range 9 {
		records = append(records, localFile(t, dir, projectID, time.Duration(12-i)*time.Minute, &yes))
	}
	justWritten := localFile(t, dir, projectID, 0, &yes)

	scratch.Load().trimSegments(context.Background())

	assert.LessOrEqual(t, otherScratch.Load(), scratch.Load().segmentRoom())
	assert.NoFileExists(t, records[0].Path, "the longest unused goes first")
	for _, kept := range []*SegmentRecord{pending, merging, records[8], justWritten} {
		assert.FileExists(t, kept.Path)
	}
}

func Test_EnsureLocalFiles_UnderAScratchLimit_MakesRoomOrWaits(t *testing.T) {
	ctx := context.Background()
	store, err := NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	dir, projectID := workerVolume(t, 1000<<10), uuid.New()
	yes, no := true, false
	remote := func() *SegmentRecord {
		record := localFile(t, dir, projectID, 0, &yes)
		require.NoError(t, store.Upload(ctx, record.ObjectKey, record.Path))
		require.NoError(t, os.Remove(record.Path))
		return record
	}
	cached := filepath.Join(CacheDir(dir), "a.parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o755))
	require.NoError(t, os.WriteFile(cached, make([]byte, 200<<10), 0o644))
	copied := localFile(t, dir, projectID, 5*time.Hour, &yes)
	input := localFile(t, dir, projectID, 5*time.Hour, &yes) // used by the merge below
	for range 5 {
		localFile(t, dir, projectID, 5*time.Hour, &no)
	}

	// 900 KiB are taken and 100 kept free; the download needs 100.
	ready, err := EnsureLocalFiles(ctx, store, []*SegmentRecord{input, remote()})
	require.NoError(t, err)
	assert.True(t, ready)
	assert.NoFileExists(t, cached, "the cache gives way first")
	assert.FileExists(t, copied.Path, "and that was enough")

	big := []*SegmentRecord{input, remote(), remote(), remote()}
	ready, err = EnsureLocalFiles(ctx, store, big)
	require.NoError(t, err)
	assert.False(t, ready, "pending segments and the merge's own inputs can't go")
	assert.NoFileExists(t, copied.Path)
	assert.FileExists(t, input.Path)
	assert.NoFileExists(t, big[1].Path)
	assert.Zero(t, segmentsExpected.Load())

	scratch.Store(nil)
	ready, err = EnsureLocalFiles(ctx, store, big)
	require.NoError(t, err)
	assert.True(t, ready, "without a limit nothing waits")
}

// A merge reads its files long after they were last used, and writes one as
// large; spill files come on top.
func Test_EnsureMergeFiles_UntilReleased_KeepsItsFilesAndRoom(t *testing.T) {
	dir, projectID := workerVolume(t, 1000<<10), uuid.New()
	yes, no := true, false
	var group []*SegmentRecord
	for range 2 {
		group = append(group, localFile(t, dir, projectID, 5*time.Hour, &yes))
	}
	localFile(t, dir, projectID, 5*time.Hour, &no)
	repo := &SegmentRepository{}

	release, ready, err := EnsureMergeFiles(context.Background(), repo, nil, group)
	require.NoError(t, err)
	require.True(t, ready)
	assert.Equal(t, int64(200<<10), segmentsExpected.Load())
	assert.Equal(t, int64(550<<10), scratch.Load().overflow(0)+1000<<10, "the cache leaves that room free")
	for _, record := range group {
		old := time.Now().Add(-5 * time.Hour)
		require.NoError(t, os.Chtimes(record.Path, old, old))
	}
	require.NoError(t, freeLocalSegments(context.Background(), dir, 1<<40, localCopyGrace))
	assert.FileExists(t, group[0].Path)
	release()
	release()
	assert.Zero(t, segmentsExpected.Load())

	// 300 KiB taken, 200 to write, 100 kept free: 400 are left for spill files.
	scratch.Load().Spill = 450 << 10
	defer HoldLocalFiles(group...)()
	release, ready, err = EnsureMergeFiles(context.Background(), repo, nil, group)
	require.NoError(t, err)
	assert.False(t, ready, "spill files' share stays free")
	release()
	assert.Zero(t, segmentsExpected.Load())
}

// A worker cut off from the catalog may be given up on while its disk is fine.
func Test_FreeLocalSegments_ASegmentWasGivenUpAsLost_KeepsTheOnlyCopy(t *testing.T) {
	dir, projectID := workerVolume(t, 1<<30), uuid.New()
	no := false
	record := localFile(t, dir, projectID, 5*time.Hour, &no)
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM lost_segments WHERE project_id = ?", projectID) })
	require.NoError(t, markLost(record, "test"))

	require.NoError(t, freeLocalSegments(context.Background(), dir, 1<<40, localCopyGrace))

	assert.FileExists(t, record.Path)
}

// Spill files and segments grow between downloads, when nothing else would
// evict the cache.
func Test_GiveWay_WhenOtherFilesGrow_EvictsTheCache(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	cached := filepath.Join(CacheDir(dir), "a.parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(cached), 0o755))
	require.NoError(t, os.WriteFile(cached, make([]byte, 200<<10), 0o644))

	otherScratch.Store(700 << 10)
	giveWay(scratch.Load(), CacheDir(dir))
	assert.FileExists(t, cached)
	otherScratch.Store(900 << 10)
	giveWay(scratch.Load(), CacheDir(dir))
	assert.NoFileExists(t, cached)
}

func Test_MeasureOthers_LeavesOutWhatIsCountedElsewhere(t *testing.T) {
	withSpillBudget(t, "1GB", "1GB")
	dir := t.TempDir()
	t.Cleanup(func() { otherScratch.Store(0) })
	spill := spillTestDir(t, dir, "sandbox")
	grantSpill(spill, 0)
	for _, sub := range []string{CacheDir(dir), QueryJobsDir(dir), spill, filepath.Join(dir, "logs", "p")} {
		require.NoError(t, os.MkdirAll(sub, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(sub, "f"), make([]byte, 64<<10), 0o644))
	}
	assert.Equal(t, int64(64<<10), measureOthers(dir))
	assert.Equal(t, int64(64<<10), keptResults.Load())
}

// A rewrite waiting behind a long merge lost its file, and was marked failed.
func Test_MigrateLegacySegment_WhileItWaits_KeepsItsFile(t *testing.T) {
	dir, projectID := workerVolume(t, 1<<30), uuid.New()
	yes := true
	record := localFile(t, dir, projectID, 3*time.Hour, &yes)
	compactor, err := NewCompactor()
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	_, err = compactor.db.Exec("COPY (SELECT uuid()::VARCHAR AS id, now()::TIMESTAMP AS timestamp, 'INFO' AS level, " +
		"'m' AS message, '{}' AS fields) TO '" + record.Path + ".tmp' (FORMAT PARQUET)")
	require.NoError(t, err)
	require.NoError(t, os.Rename(record.Path+".tmp", record.Path))
	old := time.Now().Add(-3 * time.Hour)
	require.NoError(t, os.Chtimes(record.Path, old, old))
	require.NoError(t, compactor.gate.Acquire(context.Background(), compactorGateSlots))
	migrated := make(chan error, 1)
	go func() {
		migrated <- MigrateLegacySegment(context.Background(), &SegmentRepository{}, compactor, nil, dir, record)
	}()
	require.Eventually(t, func() bool { return isHeld(record.Path) }, 5*time.Second, time.Millisecond)

	require.NoError(t, freeLocalSegments(context.Background(), dir, 1<<40, localCopyGrace))

	assert.FileExists(t, record.Path)
	compactor.gate.Release(compactorGateSlots)
	require.NoError(t, <-migrated)
	assert.NoFileExists(t, record.Path, "replaced by its rewritten copy")
}

// Results from several executors filled an api pod's volume past its limit.
func Test_GiveWay_WhenTheCacheIsNotEnough_StopsTheQueryWithTheLargestResults(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	query := func(name string, size int) (context.Context, func()) {
		path := filepath.Join(dir, "query-tmp", name)
		require.NoError(t, os.MkdirAll(path, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(path, "tmp_a.parquet"), make([]byte, size), 0o644))
		return StopWhenFull(context.Background(), "", path)
	}
	small, smallDone := query("small", 200<<10)
	defer smallDone()
	large, largeDone := query("large", 500<<10)
	check := func() {
		measureOthers(dir)
		giveWay(scratch.Load(), CacheDir(dir))
	}
	check()
	require.NoError(t, large.Err(), "700 of 1000 KiB")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), make([]byte, 280<<10), 0o644))
	check()
	check()

	require.ErrorIs(t, StoppedForRoom(large, context.Canceled), ErrScratchFull)
	require.NoError(t, small.Err(), "the other one goes on, also while the first is still ending")
	largeDone()
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "query-tmp", "large")))
	check()
	require.NoError(t, small.Err())
}

func Test_GiveWay_WhenSegmentsFillTheVolume_StopsNoSmallQuery(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	path := filepath.Join(dir, "a.parquet")
	require.NoError(t, os.WriteFile(path, make([]byte, 40<<10), 0o644))
	ctx, done := StopWhenFull(context.Background(), "", path)
	defer done()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), make([]byte, 1000<<10), 0o644))
	measureOthers(dir)

	giveWay(scratch.Load(), CacheDir(dir))

	require.NoError(t, ctx.Err())
}

func Test_GiveWay_WhenTheLastMeasureIsOutOfDate_StopsNoQuery(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	path := filepath.Join(dir, "a.parquet")
	require.NoError(t, os.WriteFile(path, make([]byte, 400<<10), 0o644))
	ctx, done := StopWhenFull(context.Background(), "", path)
	defer done()
	otherScratch.Store(2000 << 10) // another query's results, gone since

	giveWay(scratch.Load(), CacheDir(dir))

	require.NoError(t, ctx.Err())
}

// Two fragments of 200 KiB are the larger query beside one of 300.
func Test_GiveWay_CountsAQuerysFragmentsTogether(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	fragment := func(query, name string, size int) (context.Context, func()) {
		path := filepath.Join(dir, "results", name+".parquet")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, make([]byte, size), 0o644))
		return StopWhenFull(context.Background(), query, path)
	}
	first, firstDone := fragment("a", "a1", 200<<10)
	defer firstDone()
	second, secondDone := fragment("a", "a2", 200<<10)
	defer secondDone()
	other, otherDone := fragment("b", "b1", 300<<10)
	defer otherDone()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "other"), make([]byte, 280<<10), 0o644))
	measureOthers(dir)

	giveWay(scratch.Load(), CacheDir(dir))

	require.ErrorIs(t, context.Cause(first), ErrResultsFull)
	require.ErrorIs(t, context.Cause(second), ErrResultsFull)
	require.NoError(t, other.Err())
}

// Downloads that wait for room were counted as written, and a query was
// stopped for ones that were then refused.
func Test_GiveWay_DownloadsWaitingForRoom_StopNoQuery(t *testing.T) {
	dir := workerVolume(t, 1000<<10)
	path := filepath.Join(dir, "a.parquet")
	require.NoError(t, os.WriteFile(path, make([]byte, 400<<10), 0o644))
	ctx, done := StopWhenFull(context.Background(), "", path)
	defer done()
	measureOthers(dir)
	index := cacheIndexFor(CacheDir(dir))
	index.expect(2000 << 10)

	giveWay(scratch.Load(), CacheDir(dir))
	require.NoError(t, ctx.Err())

	index.admit(2000 << 10)
	giveWay(scratch.Load(), CacheDir(dir))
	require.ErrorIs(t, context.Cause(ctx), ErrResultsFull, "once they have room they will be written")
}
