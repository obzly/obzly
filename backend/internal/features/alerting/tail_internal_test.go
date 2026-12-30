package alerting

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/broker"
	logs_core "obzly/internal/features/logs/core"
	logs_jetstream "obzly/internal/features/logs/jetstream"
	logs_parquetstore "obzly/internal/features/logs/parquetstore"
	metrics_core "obzly/internal/features/metrics/core"
	metrics_jetstream "obzly/internal/features/metrics/jetstream"
	metrics_parquetstore "obzly/internal/features/metrics/parquetstore"
	spans_core "obzly/internal/features/spans/core"
	spans_jetstream "obzly/internal/features/spans/jetstream"
	spans_parquetstore "obzly/internal/features/spans/parquetstore"
	"obzly/internal/ingest"
	"obzly/internal/ingest/ingesttest"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const pendingMetric = "contoso_queue_depth"

// countedTail counts the queries that read a tail.
type countedTail struct {
	segments.TailSource
	reads atomic.Int64
	// before, if set, runs before each read.
	before func()
}

func (c *countedTail) TailFiles(ctx context.Context, projectID uuid.UUID, stream string, newestReadable time.Time,
	covered []uint64,
) ([]segments.TailFile, bool) {
	c.reads.Add(1)
	if c.before != nil {
		c.before()
	}
	return c.TailSource.TailFiles(ctx, projectID, stream, newestReadable, covered)
}

// worker is a replica set up as SERVICE_MODE=worker sets up its storage and
// alert rules, beside brokers holding rows it hasn't written.
type worker struct {
	*fixture
	client *broker.Client
	tails  map[string]*countedTail
	// gate is what a refresh takes for as long as it runs.
	gate chan struct{}
	// startSinks makes it write the pending rows to segments.
	startSinks func()
}

// Every kind of rule on ingested rows counts those still in the brokers, once,
// also when a worker writes them between two evaluations; and it fires when
// they really stop.
func Test_Worker_RowsStillInTheBrokers_EveryRuleSeesThemOnce(t *testing.T) {
	w := newWorker(t)
	w.storeLogs(t, time.Now().UTC().Add(-2*time.Hour), "other") // a pattern rule needs some history
	w.publishRows(t, 100)
	rules := map[string]*AlertRule{}
	add := func(name, source string, query RuleQuery, comparison string, threshold float64) {
		rule := w.rule(t, "", 0, 0)
		rule.Source, rule.Query, rule.Comparison, rule.Threshold = source, query, comparison, threshold
		require.NoError(t, w.repo.saveRule(rule))
		rules[name] = rule
	}
	errorLogs := condition("level", "error")
	add("logs", SourceLogs, RuleQuery{Logs: errorLogs}, ">", 50)
	add("logs grouped", SourceLogs, RuleQuery{Logs: errorLogs, GroupBy: "service_name"}, ">", 50)
	add("logs sql", SourceLogsSQL, RuleQuery{SQL: "SELECT count(*) AS value FROM logs"}, ">", 50)
	add("log patterns", SourceLogPatterns, RuleQuery{MinCount: 50, BaselineSeconds: 3600}, ">", 0)
	add("traces", SourceTraces, RuleQuery{Metric: "count"}, ">", 50)
	add("metrics", SourceMetrics, RuleQuery{PromQL: "last_over_time(" + pendingMetric + "[5m])"}, ">", 50)
	quiet := map[string]bool{"no logs": true, "no logs sql": true, "no spans": true, "no metrics": true}
	add("no logs", SourceLogs, RuleQuery{Logs: errorLogs}, "<", 1)
	add("no logs sql", SourceLogsSQL, RuleQuery{SQL: "SELECT count(*) AS value FROM logs"}, "<", 1)
	add("no spans", SourceTraces, RuleQuery{Metric: "count"}, "<", 1)
	add("no metrics", SourceMetrics, RuleQuery{PromQL: "absent(" + pendingMetric + ")"}, ">", 0)
	all := make([]*AlertRule, 0, len(rules))
	for _, rule := range rules {
		all = append(all, rule)
	}
	memory := newShardMemory()

	check := func(when string) {
		require.NoError(t, w.passErr(t, memory, all...))
		for name, rule := range rules {
			require.Empty(t, w.reload(t, rule).LastError, "%s, %s", name, when)
			state, value := w.stateOf(t, rule)
			if quiet[name] {
				require.Empty(t, state, "%s, %s", name, when)
				continue
			}
			require.Equal(t, StateFiring, state, "%s, %s", name, when)
			if name != "log patterns" { // its value is a ratio
				require.EqualValues(t, 100, value, "%s, %s", name, when)
			}
		}
	}
	check("all pending")
	for signal, tail := range w.tails {
		require.Positive(t, tail.reads.Load(), signal)
	}

	w.startSinks()
	w.untilWritten(t, func() { check("being written") })
	time.Sleep(arrivalMargin) // later than what the rules were judged at
	check("written")

	w.evaluator.now = func() time.Time { return time.Now().UTC().Add(20 * time.Minute) }
	require.NoError(t, w.passErr(t, memory, all...))
	for name, rule := range rules {
		state, _ := w.stateOf(t, rule)
		if quiet[name] {
			require.Equal(t, StateFiring, state, "%s: nothing arrived for 20 minutes", name)
		} else {
			require.Equal(t, StateResolved, state, name)
		}
	}
}

// refreshedRows runs after each refresh a pass does.
type refreshedRows struct {
	PendingRows
	after func()
}

func (r refreshedRows) Refresh(ctx context.Context, projectID uuid.UUID) (complete, overBudget bool) {
	complete, overBudget = r.PendingRows.Refresh(ctx, projectID)
	r.after()
	return complete, overBudget
}

// Rows written to a segment after a rule's query listed the segments, and gone
// from the brokers before it reads the tail, are in neither.
func Test_Worker_RowsWrittenBetweenListingAndTail_RuleSeesThem(t *testing.T) {
	w := newWorker(t)
	w.publishRows(t, 100)
	rule := w.logsRule(t, nil, 50)
	rule.Comparison = "<"
	require.NoError(t, w.repo.saveRule(rule))
	w.evaluator.pending[broker.SignalLogs] = refreshedRows{w.evaluator.pending[broker.SignalLogs], func() {
		// Another segment, newer than the tail, so the query refreshes it again.
		w.storeLogs(t, time.Now().UTC().Add(-time.Minute), "other")
	}}
	var once sync.Once
	tail := w.tails[broker.SignalLogs]
	tail.before = func() { once.Do(func() { w.startSinks(); w.untilWritten(t, func() {}) }) }

	stored := w.pass(t, newShardMemory(), rule)

	require.Empty(t, stored.LastError)
	state, value := w.stateOf(t, rule)
	require.Empty(t, state, "value %v", value)
	require.EqualValues(t, 2, tail.reads.Load(), "tried again")
}

// Files written only to be read by rules are no stored segments.
func Test_Worker_PendingRowsRead_AreNotCountedAsFlushes(t *testing.T) {
	w := newWorker(t)
	w.publishRows(t, 3)
	flushes := telemetry.Sum(telemetry.SegmentFlushes, nil)
	rows := telemetry.Sum(telemetry.WriterAppendedRows, nil)

	for signal, tail := range w.evaluator.pending {
		complete, _ := tail.Refresh(context.Background(), w.projectID)
		require.True(t, complete, signal)
	}

	require.Equal(t, flushes, telemetry.Sum(telemetry.SegmentFlushes, nil))
	require.Equal(t, rows, telemetry.Sum(telemetry.WriterAppendedRows, nil))
}

// The worker's other jobs share the repositories, and wait for the segments.
func Test_Worker_JobsBesideTheRules_DontReadTheTail(t *testing.T) {
	w := newWorker(t)
	w.publishRows(t, 3)
	ctx := context.Background()
	from, to := time.Now().UTC().Add(-time.Hour), time.Now().UTC()

	counts, err := logs_core.GetLogCoreRepository().ExecuteAggregation(ctx, w.projectID, &logs_core.AggregationRequestDTO{
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, GroupField: "level",
	})
	require.NoError(t, err)
	require.Empty(t, counts.Buckets)
	_, err = logs_core.GetLogCoreRepository().ExecuteSQLQueryContext(ctx, w.projectID, &logs_core.ExecuteSQLQueryRequestDTO{
		SQL: "SELECT count(*) AS value FROM logs", TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to},
	})
	require.NoError(t, err)
	_, err = spans_core.GetSpanCoreRepository().ExecuteAggregation(ctx, w.projectID, &spans_core.AggregationRequestDTO{
		TimeRange: &spans_core.TimeRangeDTO{From: &from, To: &to}, Metric: spans_core.AggregationMetricCount,
	})
	require.NoError(t, err)
	_, err = promQLSamples(ctx, w.projectID, pendingMetric, to)
	require.NoError(t, err)

	for signal, tail := range w.tails {
		require.Zero(t, tail.reads.Load(), signal)
	}
}

// Without its brokers a worker can't tell silence from rows it can't see.
func Test_Worker_BrokerConnectionLost_AlertsKeepTheirState(t *testing.T) {
	w := newWorker(t)
	w.publishRows(t, 5)
	firing, quiet := w.logsRule(t, nil, 1), w.logsRule(t, nil, 1)
	quiet.Comparison = "<"
	require.NoError(t, w.repo.saveRule(quiet))
	memory := newShardMemory()
	require.NoError(t, w.passErr(t, memory, firing, quiet))
	evaluated := w.reload(t, firing).LastEvalAt

	w.client.Conn.Close()
	require.ErrorIs(t, w.passErr(t, memory, firing, quiet), errBrokersSilent)
	broker.SetDefault(nil)
	require.ErrorIs(t, w.passErr(t, memory, firing, quiet), errBrokersSilent)

	state, _ := w.stateOf(t, firing)
	require.Equal(t, StateFiring, state)
	state, _ = w.stateOf(t, quiet)
	require.Empty(t, state)
	stored := w.reload(t, firing)
	require.Equal(t, evaluated, stored.LastEvalAt)
	require.NotEmpty(t, stored.LastError)
}

// A refresh that hangs holds its rules up once, however many series a query
// selects; they are judged as of before the rows it was to read.
func Test_Worker_RefreshHangs_RuleIsJudgedWithoutItInTime(t *testing.T) {
	w := newWorker(t)
	w.publishRows(t, 5)
	oldest, pending, err := w.client.OldestPending(context.Background(), broker.SignalMetrics, w.projectID)
	require.NoError(t, err)
	require.True(t, pending)
	rule := w.rule(t, "time() + absent("+pendingMetric+") * 0 + absent(max("+pendingMetric+")) * 0", 0, 0)
	w.gate <- struct{}{}
	defer func() { <-w.gate }()

	started := time.Now()
	w.pass(t, newShardMemory(), rule)

	require.Less(t, time.Since(started), 15*time.Second)
	require.WithinDuration(t, oldest.Add(-arrivalMargin), w.judgedAt(t, rule), 2*time.Millisecond)
}

func newWorker(t *testing.T) *worker {
	t.Helper()
	test_utils.UseIsolatedSegmentWriter(t)
	client := ingesttest.StartBroker(t, 64<<20)
	dir, log := t.TempDir(), ingesttest.Logger()
	gate := make(chan struct{}, 1)
	limits := ingest.WithWorkerLimits(64<<20, gate)
	logsTail, err := logs_jetstream.NewTail(filepath.Join(dir, "tail", "logs"), log, limits)
	require.NoError(t, err)
	spansTail, err := spans_jetstream.NewTail(filepath.Join(dir, "tail", "spans"), log, limits)
	require.NoError(t, err)
	metricsTail, err := metrics_jetstream.NewTail(filepath.Join(dir, "tail", "metrics"), log, limits)
	require.NoError(t, err)
	w := &worker{fixture: newFixture(t, "https://example.com/hook", newSender()), client: client, gate: gate,
		tails: map[string]*countedTail{
			broker.SignalLogs: {TailSource: logsTail}, broker.SignalSpans: {TailSource: spansTail},
			broker.SignalMetrics: {TailSource: metricsTail},
		}}
	w.evaluator.now = func() time.Time { return time.Now().UTC() }
	// No shift: a test can't make a batch a minute old.
	w.evaluator.UsePendingRows(map[string]PendingRows{
		broker.SignalLogs: logsTail, broker.SignalSpans: spansTail, broker.SignalMetrics: metricsTail,
	}, 0)

	onRequest := func(signal string) segments.TailSource { return segments.OnRequest(w.tails[signal]) }
	logsStore, err := logs_parquetstore.New(dir, logs_parquetstore.WithTail(onRequest(broker.SignalLogs)))
	require.NoError(t, err)
	spansStore, err := spans_parquetstore.New(dir, spans_parquetstore.WithTail(onRequest(broker.SignalSpans)))
	require.NoError(t, err)
	metricsStore, err := metrics_parquetstore.New(dir, metrics_parquetstore.WithTail(onRequest(broker.SignalMetrics)))
	require.NoError(t, err)
	previousLogs, previousSpans := logs_core.GetLogCoreRepository(), spans_core.GetSpanCoreRepository()
	previousMetrics := metrics_core.GetMetricCoreRepository()
	logs_core.SetRepository(logsStore)
	spans_core.SetRepository(spansStore)
	metrics_core.SetRepository(metricsStore)
	t.Cleanup(func() {
		logs_core.SetRepository(previousLogs)
		spans_core.SetRepository(previousSpans)
		metrics_core.SetRepository(previousMetrics)
	})
	// Refreshes no query waits for any more write files too: they end, and no
	// other starts, before dir is removed.
	t.Cleanup(func() { gate <- struct{}{} })

	w.startSinks = func() {
		logsWriter, err := logsStore.NewDurableWriter()
		require.NoError(t, err)
		ingesttest.StartConsumer(t, client, broker.SignalLogs, logs_jetstream.NewSink(
			map[string]logs_jetstream.Writer{logs_core.StreamLogs: logsWriter}, 64<<20, ingesttest.MaxAge, log))
		spansWriter, err := spansStore.NewDurableWriter()
		require.NoError(t, err)
		ingesttest.StartConsumer(t, client, broker.SignalSpans,
			spans_jetstream.NewSink(spansWriter, 64<<20, ingesttest.MaxAge, log))
		metricsWriter, err := metricsStore.NewDurableWriter()
		require.NoError(t, err)
		ingesttest.StartConsumer(t, client, broker.SignalMetrics,
			metrics_jetstream.NewSink(metricsWriter, metricsWriter.Series(), 64<<20, ingesttest.MaxAge, log))
	}
	return w
}

// publishRows sends n error logs, n spans, and a metric at n, from a moment ago.
func (w *worker) publishRows(t *testing.T, n int) {
	t.Helper()
	at := time.Now().UTC().Add(-30 * time.Second)
	var logs []*logs_core.LogItem
	var spans []*spans_core.Span
	for range n {
		logs = append(logs, &logs_core.LogItem{ID: uuid.New(), ProjectID: w.projectID, Timestamp: at,
			Level: logs_core.LogLevelError, Message: "Contoso checkout failed",
			Fields: map[string]any{"service_name": "web"}})
		spans = append(spans, &spans_core.Span{ID: uuid.New(), ProjectID: w.projectID,
			TraceID: "0102030405060708090a0b0c0d0e0f10", SpanID: uuid.NewString()[:16], Name: "checkout",
			ServiceName: "web", StartTime: at, EndTime: at.Add(time.Millisecond)})
	}
	require.NoError(t, ingest.Publish(w.client, broker.SignalLogs, w.projectID, logs))
	require.NoError(t, ingest.Publish(w.client, broker.SignalSpans, w.projectID, spans))
	require.NoError(t, ingest.Publish(w.client, broker.SignalMetrics, w.projectID, []*metrics_core.MetricSample{{
		ID: uuid.New(), ProjectID: w.projectID, MetricName: pendingMetric, Value: float64(n), Timestamp: at,
		Type: metrics_core.MetricTypeGauge,
	}}))
}

// untilWritten runs meanwhile until the sinks have written every pending row.
func (w *worker) untilWritten(t *testing.T, meanwhile func()) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); w.pendingBatches(t) > 0; {
		require.True(t, time.Now().Before(deadline), "the worker writes the rows")
		meanwhile()
		time.Sleep(5 * time.Millisecond)
	}
}

func (w *worker) pendingBatches(t *testing.T) (total uint64) {
	t.Helper()
	for signal := range w.tails {
		total += ingesttest.StreamMessages(t, w.client, signal)
	}
	return total
}
