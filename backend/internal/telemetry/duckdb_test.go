package telemetry_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"obzly/internal/telemetry"

	_ "github.com/marcboeker/go-duckdb/v2"
	"github.com/stretchr/testify/require"
)

func Test_DuckDBCollector_ReportsRegisteredHandlesUntilUnregistered(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE t AS SELECT range AS i, repeat('x', 100) AS s FROM range(100000)`)
	require.NoError(t, err)

	telemetry.RegisterDuckDB("test_handle", db, 256<<20)
	require.Positive(t, duckDBMemory(t, "test_handle"), "an in-memory table uses DuckDB memory")
	require.Equal(t, float64(256<<20), duckDBGauge(t, "obzly_duckdb_memory_limit_bytes", "test_handle"))

	telemetry.UnregisterDuckDB(db)
	require.Equal(t, -1.0, duckDBMemory(t, "test_handle"), "unregistered handles are not reported")
	require.Equal(t, -1.0, duckDBGauge(t, "obzly_duckdb_memory_limit_bytes", "test_handle"))
}

func Test_DuckDBCollector_HandleThatCantAnswer_ReportsItsLastReading(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE t AS SELECT range AS i, repeat('x', 100) AS s FROM range(100000)`)
	require.NoError(t, err)
	telemetry.RegisterDuckDB("test_busy_handle", db, 0)
	defer telemetry.UnregisterDuckDB(db)
	before := duckDBMemory(t, "test_busy_handle")
	require.Positive(t, before)

	require.NoError(t, db.Close()) // every query now fails, as one past the scrape timeout does

	require.Equal(t, before, duckDBMemory(t, "test_busy_handle"), "the series stays, at its last reading")
}

// duckdb_memory()'s temporary_storage_bytes keeps what a statement had spilled
// when it ran out of memory: the metric only ever grew, past the disk's size.
func Test_DuckDBCollector_TemporaryStorage_IsWhatIsOnDiskNow(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer db.Close()
	for _, setting := range []string{
		fmt.Sprintf("SET temp_directory = '%s'", t.TempDir()), "SET memory_limit = '200MB'", "SET threads = 4",
		"SET preserve_insertion_order = false",
	} {
		_, err = db.Exec(setting)
		require.NoError(t, err)
	}
	telemetry.RegisterDuckDB("test_spill", db, 200_000_000)
	defer telemetry.UnregisterDuckDB(db)
	spilled := func() float64 { return duckDBGauge(t, "obzly_duckdb_temporary_storage_bytes", "test_spill") }
	const wideRows = `SELECT random() AS k, array_to_string([md5(random()::VARCHAR || n) FOR n IN range(33)], ' ') AS s
		FROM range(250000)`

	_, err = db.Exec("CREATE TEMP TABLE spilling AS " + wideRows)
	require.NoError(t, err)
	require.Greater(t, spilled(), float64(50_000_000), "a table past the memory limit is partly on disk")
	_, err = db.Exec("DROP TABLE spilling")
	require.NoError(t, err)

	_, err = db.Exec(fmt.Sprintf("COPY (%s ORDER BY k) TO '%s' (FORMAT PARQUET, ROW_GROUP_SIZE 262144)",
		wideRows, filepath.Join(t.TempDir(), "sorted.parquet")))
	require.ErrorContains(t, err, "Out of Memory")

	// DuckDB frees a failed statement's spill files in the background.
	require.Eventually(t, func() bool { return spilled() < 1_000_000 }, 10*time.Second, 50*time.Millisecond,
		"a failed statement leaves nothing on disk")
}

func Test_DuckDBHandles_GroupsRegisteredHandlesByKindAndLimit(t *testing.T) {
	var dbs []*sql.DB
	for _, limit := range []int64{64 << 20, 64 << 20, 128 << 20} {
		db, err := sql.Open("duckdb", "")
		require.NoError(t, err)
		defer db.Close()
		telemetry.RegisterDuckDB("test_kind", db, limit)
		dbs = append(dbs, db)
	}
	defer func() {
		for _, db := range dbs {
			telemetry.UnregisterDuckDB(db)
		}
	}()

	var kinds []telemetry.DuckDBHandleKind
	for _, kind := range telemetry.DuckDBHandles() {
		if kind.Handle == "test_kind" {
			kinds = append(kinds, kind)
		}
	}
	require.Equal(t, []telemetry.DuckDBHandleKind{
		{Handle: "test_kind", Count: 2, LimitBytes: 64 << 20},
		{Handle: "test_kind", Count: 1, LimitBytes: 128 << 20},
	}, kinds)
}

// duckDBMemory returns obzly_duckdb_memory_bytes for handle, or -1 when the
// series is absent.
func duckDBMemory(t *testing.T, handle string) float64 {
	t.Helper()
	return duckDBGauge(t, "obzly_duckdb_memory_bytes", handle)
}

// duckDBGauge returns the metric's value for handle, or -1 when absent.
func duckDBGauge(t *testing.T, metric, handle string) float64 {
	t.Helper()
	families, err := telemetry.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != metric {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "handle" && label.GetValue() == handle {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	return -1
}
