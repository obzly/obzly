package segments

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_DiskSizeBytes_ReadsKubernetesAndDuckDBSizes(t *testing.T) {
	for size, want := range map[string]int64{
		"20Gi": 20 << 30, "20GiB": 20 << 30, "512Mi": 512 << 20, "20G": 20e9, "20GB": 20e9, " 1Ti ": 1 << 40,
		"1.5Gi": 3 << 29, "": 0, "lots": 0, "20Gx": 0,
		"21474836480": 20 << 30, "2.147483648e+10": 20 << 30, "-5": 0, "NaN": 0, "Inf": 0, "1e300": 0,
	} {
		assert.Equal(t, want, diskSizeBytes(size), size)
	}
}

// Whatever the settings, the parts fit the limit with room to spare, and a
// part that asks for little leaves its share to the other.
func Test_FitScratch_KeepsThePartsUnderTheLimit(t *testing.T) {
	const gib = int64(1) << 30
	for name, test := range map[string]struct {
		limit, spill, cache, results int64
		want                         ScratchShares
	}{
		"both want more than there is": {20 * gib, 12 * gib, 20 * gib, 4 * gib, ScratchShares{Limit: 20 * gib, Spill: 7 * gib, Cache: 7 * gib, Results: 4 * gib}},
		"a large volume cuts neither":  {80 * gib, 12 * gib, 20 * gib, 4 * gib, ScratchShares{Limit: 80 * gib, Spill: 12 * gib, Cache: 20 * gib, Results: 4 * gib}},
		"a small cache leaves room to spill": {
			20 * gib, 12 * gib, 2 * gib, 4 * gib, ScratchShares{Limit: 20 * gib, Spill: 12 * gib, Cache: 2 * gib, Results: 4 * gib},
		},
		"a small spill budget leaves room for the cache": {
			20 * gib, 2 * gib, 20 * gib, 4 * gib, ScratchShares{Limit: 20 * gib, Spill: 2 * gib, Cache: 12 * gib, Results: 4 * gib},
		},
		"results larger than the volume": {
			20 * gib, 12 * gib, 20 * gib, 100 * gib, ScratchShares{Limit: 20 * gib, Spill: 5 * gib, Cache: 5 * gib, Results: 8 * gib},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := fitScratch(test.limit, test.spill, test.cache, test.results, false)
			assert.Equal(t, test.want, got)
			assert.LessOrEqual(t, got.Spill+got.Cache+got.Results, got.Limit/10*9)
		})
	}
}

// A worker's segments get half of what query results leave.
func Test_FitScratch_ForAWorker_KeepsRoomForItsSegments(t *testing.T) {
	const gib = int64(1) << 30
	assert.Equal(t, ScratchShares{Limit: 20 * gib, Spill: 5 * gib, Cache: 5 * gib, Segments: 10 * gib},
		fitScratch(20*gib, 12*gib, 20*gib, 0, true))
	assert.Equal(t, ScratchShares{Limit: 20 * gib, Spill: 4 * gib, Cache: 4 * gib, Results: 4 * gib, Segments: 8 * gib},
		fitScratch(20*gib, 12*gib, 20*gib, 4*gib, true), "one process doing everything")
}

// The chart's querier: its cache keeps the size it is set to.
func Test_SetScratchLimit_ForAQuerier_CountsOneHandlesSpill(t *testing.T) {
	withSpillBudget(t, "12GB", "8GB")
	t.Cleanup(func() { scratch.Store(nil) })
	shares, err := SetScratchLimit(ScratchOptions{Size: "28Gi", CacheMax: 16 << 30, OneSpillingHandle: true})
	require.NoError(t, err)
	assert.Equal(t, int64(16<<30), shares.Cache)
	assert.Equal(t, int64(8e9), shares.Spill)
}

func Test_SetScratchLimit_CutsTheSpillBudgetAndTheColdCache(t *testing.T) {
	withSpillBudget(t, "12GB", "8GB")
	t.Cleanup(func() { scratch.Store(nil) })

	_, err := SetScratchLimit(ScratchOptions{Size: "lots", CacheMax: 20 << 30})
	require.Error(t, err)

	shares, err := SetScratchLimit(ScratchOptions{Size: "20Gi", CacheMax: 20 << 30, Results: 4 << 30})
	require.NoError(t, err)
	spillMu.Lock()
	assert.Equal(t, shares.Spill, spillBudgetLocked())
	spillMu.Unlock()
	assert.Equal(t, shares.Cache, ColdCacheLimit(t.TempDir(), 20<<30))
	assert.Equal(t, int64(1<<20), ColdCacheLimit(t.TempDir(), 1<<20), "a smaller setting stands")
	assert.Equal(t, shares.Results, ScratchResultsLimit(1<<40))
	assert.Equal(t, int64(1<<20), ScratchResultsLimit(1<<20))
}

// Between two periodic evictions the cache stays within its part of the
// limit, counting downloads that are still running.
func Test_MakeRoom_UnderAScratchLimit_KeepsTheCacheWithinItsPart(t *testing.T) {
	diskSpaceOf = func(string) (int64, int64, bool) { return 1 << 40, 1 << 39, true }
	t.Cleanup(func() { diskSpaceOf = diskSpace })
	scratch.Store(&ScratchShares{Limit: 1 << 20, Cache: 300 << 10})
	t.Cleanup(func() { scratch.Store(nil) })
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, make([]byte, 128<<10), 0o644))
		noteCacheWrite(dir, path, time.Now().Add(-age))
		return path
	}
	oldest, newest := write("a.parquet", time.Hour), write("b.parquet", time.Minute)
	require.Equal(t, int64(256<<10), cacheIndexFor(dir).total())

	first, err := makeRoom(dir, 40<<10)
	require.NoError(t, err)
	assert.FileExists(t, oldest, "it fits")
	second, err := makeRoom(dir, 40<<10)
	require.NoError(t, err)
	assert.NoFileExists(t, oldest, "the first download hasn't landed yet, but counts")
	assert.FileExists(t, newest)

	first()
	second()
	assert.Equal(t, int64(128<<10), cacheIndexFor(dir).total())
}

// A file that grows, is read, walked and evicted is counted once.
func Test_ColdCacheIndex_CountsEachFilesDiskOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.parquet")
	index := cacheIndexFor(dir)
	require.NoError(t, os.WriteFile(path, make([]byte, 64<<10), 0o644))
	noteCacheWrite(dir, path, time.Now())
	require.NoError(t, os.WriteFile(path, make([]byte, 128<<10), 0o644))
	noteCacheWrite(dir, path, time.Now())
	noteCacheUse(dir, path, time.Now())
	assert.Equal(t, int64(128<<10), index.total())

	started := time.Now().Add(-time.Minute)
	files, _, err := listColdCache(dir)
	require.NoError(t, err)
	index.resync(files, started)
	assert.Equal(t, int64(128<<10), index.total())

	require.NoError(t, evictIndexed(dir, 1))
	assert.Zero(t, index.total())
}

// Files running queries hold stay, so the cache may pass its part, but not
// the room spill files need too: then the next download is refused.
func Test_MakeRoom_WhenQueriesHoldTheWholeRoom_RefusesTheDownload(t *testing.T) {
	scratch.Store(&ScratchShares{Limit: 1 << 20, Cache: 256 << 10})
	t.Cleanup(func() { scratch.Store(nil) })
	dir := t.TempDir()
	path := filepath.Join(dir, "held.parquet")
	require.NoError(t, os.WriteFile(path, make([]byte, 700<<10), 0o644))
	noteCacheWrite(dir, path, time.Now())
	release := holdWhile(path)

	done, err := makeRoom(dir, 100<<10)
	require.NoError(t, err, "past the cache's part, within the room")
	done()
	_, err = makeRoom(dir, 400<<10)
	require.ErrorIs(t, err, ErrScratchFull)
	assert.Equal(t, cacheIndexFor(dir).bytes, cacheIndexFor(dir).total(), "a refused download isn't expected")
	assert.FileExists(t, path)

	release()
	done, err = makeRoom(dir, 400<<10)
	require.NoError(t, err)
	done()
	assert.NoFileExists(t, path)
}

// With spill files past their part, the cache gives up unheld files below its
// own part before a download is refused.
func Test_MakeRoom_WhenSpillFilesPassTheirPart_EvictsBelowTheCachesPart(t *testing.T) {
	withSpillBudget(t, "512MB", "1GB")
	grantSpill(spillTestDir(t, t.TempDir(), "sandbox"), 0) // half of it
	// Also while the cache is within its own part.
	scratch.Store(&ScratchShares{Limit: (minSpillGrant + 500<<10) * 10 / 9, Cache: 2 << 20})
	t.Cleanup(func() { scratch.Store(nil) })
	dir := t.TempDir()
	for i := range 8 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.parquet", i)), make([]byte, 100<<10), 0o644))
	}
	done, err := makeRoom(dir, 50<<10)
	require.NoError(t, err)
	assert.LessOrEqual(t, cacheIndexFor(dir).total(), int64(501<<10))
	done()
}

// A walk during a column-only fetch must not count the file's bytes beside
// the ones expected of it; when the fetch ends its size is noted.
func Test_Resync_LeavesOutColumnsBeingFetched(t *testing.T) {
	dir := t.TempDir()
	index := cacheIndexFor(dir)
	require.NoError(t, index.seed(dir))
	path := filepath.Join(dir, "a"+partialSuffix)
	release := holdWhile(path)
	defer release()
	index.expect(64 << 10)
	require.NoError(t, os.WriteFile(path, make([]byte, 64<<10), 0o644))

	files, _, err := listColdCache(dir)
	require.NoError(t, err)
	index.resync(files, time.Now())
	assert.Equal(t, int64(64<<10), index.total())
	noteCacheWrite(dir, path, time.Now())
	index.expect(-64 << 10)
	assert.Equal(t, int64(64<<10), index.total())
}

// A walk doesn't see a download being written (it is counted already, and
// must not be evicted), but does see one a crash left behind.
func Test_ListColdCache_LeavesOutRunningDownloads(t *testing.T) {
	dir := t.TempDir()
	for name, age := range map[string]time.Duration{
		"a.parquet": 0, "b.parquet.1.parquet.tmp": 0, "c.parquet.2.parquet.tmp": time.Hour,
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o644))
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, at, at))
	}
	files, _, err := listColdCache(dir)
	require.NoError(t, err)
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = filepath.Base(file.path)
	}
	assert.ElementsMatch(t, []string{"a.parquet", "c.parquet.2.parquet.tmp"}, names)
}

// Filters count as soon as they are downloaded, and make room for themselves:
// a search over many segments fetches GBs of them between two walks.
func Test_LocalFilter_CountsAgainstTheScratchLimit(t *testing.T) {
	ctx := context.Background()
	store, err := NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	scratch.Store(&ScratchShares{Limit: 1 << 30, Cache: 300 << 10})
	t.Cleanup(func() { scratch.Store(nil) })
	filter := filepath.Join(t.TempDir(), "filter")
	require.NoError(t, os.WriteFile(filter, make([]byte, 100<<10), 0o644))
	dir := t.TempDir()
	for range 8 {
		record := &SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", Path: "/nowhere/x.parquet"}
		record.ObjectKey = "logs/" + record.ID.String() + ".parquet"
		require.NoError(t, store.Upload(ctx, record.ObjectKey+BloomSuffix, filter))
		path, err := localFilter(ctx, store, dir, record, BloomSuffix)
		require.NoError(t, err)
		require.FileExists(t, path)
	}
	_, onDisk, err := listColdCache(dir)
	require.NoError(t, err)
	assert.LessOrEqual(t, onDisk, int64(300<<10))
	assert.Equal(t, onDisk, cacheIndexFor(dir).total())
}
