package query_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// oomExecutor runs fragments of at most limit segments and fails larger ones
// as DuckDB does when they don't fit its memory.
type oomExecutor struct {
	*query.LocalExecutor
	id    string
	limit int
	mu    sync.Mutex
	sizes []int
}

func (o *oomExecutor) ID() string { return o.id }

func (o *oomExecutor) Execute(ctx context.Context, fragment query.Fragment, path string) error {
	o.mu.Lock()
	o.sizes = append(o.sizes, len(fragment.Segments))
	o.mu.Unlock()
	if len(fragment.Segments) > o.limit {
		return errors.New("fragment f: Out of Memory Error: could not allocate block of size 256.0 KiB")
	}
	return o.LocalExecutor.Execute(ctx, fragment, path)
}

// One executor's share over the fragment bound runs as several fragments;
// the merge gives what one query gives.
func Test_Coordinator_ShareOverTheFragmentBound_RunsAsSeveralFragments(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 8, 400)
	for _, record := range records {
		record.SizeBytes = 40 << 20
	}
	query.SetFragmentMaxBytes(100 << 20)
	t.Cleanup(func() { query.SetFragmentMaxBytes(query.DefaultFragmentMaxBytes) })
	db := duckDB(t)
	executor := &sliceRecorder{LocalExecutor: query.NewLocalExecutor("e1", db, nil, "", nil)}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db,
		failingExecutor{id: "local"}, func() []query.Executor { return []query.Executor{executor} }, discard())
	require.NoError(t, err)

	total, page := countAndPage(t, coordinator, records, nil)

	wantTotal, wantPage := singleQuery(t, records)
	require.Equal(t, wantTotal, total)
	require.Equal(t, wantPage, page)
	require.Equal(t, []int{2, 2, 2, 2, 2, 2, 2, 2}, executor.segments, "4 fragments of 2 segments per query")
}

// A fragment that runs out of memory is split in halves, recursively, on
// the same executor, instead of being retried unchanged.
func Test_Coordinator_FragmentRunsOutOfMemory_RunsItsHalves(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 8, 400)
	db := duckDB(t)
	executor := &oomExecutor{LocalExecutor: query.NewLocalExecutor("e1", db, nil, "", nil), id: "e1", limit: 2}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db,
		failingExecutor{id: "local"}, func() []query.Executor { return []query.Executor{executor} }, discard())
	require.NoError(t, err)

	total, page := countAndPage(t, coordinator, records, nil)

	wantTotal, wantPage := singleQuery(t, records)
	require.Equal(t, wantTotal, total)
	require.Equal(t, wantPage, page)
	require.Equal(t, []int{8, 4, 2, 2, 4, 2, 2}, executor.sizes[:7], "8 failed, then its halves and theirs")
}

// In-process, one fragment runs the final SQL itself; out of memory, its
// halves run as plain fragments merged by the final SQL.
func Test_Coordinator_InProcessFragmentRunsOutOfMemory_RunsItsHalvesMerged(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 6, 400)
	db := duckDB(t)
	local := &oomExecutor{LocalExecutor: query.NewLocalExecutor("local", db, nil, "", nil), id: "local", limit: 3}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db, local, nil, discard())
	require.NoError(t, err)

	total, page := countAndPage(t, coordinator, records, nil)

	wantTotal, wantPage := singleQuery(t, records)
	require.Equal(t, wantTotal, total)
	require.Equal(t, wantPage, page)
}

// A single-fragment request (a join that needs every row) is never split.
func Test_Coordinator_SingleFragmentRunsOutOfMemory_IsNotSplit(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 6, 400)
	db := duckDB(t)
	local := &oomExecutor{LocalExecutor: query.NewLocalExecutor("local", db, nil, "", nil), id: "local", limit: 3}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db, local, nil, discard())
	require.NoError(t, err)

	err = coordinator.Query(context.Background(), query.Request{
		Stream: "logs", Segments: records, FragmentSQL: countSQL,
		FragmentArgs: []any{"error", records[0].MinTime}, FinalSQL: countFinalSQL, SingleFragment: true,
	}, func(*sql.Rows) error { return nil })

	require.True(t, query.IsOutOfMemory(err))
	require.Equal(t, []int{6}, local.sizes)
}

type fullDiskExecutor struct {
	failingExecutor
	calls atomic.Int64
}

func (f *fullDiskExecutor) Execute(context.Context, query.Fragment, string) error {
	f.calls.Add(1)
	return errors.New("500: fragment f: " + segments.ErrResultsFull.Error())
}

// Split or retried, it would only fill the next disk as well.
func Test_Coordinator_ResultsFillAnExecutorsDisk_FailsAtOnce(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 6, 400)
	executor := &fullDiskExecutor{failingExecutor: failingExecutor{id: "e1"}}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), duckDB(t),
		failingExecutor{id: "local"}, func() []query.Executor { return []query.Executor{executor} }, discard())
	require.NoError(t, err)

	err = coordinator.Query(context.Background(), query.Request{
		Stream: "logs", Segments: records, FragmentSQL: countSQL,
		FragmentArgs: []any{"error", records[0].MinTime}, FinalSQL: countFinalSQL,
	}, func(*sql.Rows) error { return nil })

	require.ErrorIs(t, err, segments.ErrScratchFull)
	require.Equal(t, int64(1), executor.calls.Load())
	_, refused := query.BudgetRefusal(err)
	require.True(t, refused)
}

type waitingExecutor struct{ failingExecutor }

func (waitingExecutor) Execute(ctx context.Context, _ query.Fragment, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

// The other fragments went on filling disks for a query that had to fail.
func Test_Coordinator_ResultsFillOneExecutorsDisk_StopsTheOtherFragments(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 12, 50)
	executors := []query.Executor{
		&fullDiskExecutor{failingExecutor: failingExecutor{id: "e1"}},
		waitingExecutor{failingExecutor{id: "e2"}},
	}
	require.Len(t, query.Assign(records, executors), 2, "both have a share")
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), duckDB(t),
		failingExecutor{id: "local"}, func() []query.Executor { return executors }, discard())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	err = coordinator.Query(ctx, query.Request{
		Stream: "logs", Segments: records, FragmentSQL: countSQL,
		FragmentArgs: []any{"error", records[0].MinTime}, FinalSQL: countFinalSQL,
	}, func(*sql.Rows) error { return nil })

	require.ErrorIs(t, err, segments.ErrResultsFull)
	require.NoError(t, ctx.Err())
}

// A statement stopped part-way left its file on the full disk.
func Test_LocalExecutor_StatementFails_LeavesNoFile(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 1, 400)
	results := filepath.Join(dir, "results")
	require.NoError(t, os.MkdirAll(results, 0o755))
	path := filepath.Join(results, "a.parquet")
	require.NoError(t, os.WriteFile(filepath.Join(results, "tmp_a.parquet"), []byte("part"), 0o644))

	err := query.NewLocalExecutor("e1", duckDB(t), nil, "", nil).Execute(context.Background(), query.Fragment{
		ID: "f", Stream: "logs", Segments: records, SQL: "SELECT error('stop') FROM " + query.SourcePlaceholder,
	}, path)

	require.ErrorContains(t, err, "stop")
	entries, err := os.ReadDir(results)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// Merge replaces the final SQL and gets every fragment's result.
func Test_Coordinator_Merge_GetsEveryFragmentsResult(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 6, 400)
	db := duckDB(t)
	var calls atomic.Int64
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db,
		query.NewLocalExecutor("local", db, nil, "", nil), nil, discard())
	require.NoError(t, err)
	var total int64

	err = coordinator.Query(context.Background(), query.Request{
		Stream: "logs", Segments: records, FragmentSQL: countSQL, FragmentArgs: []any{"error", records[0].MinTime},
		Merge: func(ctx context.Context, results []string) error {
			calls.Add(1)
			return db.QueryRowContext(ctx, "SELECT sum(n)::BIGINT FROM read_parquet(?)", results).Scan(&total)
		},
	}, nil)

	require.NoError(t, err)
	require.Equal(t, int64(1), calls.Load())
	wantTotal, _ := singleQuery(t, records)
	require.Equal(t, wantTotal, total)
}
