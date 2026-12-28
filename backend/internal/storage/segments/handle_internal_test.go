package segments

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/telemetry"

	"github.com/google/uuid"
	duckdb "github.com/marcboeker/go-duckdb/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// breakDatabase invalidates db's current database the way an internal error
// does, and returns the error of the statement that did it.
func breakDatabase(t *testing.T, db *sql.DB) error {
	t.Helper()
	name := "broken_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := db.Exec(fmt.Sprintf("ATTACH '%s' AS %s; CREATE TABLE %s.t AS SELECT 1 AS v; "+
		"SET debug_checkpoint_abort = 'before_header'; CHECKPOINT %s",
		filepath.Join(t.TempDir(), "broken.db"), name, name, name))
	require.Error(t, err)
	return err
}

func reopened(kind string) float64 {
	return testutil.ToFloat64(telemetry.DuckDBReopened.WithLabelValues(kind))
}

func openTestHandle(t *testing.T, kind string) *Handle {
	t.Helper()
	return openTestHandleCapped(t, kind, 0)
}

// openUnwatchedTestHandle is for tests that expect a broken database to be gone at once:
// with a fixed spill cap, watchSpill never takes a connection, which would keep the
// database open for some milliseconds more.
func openUnwatchedTestHandle(t *testing.T, kind string) *Handle {
	t.Helper()
	return openTestHandleCapped(t, kind, 1_000_000_000)
}

func openTestHandleCapped(t *testing.T, kind string, maxSpill int64) *Handle {
	t.Helper()
	handle, err := OpenHandle(HandleOptions{
		Kind: kind, MemoryLimit: "64MB", Threads: 1, SpillRoot: filepath.Join(t.TempDir(), "spill"),
		MaxSpill: maxSpill, Setup: RegisterNormalizationFunctions,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

func Test_Handle_AfterItsDatabaseBreaks_NextStatementRunsOnANewOneWithTheSameSettings(t *testing.T) {
	handle := openUnwatchedTestHandle(t, "test_heals")
	spillDir, before := handle.SpillDirectory(), reopened("test_heals")

	err := breakDatabase(t, handle.DB)
	require.ErrorContains(t, err, "Checkpoint aborted", "the statement that broke it returns its own error")

	limit, threads := handleSettings(t, handle.DB)
	require.Equal(t, "61.0 MiB", limit)
	require.Equal(t, "1", threads)
	var name string
	require.NoError(t, handle.DB.QueryRow("SELECT obzly_norm_name('a.b')").Scan(&name))
	require.Equal(t, "a_b", name)
	require.InDelta(t, before+1, reopened("test_heals"), 0)

	require.NotEqual(t, spillDir, handle.SpillDirectory())
	require.DirExists(t, handle.SpillDirectory())
	require.NoDirExists(t, spillDir, "the broken database is closed")

	_ = breakDatabase(t, handle.DB)
	require.NoError(t, handle.DB.QueryRow("SELECT obzly_norm_name('a.b')").Scan(&name), "as often as it takes")
	require.InDelta(t, before+2, reopened("test_heals"), 0)
}

func Test_Handle_DatabaseBreaksUnderAHeldConnection_KeepsTheReasonAndTheOpenRows(t *testing.T) {
	handle := openUnwatchedTestHandle(t, "test_held")
	ctx := context.Background()
	spillDir := handle.SpillDirectory()
	held, err := handle.DB.Conn(ctx)
	require.NoError(t, err)
	_, err = held.ExecContext(ctx, "CREATE TEMP TABLE kept AS SELECT 1 AS v")
	require.NoError(t, err)
	rows, err := handle.DB.Query("SELECT * FROM range(5000)")
	require.NoError(t, err)
	require.True(t, rows.Next())

	_ = breakDatabase(t, handle.DB)

	_, err = held.ExecContext(ctx, "SELECT * FROM kept")
	require.ErrorContains(t, err, "database has been invalidated", "not only 'bad connection'")
	var duckErr *duckdb.Error
	require.ErrorAs(t, err, &duckErr)
	require.NoError(t, handle.DB.QueryRow("SELECT 1").Scan(new(int)))
	require.DirExists(t, spillDir, "the rows still use it")

	count := 1
	for rows.Next() {
		count++
	}
	require.NoError(t, rows.Err())
	require.Equal(t, 5000, count)
	require.NoDirExists(t, spillDir, "closed with its last connection")
}

// Another statement usually notices the break before the one that caused it
// returns. That one must not run again: it broke every new database too, and
// the healthy queries stopped each time ran out of retries.
func Test_Handle_DatabaseBreaksUnderConcurrentQueries_BreaksOnceAndEveryOtherIsAnswered(t *testing.T) {
	handle := openTestHandle(t, "test_concurrent")
	before := reopened("test_concurrent")
	stop := make(chan struct{})
	errs := make(chan error, 18)
	var wg sync.WaitGroup
	loop := func(statement string, answered *atomic.Int64) {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := handle.DB.QueryRow(statement).Scan(new(int64)); err != nil {
				errs <- err
				return
			}
			answered.Add(1)
		}
	}
	for range 16 {
		wg.Go(func() { loop("SELECT count(*) FROM range(1000)", new(atomic.Int64)) })
	}
	var long [2]atomic.Int64
	for i := range long {
		wg.Go(func() {
			loop("SELECT count(*) FROM range(20000) a, range(1000) b WHERE (a.range * b.range) % 7 = 3", &long[i])
		})
	}
	const breaks = 20
	for range breaks {
		// A query that three breaks in a row stop does fail.
		for i := range long {
			seen := long[i].Load()
			require.Eventually(t, func() bool { return long[i].Load() > seen || len(errs) > 0 },
				30*time.Second, time.Millisecond)
		}
		err := breakDatabase(t, handle.DB)
		require.ErrorContains(t, err, "Checkpoint aborted")
		require.NotErrorIs(t, err, context.Canceled)
		require.NotContains(t, err.Error(), invalidatedText)
	}
	require.NoError(t, handle.DB.QueryRow("SELECT 1").Scan(new(int)))
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.InDelta(t, before+breaks, reopened("test_concurrent"), 0)
}

// The old database, left to finish beside the new one, used a second
// MemoryLimit; the query executor's is 60% of its pod.
func Test_Handle_DatabaseBreaksUnderALongQuery_StopsItAndRunsItOnTheNewOne(t *testing.T) {
	handle := openTestHandle(t, "test_long")
	spillDir := handle.SpillDirectory()
	const long = "SELECT count(*) FROM range(200000) a, range(20000) b WHERE (a.range * b.range) % 7 = 3"
	type answer struct {
		count int64
		err   error
	}
	answered := make(chan answer, 1)
	go func() {
		var got answer
		got.err = handle.DB.QueryRow(long).Scan(&got.count)
		answered <- got
	}()
	time.Sleep(200 * time.Millisecond)
	select {
	case <-answered:
		t.Fatal("the query must still run when the database breaks")
	default:
	}

	_ = breakDatabase(t, handle.DB)
	require.NoError(t, handle.DB.QueryRow("SELECT 1").Scan(new(int)))
	require.Eventually(t, func() bool {
		_, err := os.Stat(spillDir)
		return os.IsNotExist(err)
	}, 5*time.Second, 5*time.Millisecond, "the broken database closes")
	select {
	case <-answered:
		t.Fatal("the query must still run when the broken database has closed")
	default:
	}
	got := <-answered
	require.NoError(t, got.err)
	require.Positive(t, got.count)
}

func Test_Handle_DatabaseBreaksWithIdleConnections_ClosesThem(t *testing.T) {
	handle := openUnwatchedTestHandle(t, "test_idle_conns")
	ctx := context.Background()
	spillDir := handle.SpillDirectory()
	first, err := handle.DB.Conn(ctx)
	require.NoError(t, err)
	second, err := handle.DB.Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, first.Close())
	require.NoError(t, second.Close())
	require.Equal(t, 2, handle.DB.Stats().Idle)

	_ = breakDatabase(t, handle.DB)
	held, err := handle.DB.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = held.Close() }()
	_, err = held.ExecContext(ctx, "SELECT 1")
	require.Error(t, err)
	require.NoDirExists(t, spillDir)
}

func Test_Handle_CallerCancels_ReturnsItsCancellation(t *testing.T) {
	handle := openTestHandle(t, "test_cancel")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := handle.DB.QueryRowContext(ctx, "SELECT count(*) FROM range(200000) a, range(20000) b "+
		"WHERE (a.range * b.range) % 7 = 3").Scan(new(int64))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.InDelta(t, 0, reopened("test_cancel"), 0)
}

func Test_Handle_DeadlinePassesWhileStopping_ReturnsTheDeadline(t *testing.T) {
	handle := openTestHandle(t, "test_deadline")
	held, err := handle.DB.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.NoError(t, held.Raw(func(driverConn any) error {
		conn, ok := driverConn.(*handleConn)
		require.True(t, ok)
		_, err := untilBroken(ctx, conn, func(running context.Context) (struct{}, error) {
			conn.database.setDown(&duckdb.Error{Type: duckdb.ErrorTypeFatal, Msg: invalidatedText})
			<-running.Done()
			<-ctx.Done()
			return struct{}{}, errors.Join(running.Err(), &duckdb.Error{Type: duckdb.ErrorTypeInterrupt})
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, driver.ErrBadConn)
		return nil
	}))
}

func Test_Handle_DatabaseBreaksUnderAPreparedStatement_RunsItOnTheNewOne(t *testing.T) {
	handle := openTestHandle(t, "test_prepared")
	before := reopened("test_prepared")
	stmt, err := handle.DB.Prepare("SELECT ?::BIGINT + 1")
	require.NoError(t, err)
	defer func() { _ = stmt.Close() }()
	var got int64
	require.NoError(t, stmt.QueryRow(1).Scan(&got))
	require.EqualValues(t, 2, got)

	_ = breakDatabase(t, handle.DB)
	require.NoError(t, stmt.QueryRow(2).Scan(&got))
	require.EqualValues(t, 3, got)
	_, err = stmt.Exec(3)
	require.NoError(t, err)
	require.InDelta(t, before+1, reopened("test_prepared"), 0)
}

func Test_Handle_AfterClose_RefusesAndRemovesItsSpillDirectory(t *testing.T) {
	handle := openTestHandle(t, "test_closed")
	spillDir := handle.SpillDirectory()
	require.NoError(t, handle.DB.QueryRow("SELECT 1").Scan(new(int)))
	require.NoError(t, handle.Close())
	require.Error(t, handle.DB.Ping())
	require.NoDirExists(t, spillDir)
}

func Test_OpenHandle_SetupFails_ReturnsTheErrorAndLeavesNothing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "spill")
	_, err := OpenHandle(HandleOptions{Kind: "test_setup", SpillRoot: root, Setup: func(db *sql.DB) error {
		_, err := db.Exec("SET no_such_setting = 1")
		return err
	}})
	require.ErrorContains(t, err, "no_such_setting")
	left, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, left)
}

func Test_Writer_AfterTheSharedDatabaseBreaks_WritesTheNextSegment(t *testing.T) {
	schema := Schema{Stream: "test_broken_writer", Columns: []ColumnDef{{Name: "v", Type: "BIGINT"}}}
	writer, err := NewWriter(t.TempDir(), schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	db, err := writerHandle.acquire(writer.spillRoot)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writerHandle.release() })
	_ = breakDatabase(t, db)

	now := time.Now().UTC()
	segment, err := writer.writeSegment(uuid.New(), [][]any{{int64(1)}, {int64(2)}}, 16, now, now)
	require.NoError(t, err)
	require.FileExists(t, segment.Path)
	require.Equal(t, int64(2), int64(segment.RowCount))
}

// Pods run on a read-only root, where DuckDB's default spill directory
// (.tmp in the working directory) can't be created.
func Test_ColumnRanges_WideFooterOnAReadOnlyWorkingDirectory_ReadsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wide.parquet")
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	columns := make([]string, 300)
	for i := range columns {
		columns[i] = fmt.Sprintf("%d AS column_%d", i, i)
	}
	_, err = db.Exec(fmt.Sprintf("COPY (SELECT %s FROM range(1000000)) TO '%s' (FORMAT PARQUET, ROW_GROUP_SIZE 2048)",
		strings.Join(columns, ", "), path))
	require.NoError(t, err)

	readOnly := t.TempDir()
	require.NoError(t, os.Chmod(readOnly, 0o555))
	t.Chdir(readOnly)
	ranges, total, err := columnRanges(path, []string{"column_7", "column_299"})
	require.NoError(t, err)
	require.NotEmpty(t, ranges)
	require.Positive(t, total)
}
