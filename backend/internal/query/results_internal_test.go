package query

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// DuckDB leaves a slow fragment's file empty, as old as its start, until
// rows come out. Removed then, the finished result was gone.
func Test_RemoveExpiredResults_KeepsWhatIsStillBeingWritten(t *testing.T) {
	dir := t.TempDir()
	started := time.Now().Add(-time.Hour)
	running, left := resultPath(dir, "running"), resultPath(dir, "left")
	unfinished := filepath.Join(dir, "tmp_running.parquet")
	for _, path := range []string{running, unfinished, left} {
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		require.NoError(t, os.Chtimes(path, started, started))
	}
	_, done := segments.StopWhenFull(context.Background(), "", running)

	removeExpiredResults(dir, resultTTL)

	require.FileExists(t, running)
	require.FileExists(t, unfinished)
	require.NoFileExists(t, left)

	done()
	removeExpiredResults(dir, resultTTL)
	require.NoFileExists(t, running)
}
