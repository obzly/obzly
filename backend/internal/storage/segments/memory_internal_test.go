package segments

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_HandleMemoryLimit_ReadsTheContainerLimit(t *testing.T) {
	dir := t.TempDir()
	original := cgroupLimitFiles
	t.Cleanup(func() { cgroupLimitFiles = original })
	cases := []struct {
		name, content, want string
	}{
		{"cgroup v2 limit", "2147483648\n", "819MB"},
		{"cgroup v2 no limit", "max\n", ""},
		{"cgroup v1 no limit", "9223372036854771712\n", ""},
	}
	for _, tc := range cases {
		path := filepath.Join(dir, tc.name)
		require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o644))
		cgroupLimitFiles = []string{path}

		require.Equal(t, tc.want, HandleMemoryLimit(0.4), tc.name)
	}
	cgroupLimitFiles = []string{filepath.Join(dir, "missing")}
	require.Empty(t, HandleMemoryLimit(0.4), "no cgroup file: DuckDB's default")
}

// A pod with an 8 GiB limit on a 4 GiB machine sized itself for 8 GiB and was
// evicted.
func Test_ContainerMemoryLimit_LimitOverTheMachine_FollowsTheMachine(t *testing.T) {
	const gib = int64(1) << 30
	dir := t.TempDir()
	originalLimits, originalMemInfo := cgroupLimitFiles, memInfoFile
	t.Cleanup(func() { cgroupLimitFiles, memInfoFile = originalLimits, originalMemInfo })
	limitFile, memInfo := filepath.Join(dir, "memory.max"), filepath.Join(dir, "meminfo")
	cgroupLimitFiles, memInfoFile = []string{limitFile}, memInfo
	cases := []struct {
		name, limit string
		machine     int64
		want        int64
		over        bool
	}{
		{"limit over the machine", "8589934592", 4 * gib, 3 * gib, true},
		{"over a large machine: at most 4 GiB kept free", "137438953472", 64 * gib, 60 * gib, true},
		{"limit under the machine", "4294967296", 16 * gib, 4 * gib, false},
		{"limit is the machine", "4294967296", 4 * gib, 4 * gib, false},
		{"no limit", "max", 4 * gib, 0, false},
	}
	for _, tc := range cases {
		require.NoError(t, os.WriteFile(limitFile, []byte(tc.limit+"\n"), 0o644))
		content := fmt.Sprintf("MemTotal:       %d kB\nMemFree:          123456 kB\n", tc.machine>>10)
		require.NoError(t, os.WriteFile(memInfo, []byte(content), 0o644))

		require.Equal(t, tc.want, ContainerMemoryLimit(), tc.name)
		_, machine, over := LimitOverMachine()
		require.Equal(t, tc.machine, machine, tc.name)
		require.Equal(t, tc.over, over, tc.name)
	}

	require.NoError(t, os.WriteFile(limitFile, []byte("8589934592\n"), 0o644))
	memInfoFile = filepath.Join(dir, "missing")
	require.Equal(t, 8*gib, ContainerMemoryLimit(), "the machine's memory is unknown")
}

func Test_MemoryLimitBytes_ReadsSizesTheWayDuckDBDoes(t *testing.T) {
	cases := map[string]int64{
		"1GB": 1_000_000_000, "512MB": 512_000_000, "819MB": 819_000_000, "1.5GB": 1_500_000_000,
		"256MiB": 256 << 20, "2 GiB": 2 << 30, "64mb": 64_000_000, "": 0, "lots": 0, "12XB": 0,
		"20G": 20_000_000_000, "50 g": 50_000_000_000, "20 gigabytes": 20_000_000_000, "1T": 1_000_000_000_000,
	}
	for limit, want := range cases {
		require.Equal(t, want, MemoryLimitBytes(limit), limit)
	}
}

func Test_SetHandleLimits_CapsMemoryAndThreadsWithoutSpilling(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	require.NoError(t, SetHandleLimits(db, metadataMemoryLimit, metadataThreads))

	limit, threads := handleSettings(t, db)
	require.Equal(t, "30.5 MiB", limit)
	require.Equal(t, "1", threads)
}

func Test_NewWriter_WritersShareOneCappedHandle_AndFlushAfterItsSpillDirectoryWasRemoved(t *testing.T) {
	schema := Schema{Stream: "test_capped_writer", Columns: []ColumnDef{{Name: "v", Type: "BIGINT"}}}
	first, err := NewWriter(t.TempDir(), schema)
	require.NoError(t, err)
	second, err := NewWriter(t.TempDir(), schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	db, err := writerHandle.acquire(first.spillRoot)
	require.NoError(t, err)
	limit, threads := handleSettings(t, db)
	require.Equal(t, "366.2 MiB", limit, "WriterMemoryLimit, not 80% of RAM")
	require.Equal(t, "2", threads)
	require.NoError(t, writerHandle.release())
	require.NoError(t, first.Close())

	// The query tail empties its directory after opening its writers, and the
	// shared spill directory may be under it.
	require.NoError(t, os.RemoveAll(writerHandle.spillDirectory()))
	now := time.Now().UTC()
	segment, err := second.writeSegment(uuid.New(), [][]any{{int64(1)}, {int64(2)}}, 16, now, now)
	require.NoError(t, err, "one writer's Close leaves the shared handle open for the others")
	require.FileExists(t, segment.Path)
	require.DirExists(t, writerHandle.spillDirectory())
}

func Test_SharedHandle_LastReleaseClosesTheDatabaseAndRemovesItsSpillDirectory(t *testing.T) {
	handle := &sharedHandle{kind: "test_shared", limit: "64MB", threads: 1}
	root := filepath.Join(t.TempDir(), "spill")

	first, err := handle.acquire(root)
	require.NoError(t, err)
	second, err := handle.acquire(filepath.Join(t.TempDir(), "elsewhere"))
	require.NoError(t, err)
	require.Same(t, first, second)
	spillDir := handle.spillDirectory()
	require.Equal(t, root, filepath.Dir(spillDir), "the first acquire chooses the spill directory")

	require.NoError(t, handle.release())
	require.NoError(t, first.Ping(), "still open while referenced")
	require.NoError(t, handle.release())
	require.Error(t, first.Ping(), "closed with the last reference")
	require.NoDirExists(t, spillDir)
	require.Error(t, handle.release(), "more releases than acquires")

	reopened, err := handle.acquire(root)
	require.NoError(t, err)
	require.NotSame(t, first, reopened)
	require.NoError(t, handle.release())
}

func Test_NewCompactor_SharedHandle_OneDatabaseForEveryStream(t *testing.T) {
	logs, err := NewCompactor(WithSpillDir(t.TempDir()), WithSharedHandle())
	require.NoError(t, err)
	t.Cleanup(func() { _ = logs.Close() })
	spans, err := NewCompactor(WithSpillDir(t.TempDir()), WithSharedHandle())
	require.NoError(t, err)
	t.Cleanup(func() { _ = spans.Close() })

	require.Same(t, logs.db, spans.db)
	require.Same(t, logs.gate, spans.gate)
	limit, threads := handleSettings(t, logs.db)
	require.Equal(t, "953.6 MiB", limit)
	require.Equal(t, "1", threads)
	var preserveOrder string
	require.NoError(t, logs.db.QueryRow("SELECT current_setting('preserve_insertion_order')::VARCHAR").
		Scan(&preserveOrder))
	require.Equal(t, "false", preserveOrder)
}

func Test_CompactorGate_ASortWaitsForStreamingStatements_WhichStillRunTogether(t *testing.T) {
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	ctx := context.Background()

	// Two streaming statements in flight.
	require.NoError(t, compactor.gate.Acquire(ctx, streamingWeight))
	require.NoError(t, compactor.gate.Acquire(ctx, streamingWeight))
	require.True(t, compactor.gate.TryAcquire(streamingWeight), "a third streaming one joins them")
	compactor.gate.Release(streamingWeight)

	sorted := make(chan error, 1)
	go func() { sorted <- compactor.execGated(true, "SELECT 1") }()
	select {
	case <-sorted:
		t.Fatal("a sort must wait for the streaming statements")
	case <-time.After(100 * time.Millisecond):
	}
	compactor.gate.Release(2 * streamingWeight)
	select {
	case err := <-sorted:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the sort never ran")
	}
}

func Test_NewTokenBlooms_LogsAndAILogsShareOneDatabase(t *testing.T) {
	logs, err := NewTokenBlooms(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = logs.Close() })
	aiLogs, err := NewTokenBlooms(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = aiLogs.Close() })

	db, err := bloomHandle.acquire(logs.spillRoot)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bloomHandle.release() })
	other, err := bloomHandle.acquire(aiLogs.spillRoot)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bloomHandle.release() })
	require.Same(t, db, other)
	limit, _ := handleSettings(t, db)
	require.Equal(t, "366.2 MiB", limit)
}

// A quiet worker kept its writer and token filter databases, and what
// DuckDB had cached in them, open for good; they close once idle, and
// return freed memory after each task.
func Test_SharedHandle_IdleAfterTheLastRelease_ClosesUnlessAcquiredAgain(t *testing.T) {
	handle := &sharedHandle{kind: "test_idle", limit: "64MB", threads: 1, idleAfter: 100 * time.Millisecond}
	root := filepath.Join(t.TempDir(), "spill")
	db, err := handle.acquire(root)
	require.NoError(t, err)
	var flush, background string
	require.NoError(t, db.QueryRow(`SELECT current_setting('allocator_flush_threshold'),
		current_setting('allocator_background_threads')::VARCHAR`).Scan(&flush, &background))
	require.Equal(t, "30.5 MiB", flush)
	require.Equal(t, "true", background)

	require.NoError(t, handle.release())
	again, err := handle.acquire(root)
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	require.Same(t, db, again, "reused while idle")
	require.NoError(t, db.Ping(), "an acquire cancels the idle close")
	spillDir := handle.spillDirectory()
	require.NoError(t, handle.release())

	// The idle close removes the spill directory just after closing the database.
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(spillDir)
		return db.Ping() != nil && os.IsNotExist(statErr)
	}, 2*time.Second, 20*time.Millisecond, "closed once idle, its spill directory gone")
	reopened, err := handle.acquire(root)
	require.NoError(t, err)
	require.NoError(t, reopened.Ping())
	require.NoError(t, handle.release())
}

func Test_ConfigureMemory_CapsTheHandle(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	spillDir, err := ConfigureMemory(db, "819MB", filepath.Join(t.TempDir(), "spill"))
	require.NoError(t, err)

	var limit, maxTemp string
	require.NoError(t, db.QueryRow(
		"SELECT current_setting('memory_limit'), current_setting('max_temp_directory_size')",
	).Scan(&limit, &maxTemp))
	require.Equal(t, "781.0 MiB", limit)
	require.Equal(t, "7.4 GiB", maxTemp, "spill capped at DefaultMaxSpillSize, not 90% of the disk")
	require.DirExists(t, spillDir)

	noLimitDir, err := ConfigureMemory(db, "", t.TempDir())
	require.NoError(t, err)
	var tempDir string
	require.NoError(t, db.QueryRow("SELECT current_setting('temp_directory')").Scan(&tempDir))
	require.Equal(t, noLimitDir, tempDir, "no limit: still not .tmp in the working directory")
}

func Test_ConfigureMemory_EachHandleSpillsToItsOwnDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "spill")
	stale := filepath.Join(root, spillDirPrefix+"left-by-a-killed-process")
	require.NoError(t, os.MkdirAll(stale, 0o755))
	unrelated := filepath.Join(root, "token-bloom-logs")
	require.NoError(t, os.MkdirAll(unrelated, 0o755))

	dirs := make([]string, 0, 2)
	for range 2 {
		db, err := sql.Open("duckdb", "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		dir, err := ConfigureMemory(db, "256MB", root)
		require.NoError(t, err)

		var tempDir string
		require.NoError(t, db.QueryRow("SELECT current_setting('temp_directory')").Scan(&tempDir))
		require.Equal(t, dir, tempDir)
		require.Equal(t, root, filepath.Dir(dir))
		dirs = append(dirs, dir)
	}

	require.NotEqual(t, dirs[0], dirs[1])
	require.DirExists(t, dirs[0], "the second handle's sweep must not remove the first's directory")
	require.NoDirExists(t, stale)
	require.DirExists(t, unrelated)
}

// handleSettings is db's memory_limit and threads.
func handleSettings(t *testing.T, db *sql.DB) (limit, threads string) {
	t.Helper()
	require.NoError(t, db.QueryRow(
		"SELECT current_setting('memory_limit'), current_setting('threads')::VARCHAR",
	).Scan(&limit, &threads))
	return limit, threads
}

// DuckDB counts only part of the memory it takes from the OS, so what a process
// holds outside Go is measured.
func Test_NativeMemory_IsWhatTheProcessHoldsOutsideGo(t *testing.T) {
	original := processStatusFile
	t.Cleanup(func() { processStatusFile = original })
	processStatusFile = filepath.Join(t.TempDir(), "status")
	require.Zero(t, NativeMemory(), "unknown")

	require.NoError(t, os.WriteFile(processStatusFile,
		[]byte("VmRSS:\t104858000 kB\nRssAnon:\t104857600 kB\nRssFile:\t     400 kB\n"), 0o600))

	native := NativeMemory()
	require.Less(t, native, int64(100<<30))
	require.Greater(t, native, int64(90<<30), "all but this test's Go heap")
}

// Opening any database turned the process-wide setting off again, and a worker
// kept 300 to 700 MB of memory DuckDB had freed for minutes at a time.
func Test_ReturnFreedMemory_AfterAnotherDatabaseOpened_FreedMemoryGoesBack(t *testing.T) {
	if _, err := os.Stat(processStatusFile); err != nil {
		t.Skip("needs /proc and DuckDB's Linux allocator")
	}
	require.NoError(t, ReturnFreedMemory())
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	before := NativeMemory()
	_, err = db.Exec("CREATE TABLE t AS SELECT md5(i::VARCHAR) || md5((i + 1)::VARCHAR) AS s FROM range(3000000) r(i)")
	require.NoError(t, err)
	_, err = db.Exec("DROP TABLE t")
	require.NoError(t, err)

	require.NoError(t, ReturnFreedMemory())

	require.Eventually(t, func() bool { return NativeMemory() < before+100<<20 }, 15*time.Second, 200*time.Millisecond)
}

func Test_MaxRawBytesWithin_SmallPodsMergeLessAtOnce(t *testing.T) {
	for container, want := range map[int64]int64{
		1 << 30: 71_000_000, 2 << 30: 143_000_000, 3 << 30: 214_000_000, 5 << 30: 256 << 20, 16 << 30: 256 << 20,
	} {
		limit := ContainerShare(container, 1.0/5, 200_000_000, 1_000_000_000)
		require.InDelta(t, want, maxRawBytesWithin(limit), 6_000_000, limit)
	}
}

// Only the process's own memory was counted, though the kernel kills for the
// container's. Page cache it can take back is none of it.
func Test_ContainerMemoryUsed_CountsWhatTheKernelCannotTakeBack(t *testing.T) {
	originalFiles, originalStatus := cgroupUsageFiles, processStatusFile
	t.Cleanup(func() { cgroupUsageFiles, processStatusFile = originalFiles, originalStatus })
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	processStatusFile = write("status", "RssAnon:\t  409600 kB\n") // 400 MiB
	missing := cgroupUsage{used: filepath.Join(dir, "missing"), stat: filepath.Join(dir, "missing")}
	v2, v1 := originalFiles[0], originalFiles[1]
	v2.used, v2.stat = write("v2", "996147200\n"), // 950 MiB
		write("v2.stat", "anon 1\nfile 1\nshmem 1\ninactive_file 209715200\nactive_file 104857600\n"+
			"slab_reclaimable 52428800\nslab_unreclaimable 1\n")
	v1.used, v1.stat = write("v1", "838860800\n"), // 800 MiB
		write("v1.stat", "inactive_file 1\nactive_file 1\ntotal_inactive_file 104857600\ntotal_active_file 104857600\n")

	for name, test := range map[string]struct {
		files []cgroupUsage
		want  int64
	}{
		"cgroup v2":          {[]cgroupUsage{v2, missing}, 600 << 20},
		"cgroup v1":          {[]cgroupUsage{missing, v1}, 600 << 20},
		"no cgroup files":    {[]cgroupUsage{missing, missing}, 400 << 20},
		"no memory.stat":     {[]cgroupUsage{{used: v2.used, stat: missing.stat}}, 400 << 20},
		"less than its own":  {[]cgroupUsage{{used: write("low", "1048576"), stat: v2.stat}}, 400 << 20},
		"unreadable content": {[]cgroupUsage{{used: write("bad", "max"), stat: v2.stat}}, 400 << 20},
	} {
		cgroupUsageFiles = test.files
		require.Equal(t, test.want, containerMemoryUsed(), name)
	}
}

func Test_MemoryBusy_ContainerNearItsLimit_CountsMoreThanTheProcess(t *testing.T) {
	originalFiles, originalStatus, originalLimits := cgroupUsageFiles, processStatusFile, cgroupLimitFiles
	originalMerge, originalMemInfo := compactorMemoryLimit, memInfoFile
	t.Cleanup(func() {
		cgroupUsageFiles, processStatusFile, cgroupLimitFiles = originalFiles, originalStatus, originalLimits
		compactorMemoryLimit, memInfoFile = originalMerge, originalMemInfo
	})
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	cgroupLimitFiles, compactorMemoryLimit = []string{file("limit", "1073741824")}, "214MB"
	memInfoFile = filepath.Join(dir, "missing")
	processStatusFile = file("status", "RssAnon:\t  634766 kB\n") // 650 MB, as before a kill
	cgroupUsageFiles = nil
	require.False(t, memoryBusy())

	cgroupUsageFiles = []cgroupUsage{{used: file("used", "700000000"), stat: file("stat", "")}}
	require.True(t, memoryBusy())
}
