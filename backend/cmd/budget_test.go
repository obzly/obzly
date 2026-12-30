package main

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	logs_jetstream "obzly/internal/features/logs/jetstream"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	metrics_jetstream "obzly/internal/features/metrics/jetstream"
	metrics_parquetstore "obzly/internal/features/metrics/parquetstore"
	spans_jetstream "obzly/internal/features/spans/jetstream"
	spans_parquetstore "obzly/internal/features/spans/parquetstore"
	"obzly/internal/ingest"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/stretchr/testify/require"
)

// The worker's storage, opened as setUp*Storage and startIngestConsumers do
// on a worker with object storage, fits a 4 GiB and a 6 GiB pod with the
// default caps: one shared writer, compactor and token filter database, four
// search handles at 1/16 of the pod each, and two small ones for the streams a
// worker never searches.
func Test_DuckDBBudget_WorkerStorage_FitsA4GiBAnd6GiBPod(t *testing.T) {
	const gib = int64(1) << 30
	handles := openWorkerStorage(t, workerSearchMemoryLimit(4*gib))

	require.Equal(t, []telemetry.DuckDBHandleKind{
		{Handle: "compactor", Count: 1, LimitBytes: 1_000_000_000},
		{Handle: "querier_ai_content", Count: 1, LimitBytes: 64_000_000},
		{Handle: "querier_ai_logs", Count: 1, LimitBytes: 268_000_000},
		{Handle: "querier_logs", Count: 1, LimitBytes: 268_000_000},
		{Handle: "querier_metrics", Count: 1, LimitBytes: 268_000_000},
		{Handle: "querier_rum", Count: 1, LimitBytes: 64_000_000},
		{Handle: "querier_spans", Count: 1, LimitBytes: 268_000_000},
		{Handle: "token_bloom", Count: 1, LimitBytes: 384_000_000},
		{Handle: "writer", Count: 1, LimitBytes: 384_000_000},
	}, handles, "fourteen writers, six compactors and two filter builders share one database per kind")

	cases := []struct {
		container        int64
		searchLimit      string
		duckDB, total    int64
		containerLimitGB string
	}{
		// 1000 + 384 + 384 + 5 x 268 (four queriers, one sandbox) + 2 x 64 + 192 on demand.
		{4 * gib, "268MB", 3_428_000_000, 4_285_000_000, "4.3 GB"},
		{6 * gib, "402MB", 4_098_000_000, 5_122_500_000, "6.4 GB"},
	}
	for _, tc := range cases {
		limit := workerSearchMemoryLimit(tc.container)
		require.Equal(t, tc.searchLimit, limit)

		budget := duckDBBudget(withSearchLimit(handles, limit), limit, tc.container)

		require.Equal(t, tc.duckDB, budget.DuckDBBytes, budget.Summary())
		require.Equal(t, tc.total, budget.TotalBytes)
		require.False(t, budget.Exceeds(), "%s of DuckDB and Go on a %s pod", segments.FormatBytes(budget.TotalBytes),
			tc.containerLimitGB)
	}
}

func Test_WorkerSearchMemoryLimit_IsASixteenthOfThePodWithinFloorAndCap(t *testing.T) {
	const gib = int64(1) << 30
	require.Equal(t, "256MB", workerSearchMemoryLimit(3*gib), "floor")
	require.Equal(t, "268MB", workerSearchMemoryLimit(4*gib))
	require.Equal(t, "512MB", workerSearchMemoryLimit(16*gib), "cap")
	require.Equal(t, "512MB", workerSearchMemoryLimit(0), "no container limit: the cap")
}

// Caps are ceilings: with the chart's sizes every api and worker pod warned at
// each start while using a tenth of its memory.
func Test_ReportDuckDBBudget_CapsOverTheContainer_WarnsOnlyWithoutAGateThatLeavesGoRoom(t *testing.T) {
	const gb = int64(1_000_000_000)
	over := segments.NewMemoryBudget([]segments.BudgetItem{{Kind: "querier_logs", Count: 4, LimitBytes: gb}}, 2*gb)
	fits := segments.NewMemoryBudget([]segments.BudgetItem{{Kind: "querier_logs", Count: 1, LimitBytes: gb}}, 2*gb)
	cases := []struct {
		name     string
		budget   segments.MemoryBudget
		fraction float64
		level    string
	}{
		{"default gate", over, config.DefaultQueryMemoryFraction, "INFO"},
		{"gate off", over, 0, "WARN"},
		{"gate leaves Go under a quarter", over, 0.9, "WARN"},
		{"caps fit, gate off", fits, 0, "INFO"},
	}
	for _, tc := range cases {
		var out bytes.Buffer
		reportDuckDBBudget(slog.New(slog.NewTextHandler(&out, nil)), tc.budget, tc.fraction)

		require.Contains(t, out.String(), "level="+tc.level, tc.name)
		require.Contains(t, out.String(), "querier_logs", tc.name)
	}
}

func Test_SearchThreads_LeaveACPUForIngestFromThreeOn(t *testing.T) {
	previous := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	for _, tc := range []struct {
		cpus int
		mode config.ServiceMode
		want int
	}{
		{1, config.ServiceModeAPI, 1}, {2, config.ServiceModeAPI, 2}, {3, config.ServiceModeAPI, 2}, {4, config.ServiceModeAPI, 3},
		{4, config.ServiceModeAll, 3}, {4, config.ServiceModeWorker, workerQuerierThreads},
	} {
		runtime.GOMAXPROCS(tc.cpus)
		require.Equal(t, tc.want, searchThreads(tc.mode), "%s with %d CPUs", tc.mode, tc.cpus)
	}
}

// openWorkerStorage opens the logs-schema, spans and metrics stores and their
// JetStream writers with a worker's search caps, and returns the registered
// DuckDB handles. The stores live for the test process, like a worker's.
func openWorkerStorage(t *testing.T, searchLimit string) []telemetry.DuckDBHandleKind {
	t.Helper()
	dataDir := t.TempDir()
	store, err := segments.NewObjectStore(context.Background(), "file://"+filepath.Join(t.TempDir()))
	require.NoError(t, err)
	cacheDir := filepath.Join(dataDir, "cache")

	logsOpts := []logs_parquetstore.Option{
		logs_parquetstore.WithObjectStore(store, cacheDir),
		logs_parquetstore.WithQuerierMemoryLimit(searchLimit),
		logs_parquetstore.WithQuerierThreads(workerQuerierThreads),
	}
	logsStore, err := logs_parquetstore.New(dataDir, logsOpts...)
	require.NoError(t, err)
	aiStore, err := logs_parquetstore.New(dataDir,
		append(logsOpts, logs_parquetstore.WithStream(logs_core.StreamAILogs))...)
	require.NoError(t, err)
	contentStore, err := logs_parquetstore.New(dataDir,
		append(logsOpts, rareSearchOptions(logs_core.StreamAIContent, config.ServiceModeWorker)...)...)
	require.NoError(t, err)
	rumStore, err := logs_parquetstore.New(dataDir,
		append(logsOpts, rareSearchOptions(logs_core.StreamRUM, config.ServiceModeWorker)...)...)
	require.NoError(t, err)
	spansStore, err := spans_parquetstore.New(dataDir,
		spans_parquetstore.WithObjectStore(store, cacheDir),
		spans_parquetstore.WithQuerierMemoryLimit(searchLimit),
		spans_parquetstore.WithQuerierThreads(workerQuerierThreads))
	require.NoError(t, err)
	metricsStore, err := metrics_parquetstore.New(dataDir,
		metrics_parquetstore.WithObjectStore(store, cacheDir),
		metrics_parquetstore.WithQuerierMemoryLimit(searchLimit),
		metrics_parquetstore.WithQuerierThreads(workerQuerierThreads))
	require.NoError(t, err)

	_, err = logsStore.NewDurableWriter()
	require.NoError(t, err)
	_, err = aiStore.NewDurableWriter()
	require.NoError(t, err)
	_, err = contentStore.NewDurableWriter()
	require.NoError(t, err)
	_, err = rumStore.NewDurableWriter()
	require.NoError(t, err)
	_, err = spansStore.NewDurableWriter()
	require.NoError(t, err)
	_, err = metricsStore.NewDurableWriter()
	require.NoError(t, err)

	// The tails alert rules read share the writer's database and have no merger.
	limits := ingest.WithWorkerLimits(workerTailMinBytes, make(chan struct{}, 1))
	_, err = logs_jetstream.NewTail(filepath.Join(dataDir, "tail", "logs"), slog.Default(), limits)
	require.NoError(t, err)
	_, err = spans_jetstream.NewTail(filepath.Join(dataDir, "tail", "spans"), slog.Default(), limits)
	require.NoError(t, err)
	_, err = metrics_jetstream.NewTail(filepath.Join(dataDir, "tail", "metrics"), slog.Default(), limits)
	require.NoError(t, err)

	return telemetry.DuckDBHandles()
}

// withSearchLimit is handles with every querier that gets a share of the pod
// capped at limit instead.
func withSearchLimit(handles []telemetry.DuckDBHandleKind, limit string) []telemetry.DuckDBHandleKind {
	result := make([]telemetry.DuckDBHandleKind, len(handles))
	for i, kind := range handles {
		if strings.HasPrefix(kind.Handle, "querier_") &&
			kind.LimitBytes != segments.MemoryLimitBytes(workerRareSearchMemoryLimit) {
			kind.LimitBytes = segments.MemoryLimitBytes(limit)
		}
		result[i] = kind
	}
	return result
}

// Go collects harder while DuckDB uses memory, never below a quarter of the
// container where collection would spin.
func Test_GoMemoryLimit_LeavesDuckDBItsShare(t *testing.T) {
	const gib = int64(1 << 30)

	if got := goMemoryLimit(4*gib, 0); got != 4*gib*9/10 {
		t.Errorf("idle: got %d", got)
	}
	if got := goMemoryLimit(4*gib, 2*gib); got != 4*gib*9/10-2*gib {
		t.Errorf("DuckDB busy: got %d", got)
	}
	if got := goMemoryLimit(4*gib, 4*gib); got != gib {
		t.Errorf("DuckDB full: got %d, want the quarter floor", got)
	}
}
