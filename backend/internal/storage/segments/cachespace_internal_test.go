package segments

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The volume caps the cache when the setting is larger than it can hold.
func Test_ColdCacheLimit_IsTheSettingOrAShareOfTheVolume(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache", "not-created-yet")

	assert.Equal(t, int64(1<<20), ColdCacheLimit(dir, 1<<20))
	if total, _, ok := diskSpace(existingDir(dir)); ok {
		assert.Equal(t, int64(float64(total)*coldCacheVolumeShare), ColdCacheLimit(dir, math.MaxInt64))
	}
}

// A download short of room evicts the least recently used files first, and
// only as many as it needs.
func Test_FreeColdCache_EvictsTheOldestFilesUntilEnoughIsFree(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		path := filepath.Join(dir, "logs", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, make([]byte, 64<<10), 0o644))
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, at, at))
		return path
	}
	oldest, older, newest := write("a.parquet", 3*time.Hour), write("b.parquet", 2*time.Hour),
		write("c.parquet", time.Minute)

	require.NoError(t, freeColdCache(dir, 32<<10))

	assert.NoFileExists(t, oldest)
	assert.FileExists(t, older)
	assert.FileExists(t, newest)
}
