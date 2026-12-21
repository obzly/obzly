package segments

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A sorting merge runs on the CPU share (up to 4 threads); streaming ones
// stay on one, each buffering a single row group.
func Test_ExecGated_SortingStatement_RunsOnTheCompactionThreads(t *testing.T) {
	defer SetCompactionThreads(0)
	SetCompactionThreads(3)
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	compactor.db.SetMaxOpenConns(1)
	path := filepath.Join(t.TempDir(), "threads.parquet")

	threadsDuring := func(sorts bool) int {
		require.NoError(t, compactor.execGated(sorts, fmt.Sprintf(
			"COPY (SELECT current_setting('threads')::INT AS threads) TO '%s' (FORMAT PARQUET)", path)))
		var threads int
		require.NoError(t, compactor.db.QueryRow("SELECT threads FROM read_parquet(?)", path).Scan(&threads))
		return threads
	}

	require.Equal(t, 3, threadsDuring(true))
	require.Equal(t, 1, threadsDuring(false))
	var after int
	require.NoError(t, compactor.db.QueryRow("SELECT current_setting('threads')::INT").Scan(&after))
	require.Equal(t, 1, after)
}

func Test_SetCompactionThreads_Zero_IsTheCPUShareUpToFour(t *testing.T) {
	defer SetCompactionThreads(0)
	SetCompactionThreads(0)
	require.Equal(t, min(runtime.GOMAXPROCS(0), maxCompactorThreads), compactionThreads())
}

// go test -run '^$' -bench BenchmarkMergeSegmentsAt_L1 -benchtime 3x ./internal/storage/segments/
func BenchmarkMergeSegmentsAt_L1(b *testing.B) {
	defer SetCompactionThreads(0)
	for _, threads := range []int{1, 2, 4} {
		b.Run(fmt.Sprintf("threads=%d", threads), func(b *testing.B) {
			SetCompactionThreads(threads)
			compactor, err := NewCompactor(WithSpillDir(b.TempDir()))
			require.NoError(b, err)
			defer func() { _ = compactor.Close() }()
			dir := b.TempDir()
			records := writeMergeInputs(b, compactor, dir, 3, 500_000)
			b.ResetTimer()
			for range b.N {
				merged, err := compactor.MergeSegmentsAt(records, dir, LevelCompacted)
				require.NoError(b, err)
				require.Equal(b, 1_500_000, merged.RowCount)
			}
		})
	}
}
