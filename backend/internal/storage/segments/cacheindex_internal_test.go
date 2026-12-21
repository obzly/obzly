package segments

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeCached(t testing.TB, dir, name string, size int, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, "logs", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o644))
	at := time.Now().Add(-age)
	require.NoError(t, os.Chtimes(path, at, at))
	return path
}

// A download short of room used to walk the whole cache under makeRoomMu;
// now only the first one does, and later downloads and hits keep the index.
func Test_FreeColdCache_WalksTheCacheOnce_ThenEvictsFromTheIndex(t *testing.T) {
	dir := t.TempDir()
	walks := 0
	walkColdCache = func(cacheDir string) ([]cachedSegmentFile, int64, error) {
		walks++
		return listColdCache(cacheDir)
	}
	defer func() { walkColdCache = listColdCache }()
	oldest := writeCached(t, dir, "a.parquet", 64<<10, 3*time.Hour)
	reread := writeCached(t, dir, "b.parquet", 64<<10, 2*time.Hour)
	newest := writeCached(t, dir, "c.parquet", 64<<10, time.Hour)

	require.NoError(t, freeColdCache(dir, 32<<10))
	assert.NoFileExists(t, oldest)

	// A query reads b again, and a download adds d.
	noteCacheUse(dir, reread, time.Now())
	downloaded := writeCached(t, dir, "d.parquet", 64<<10, 0)
	noteCacheUse(dir, downloaded, time.Now())
	require.NoError(t, freeColdCache(dir, 32<<10))

	assert.NoFileExists(t, newest, "least recently used once b was read again")
	assert.FileExists(t, reread)
	assert.FileExists(t, downloaded)
	assert.Equal(t, 1, walks)
}

func Test_FreeColdCache_FromTheIndex_SkipsFilesARunningQueryHolds(t *testing.T) {
	dir := t.TempDir()
	held := writeCached(t, dir, "a.parquet", 64<<10, 2*time.Hour)
	other := writeCached(t, dir, "b.parquet", 64<<10, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	holdUntilDone(ctx)(held)

	require.NoError(t, freeColdCache(dir, 32<<10))

	assert.FileExists(t, held)
	assert.NoFileExists(t, other)
}

// The periodic walk resyncs the index, keeping a download that raced it.
func Test_EvictColdCache_ResyncsTheIndex(t *testing.T) {
	dir := t.TempDir()
	untracked := writeCached(t, dir, "a.parquet", 64<<10, time.Hour)
	require.NoError(t, freeColdCache(dir, 0)) // seeds
	late := writeCached(t, dir, "b.parquet", 64<<10, 2*time.Hour)

	require.NoError(t, EvictColdCache(dir, 1<<30))
	require.NoError(t, freeColdCache(dir, 32<<10))

	assert.NoFileExists(t, late, "the walk found it")
	assert.FileExists(t, untracked)
}

// go test -run Test_FreeColdCache_Timing -v (OBZLY_MEASURE=1): a makeRoom
// eviction over 20,000 cached files, walking vs from the index.
func Test_FreeColdCache_Timing(t *testing.T) {
	if os.Getenv("OBZLY_MEASURE") == "" {
		t.Skip("measurement only")
	}
	dir := t.TempDir()
	for i := range 20_000 {
		writeCached(t, dir, fmt.Sprintf("%05d.parquet", i), 1024, time.Duration(20_000-i)*time.Second)
	}
	started := time.Now()
	files, total, err := listColdCache(dir)
	require.NoError(t, err)
	require.NoError(t, evictOldest(files, total, total-4096, func(string) {}))
	walked := time.Since(started)

	require.NoError(t, freeColdCache(dir, 4096)) // seeds the index
	started = time.Now()
	require.NoError(t, freeColdCache(dir, 4096))
	indexed := time.Since(started)
	t.Logf("evicting 4 KB from 20,000 cached files: walk %s, index %s", walked, indexed)
}
