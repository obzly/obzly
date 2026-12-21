package query_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/query"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/memblob"
)

// emptyCatalog lists no segment: everything was replaced since planning.
type emptyCatalog struct{}

func (emptyCatalog) Listed([]*segments.SegmentRecord) (map[uuid.UUID]bool, error) {
	return map[uuid.UUID]bool{}, nil
}

// staleExecutor answers every fragment as planned on replaced segments.
type staleExecutor struct {
	id    string
	calls *atomic.Int64
}

func (s staleExecutor) ID() string { return s.id }

func (s staleExecutor) Execute(context.Context, query.Fragment, string) error {
	s.calls.Add(1)
	return fmt.Errorf("executor %s: %w", s.id, segments.ErrStaleSegments)
}

// A fragment whose segment left the catalog and lost its data used to
// answer "empty", and those steps vanished from the result.
func Test_LocalExecutor_SegmentReplacedSincePlanning_ReturnsErrStaleSegments(t *testing.T) {
	dir := t.TempDir()

	err := query.NewLocalExecutor("local", duckDB(t), nil, "", emptyCatalog{}).Execute(context.Background(),
		query.Fragment{
			ID: "replaced", Stream: "logs",
			Segments: []*segments.SegmentRecord{
				{ID: uuid.New(), Stream: "logs", Path: filepath.Join(dir, "merged-away.parquet")},
			},
			SQL: "SELECT count(*) FROM " + query.SourcePlaceholder,
		}, filepath.Join(dir, "result.parquet"))

	require.ErrorIs(t, err, segments.ErrStaleSegments)
}

// A fetch that fails for any other reason (a network error, a full disk)
// fails the fragment, so the coordinator retries it on another executor.
func Test_LocalExecutor_SegmentFetchFails_FailsRatherThanAnsweringEmpty(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := segments.NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	record := writeSegments(t, dir, 1, 10)[0]
	record.ObjectKey = "stale-test/" + record.ID.String() + ".parquet"
	require.NoError(t, store.Upload(ctx, record.ObjectKey, record.Path))
	record.Path = filepath.Join(dir, "not-here.parquet")
	cacheDir := filepath.Join(dir, "cache-is-a-file")
	require.NoError(t, os.WriteFile(cacheDir, nil, 0o644))

	err = query.NewLocalExecutor("local", duckDB(t), store, cacheDir, emptyCatalog{}).Execute(ctx, query.Fragment{
		ID: "unfetchable", Stream: record.Stream, Segments: []*segments.SegmentRecord{record},
		SQL: "SELECT count(*) FROM " + query.SourcePlaceholder,
	}, filepath.Join(dir, "result.parquet"))

	require.Error(t, err)
	require.NotErrorIs(t, err, query.ErrNoFiles)
	require.NotErrorIs(t, err, segments.ErrStaleSegments)
}

// Stale segments are gone for every executor, so the coordinator fails the
// query at once instead of retrying elsewhere or answering without them.
func Test_Coordinator_StaleSegments_FailsTheQueryWithoutRetrying(t *testing.T) {
	dir := t.TempDir()
	records := writeSegments(t, dir, 4, 100)
	db := duckDB(t)
	var remoteCalls, localCalls atomic.Int64
	remote := []query.Executor{
		staleExecutor{id: "e1", calls: &remoteCalls}, staleExecutor{id: "e2", calls: &remoteCalls},
	}
	coordinator, err := query.NewCoordinator(filepath.Join(dir, "results"), db,
		staleExecutor{id: "local", calls: &localCalls}, func() []query.Executor { return remote }, discard())
	require.NoError(t, err)

	err = coordinator.Query(context.Background(), query.Request{
		Stream:   "logs",
		Slices:   []query.Slice{{Segments: records, SQL: "SELECT count(*) AS n FROM " + query.SourcePlaceholder}},
		FinalSQL: "SELECT * FROM " + query.ResultsPlaceholder,
	}, func(*sql.Rows) error { return nil })

	require.ErrorIs(t, err, segments.ErrStaleSegments)
	require.Equal(t, int64(1), remoteCalls.Load(), "no other executor can read a replaced segment")
	require.Zero(t, localCalls.Load())
}

// A served executor's stale answer keeps its meaning across NATS.
func Test_RemoteExecutor_StaleSegments_ComeBackAsErrStaleSegments(t *testing.T) {
	client := startBroker(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	var calls atomic.Int64
	go func() {
		served <- query.Serve(ctx, query.ServeConfig{
			Conn: client.Conn, ResultsDir: t.TempDir(), ListenAddr: "127.0.0.1:0", Token: "secret",
			Concurrency: 1, Log: discard(), Executor: staleExecutor{id: "served", calls: &calls},
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	registry := query.NewRegistry(client.Conn, "secret", nil, discard())
	require.Eventually(t, func() bool { return len(registry.Executors()) == 1 }, 10*time.Second, 100*time.Millisecond)

	err := registry.Executors()[0].Execute(context.Background(),
		query.Fragment{ID: uuid.NewString(), Stream: "logs", SQL: "SELECT 1"},
		filepath.Join(t.TempDir(), "r.parquet"))

	require.ErrorIs(t, err, segments.ErrStaleSegments)
	require.Equal(t, int64(1), calls.Load())
}
