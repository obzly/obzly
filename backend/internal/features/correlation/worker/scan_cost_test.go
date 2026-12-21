package correlation_worker_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	correlation_worker "obzly/internal/features/correlation/worker"
	logs_core "obzly/internal/features/logs/core"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// countingLogs counts the log reads a run makes.
type countingLogs struct {
	logs_core.LogRepository
	mu    sync.Mutex
	calls map[string]int
}

func (r *countingLogs) ExecuteQueryForProject(projectID uuid.UUID, request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	r.count("ExecuteQueryForProject")
	return r.LogRepository.ExecuteQueryForProject(projectID, request)
}

func (r *countingLogs) ExecuteQueryForProjectContext(ctx context.Context, projectID uuid.UUID,
	request *logs_core.LogQueryRequestDTO,
) (*logs_core.LogQueryResponseDTO, error) {
	r.count("ExecuteQueryForProjectContext")
	return r.LogRepository.ExecuteQueryForProjectContext(ctx, projectID, request)
}

func (r *countingLogs) ExecuteAggregation(ctx context.Context, projectID uuid.UUID,
	request *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	r.count("ExecuteAggregation")
	return r.LogRepository.ExecuteAggregation(ctx, projectID, request)
}

func (r *countingLogs) count(method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[method]++
}

// countingSpans counts the span reads a run makes; with slow set, its
// error-span scan lasts until the run's budget ends.
type countingSpans struct {
	spans_core.SpanRepository
	mu    sync.Mutex
	calls map[string]int
	slow  bool
}

func (r *countingSpans) ErrorSpans(ctx context.Context, projectID uuid.UUID, timeRange *spans_core.TimeRangeDTO,
	limit int,
) ([]spans_core.SpanDTO, error) {
	r.count("ErrorSpans")
	if r.slow {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.SpanRepository.ErrorSpans(ctx, projectID, timeRange, limit)
}

func (r *countingSpans) ListTraces(ctx context.Context, projectID uuid.UUID,
	request *spans_core.ListTracesRequestDTO,
) (*spans_core.ListTracesResponseDTO, error) {
	r.count("ListTraces")
	return r.SpanRepository.ListTraces(ctx, projectID, request)
}

func (r *countingSpans) GetTrace(ctx context.Context, projectID uuid.UUID, traceID string,
	timeRange *spans_core.TimeRangeDTO,
) (*spans_core.GetTraceResponseDTO, error) {
	r.count("GetTrace")
	return r.SpanRepository.GetTrace(ctx, projectID, traceID, timeRange)
}

func (r *countingSpans) ListServices(ctx context.Context, projectID uuid.UUID, timeRange *spans_core.TimeRangeDTO,
	scanBudget int64,
) (*spans_core.ListServicesResponseDTO, error) {
	r.count("ListServices")
	return r.SpanRepository.ListServices(ctx, projectID, timeRange, scanBudget)
}

func (r *countingSpans) ServiceCallEdges(ctx context.Context, projectID uuid.UUID,
	timeRange *spans_core.TimeRangeDTO, scanBudget int64,
) ([]spans_core.ServiceCallEdge, error) {
	r.count("ServiceCallEdges")
	return r.SpanRepository.ServiceCallEdges(ctx, projectID, timeRange, scanBudget)
}

func (r *countingSpans) count(method string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[method]++
}

// Ten services with error logs and error spans in 20 traces used to cost a
// log query, a trace search and a trace read per trace for every service;
// now the run reads each stream once, plus the service graph.
func Test_CorrelateProject_ManyServicesAndTraces_ReadsEachStreamOnce(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	var logs []*logs_core.LogItem
	var spans []*spans_core.Span
	for i := range 20 {
		service := fmt.Sprintf("svc-%d", i%10)
		traceID := fmt.Sprintf("trace-cost-%d", i)
		at := now.Add(-time.Duration(i+1) * 10 * time.Second)
		logs = append(logs, &logs_core.LogItem{
			ID: uuid.New(), ProjectID: projectID, Timestamp: at, Level: logs_core.LogLevelError,
			Message: "failed", TraceID: traceID, Fields: map[string]any{"service.name": service},
		})
		spans = append(spans, &spans_core.Span{
			ID: uuid.New(), ProjectID: projectID, TraceID: traceID, SpanID: fmt.Sprintf("span-%d", i),
			Name: "handle", ServiceName: fmt.Sprintf("svc-%d", (i+1)%10), Kind: spans_core.SpanKindServer,
			StartTime: at, EndTime: at.Add(time.Millisecond), StatusCode: spans_core.StatusCodeError,
		})
	}
	require.NoError(t, logs_core.GetLogCoreRepository().StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{
		projectID: logs,
	}))
	require.NoError(t, logs_core.GetLogCoreRepository().ForceFlush())
	require.NoError(t, spans_core.GetSpanCoreRepository().StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{
		projectID: spans,
	}))
	require.NoError(t, spans_core.GetSpanCoreRepository().ForceFlush())
	logReads, spanReads := countReads(t)

	runWorker(t, projectID)

	reads := 0
	for _, calls := range []map[string]int{logReads.calls, spanReads.calls} {
		for _, n := range calls {
			reads += n
		}
	}
	require.Equal(t, 1, logReads.calls["ExecuteQueryForProjectContext"])
	require.Equal(t, 1, spanReads.calls["ErrorSpans"])
	require.LessOrEqual(t, reads, 3, "logs, spans and the service graph: %v %v", logReads.calls, spanReads.calls)
	require.Len(t, sessionSignalRefs(t, projectID), 40, "every error log and error span is in a session")
	t.Logf("reads for 10 services and 20 traces: %v %v", logReads.calls, spanReads.calls)
}

// Regression: a run out of budget stored the sessions it had and kept the
// watermark, so the next run stored the same signals again.
func Test_CorrelateProject_WhenARunRunsOutOfTime_StoresNothingAndTheNextRunStoresEachSignalOnce(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	for i := range 3 {
		storeErrorLog(t, projectID, "payments", now.Add(-time.Duration(i+1)*time.Minute), "")
	}
	t.Cleanup(correlation_worker.SetScanLimitsForTest(5000, 1000, 300*time.Millisecond))
	_, spanReads := countReads(t)
	spanReads.slow = true

	runWorker(t, projectID)

	require.Empty(t, sessionSignalRefs(t, projectID), "an incomplete run stores nothing")
	watermark, err := correlation_core.GetIncidentSessionRepository().GetWatermark(projectID)
	require.NoError(t, err)
	require.True(t, watermark.IsZero(), "and keeps the watermark")

	spanReads.slow = false
	runWorker(t, projectID)
	runWorker(t, projectID)

	requireEachOnce(t, sessionSignalRefs(t, projectID), 3)
}

// A run that reads its cap of signals moves the watermark only to the last
// one read; the following runs pick up the rest, each signal exactly once.
func Test_CorrelateProject_WhenAStreamHitsItsCap_TheNextRunsStoreEachSignalOnce(t *testing.T) {
	projectID := createTestProject(t)
	now := time.Now().UTC()
	for i := range 7 {
		storeErrorLog(t, projectID, "orders", now.Add(-time.Duration(30-i)*time.Second), "")
	}
	t.Cleanup(correlation_worker.SetScanLimitsForTest(3, 2, 20*time.Second))

	runWorker(t, projectID)
	// Pages of 2 until 3 are read: 4 read, the 4th one's instant left for the next run.
	require.Len(t, sessionSignalRefs(t, projectID), 3)
	for range 4 {
		runWorker(t, projectID)
	}

	requireEachOnce(t, sessionSignalRefs(t, projectID), 7)
}

func Test_ProjectsToScan_SkipsProjectsWithNothingNewSinceTheirWatermark(t *testing.T) {
	idle, active, fresh := createTestProject(t), createTestProject(t), createTestProject(t)
	now := time.Now().UTC()
	repository := correlation_core.GetIncidentSessionRepository()
	require.NoError(t, repository.SetWatermark(idle, now))
	require.NoError(t, repository.SetWatermark(active, now.Add(-10*time.Minute)))
	storeErrorLog(t, active, "web", now.Add(-time.Minute), "")
	t.Cleanup(func() {
		storage.GetDb().Exec("DELETE FROM correlation_watermarks WHERE project_id IN ?", []uuid.UUID{idle, active})
	})

	projects, err := repository.ProjectsToScan(now.Add(-24*time.Hour), 5*time.Minute)

	require.NoError(t, err)
	require.NotContains(t, projects, idle)
	require.Contains(t, projects, active)
	require.Contains(t, projects, fresh, "a project never scanned is scanned once")
}

func countReads(t *testing.T) (*countingLogs, *countingSpans) {
	t.Helper()
	previousLogs, previousSpans := logs_core.GetLogCoreRepository(), spans_core.GetSpanCoreRepository()
	logReads := &countingLogs{LogRepository: previousLogs, calls: map[string]int{}}
	spanReads := &countingSpans{SpanRepository: previousSpans, calls: map[string]int{}}
	logs_core.SetRepository(logReads)
	spans_core.SetRepository(spanReads)
	t.Cleanup(func() {
		logs_core.SetRepository(previousLogs)
		spans_core.SetRepository(previousSpans)
	})
	return logReads, spanReads
}

// sessionSignalRefs is every signal ref stored in the project's sessions.
func sessionSignalRefs(t *testing.T, projectID uuid.UUID) []string {
	t.Helper()
	var refs []string
	require.NoError(t, storage.GetDb().Raw(`SELECT s.signal_ref::text FROM incident_session_signals s
		JOIN incident_sessions i ON i.id = s.session_id WHERE i.project_id = ?`, projectID).Scan(&refs).Error)
	return refs
}

func requireEachOnce(t *testing.T, refs []string, want int) {
	t.Helper()
	seen := map[string]int{}
	for _, ref := range refs {
		seen[ref]++
	}
	for ref, n := range seen {
		require.Equal(t, 1, n, "signal %s stored %d times", ref, n)
	}
	require.Len(t, seen, want)
}
