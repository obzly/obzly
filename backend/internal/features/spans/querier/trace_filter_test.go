package spans_querier_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	spans_core "obzly/internal/features/spans/core"
	spans_querier "obzly/internal/features/spans/querier"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// A trace lookup reads only the segments whose trace filter may hold the
// trace, and every segment without a filter: the others' files are corrupt
// here, so reading one would fail the lookup.
func Test_GetTrace_WithTraceFilters_ReadsOnlySegmentsThatMayHoldTheTrace(t *testing.T) {
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Millisecond)
	var batches [][]*spans_core.Span
	for i := range 12 {
		batches = append(batches, oneTrace(fmt.Sprintf("trace-%02d", i), base.Add(time.Duration(i)*time.Minute)))
	}
	projectID, querier := seedSegments(t, batches...)
	records := spansSegments(t, projectID)
	require.Len(t, records, 12)
	for _, record := range records[:11] {
		addTraceFilter(t, record, true)
	}
	for i, record := range records[:11] {
		if i != 3 && i != 5 {
			require.NoError(t, os.WriteFile(record.Path, []byte("not parquet"), 0o644))
		}
	}
	window := timeRange(base.Add(-time.Minute), base.Add(time.Hour))
	reads, skips := segmentReads(), traceFilterSkips()

	response, err := querier.GetTrace(context.Background(), projectID, "trace-03", window)

	require.NoError(t, err)
	require.Len(t, response.Spans, 3)
	require.Equal(t, "trace-03", response.Spans[0].TraceID)
	require.Positive(t, traceFilterSkips()-skips)
	require.LessOrEqual(t, segmentReads()-reads, 2.0, "trace-03's segment and the one without a filter")

	byTrace, err := querier.GetTraces(context.Background(), projectID, []string{"trace-03", "trace-05", "trace-11"},
		window, 0)

	require.NoError(t, err)
	require.Len(t, byTrace["trace-03"], 3)
	require.Len(t, byTrace["trace-05"], 3)
	require.Len(t, byTrace["trace-11"], 3, "found in the segment without a filter")
}

// Measures one trace lookup over 40 segments of 1,000 spans each, before
// (no filters) and after (a filter on every segment): segments opened and
// bytes read, by the executor's own counters.
func Test_GetTrace_WithTraceFilters_OpensOneSegmentInsteadOfAll(t *testing.T) {
	projectID, querier, records := seedManyTraces(t)
	lookup := func() (float64, float64) {
		reads, bytes := segmentReads(), scannedBytes()
		byTrace, err := querier.GetTraces(context.Background(), projectID, []string{lookedUpTrace}, manyTracesWindow, 0)
		require.NoError(t, err)
		require.Len(t, byTrace[lookedUpTrace], manySpansPerTrace)
		return segmentReads() - reads, scannedBytes() - bytes
	}

	readsBefore, bytesBefore := lookup()
	for _, record := range records {
		addTraceFilter(t, record, true)
	}
	readsAfter, bytesAfter := lookup()

	t.Logf("trace lookup over %d segments: before %v segments, %v bytes; after %v segments, %v bytes",
		len(records), readsBefore, bytesBefore, readsAfter, bytesAfter)
	require.Equal(t, float64(len(records)), readsBefore)
	require.Equal(t, 1.0, readsAfter)
	require.Less(t, bytesAfter, bytesBefore/float64(len(records))*2)
}

const (
	manySegments         = 40
	manyTracesPerSegment = 50
	manySpansPerTrace    = 20
)

var (
	manyTracesBase   = time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Millisecond)
	manyTracesWindow = timeRange(manyTracesBase.Add(-time.Minute), manyTracesBase.Add(time.Hour))
	// lookedUpTrace is in the oldest segment.
	lookedUpTrace = fmt.Sprintf("%016x%016x", 0, 7)
)

// seedManyTraces stores manySegments segments of manyTracesPerSegment
// traces of manySpansPerTrace spans each.
func seedManyTraces(t *testing.T) (uuid.UUID, *spans_querier.SpanQuerier, []*segments.SegmentRecord) {
	t.Helper()
	var batches [][]*spans_core.Span
	for s := range manySegments {
		var batch []*spans_core.Span
		for tr := range manyTracesPerSegment {
			traceID := fmt.Sprintf("%016x%016x", s, tr)
			start := manyTracesBase.Add(time.Duration(s)*time.Minute + time.Duration(tr)*time.Millisecond)
			for sp := range manySpansPerTrace {
				parent := ""
				if sp > 0 {
					parent = "span-00"
				}
				batch = append(batch, &spans_core.Span{
					TraceID: traceID, SpanID: fmt.Sprintf("span-%02d", sp), ParentSpanID: parent,
					Name: "GET /checkout", ServiceName: "gateway", Kind: spans_core.SpanKindServer,
					StartTime: start.Add(time.Duration(sp) * time.Microsecond), EndTime: start.Add(time.Millisecond),
					StatusCode: spans_core.StatusCodeOK,
					Attributes: map[string]any{"http.url": "https://shop.example.com/checkout?item=" + traceID},
				})
			}
		}
		batches = append(batches, batch)
	}
	projectID, querier := seedSegments(t, batches...)
	records := spansSegments(t, projectID)
	require.Len(t, records, manySegments)
	return projectID, querier, records
}

func spansSegments(t *testing.T, projectID uuid.UUID) []*segments.SegmentRecord {
	t.Helper()
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "spans")
	require.NoError(t, err)
	return records
}

// addTraceFilter builds record's trace filter beside its file and, if
// recorded, records it, as the uploader does for a compacted segment.
func addTraceFilter(t *testing.T, record *segments.SegmentRecord, recorded bool) {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	built, err := segments.BuildTraceBloom(context.Background(), db, "spans", record.Path)
	require.NoError(t, err)
	require.True(t, built)
	if recorded {
		(&segments.SegmentRepository{}).SaveTraceBloom(record, new(true))
		require.True(t, record.Stats.HasTraceBloom())
	}
}

func segmentReads() float64 {
	return testutil.ToFloat64(telemetry.QuerySegmentReads.WithLabelValues("spans", telemetry.SourceLocal))
}

func scannedBytes() float64 {
	return testutil.ToFloat64(telemetry.QueryScannedBytes.WithLabelValues("spans"))
}

func traceFilterSkips() float64 {
	return testutil.ToFloat64(telemetry.TraceFilterSkips.WithLabelValues("spans"))
}
