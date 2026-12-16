package logs_querier

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query/partcache"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Stats, top Ns and sum/avg/min/max (with or without buckets) read hourly
// partitions and answer exactly what one query over the range does.
func Test_AggregateByPartition_StatsTopNAndMeasures_MatchTheUncachedResult(t *testing.T) {
	dir := t.TempDir()
	projectID := uuid.New()
	to := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour).Add(10 * time.Minute)
	from := to.Add(-6 * time.Hour).Add(17 * time.Minute)
	require.NoError(t, storage.GetDb().Create(writeMeasuredLogSegments(t, dir, projectID, from, to, 3, 400)).Error)
	uncached, err := NewLogQuerier(WithQueryDir(filepath.Join(dir, "plain")))
	require.NoError(t, err)
	defer func() { _ = uncached.Close() }()
	store := &partcache.Memory{}
	cached, err := NewLogQuerier(WithQueryDir(filepath.Join(dir, "cached")),
		WithPartitionCache(partcache.New(store, time.Hour, 5*time.Minute)))
	require.NoError(t, err)
	defer func() { _ = cached.Close() }()

	cases := map[string]logs_core.AggregationRequestDTO{
		"stat":              {},
		"top N":             {GroupField: "ip", Limit: 3},
		"top N, all groups": {GroupField: "ip"},
		"sum":               {Measure: logs_core.AggregationMeasureSum, MeasureField: "size"},
		"avg by group":      {Measure: logs_core.AggregationMeasureAvg, MeasureField: "size", GroupField: "ip"},
		"min":               {Measure: logs_core.AggregationMeasureMin, MeasureField: "size"},
		"max by group": {
			Measure:      logs_core.AggregationMeasureMax,
			MeasureField: "size",
			GroupField:   "ip",
			Limit:        2,
		},
		"avg over time": {
			Measure:      logs_core.AggregationMeasureAvg,
			MeasureField: "size",
			BucketMs:     20 * 60 * 1000,
		},
		"max over time": {
			Measure:      logs_core.AggregationMeasureMax,
			MeasureField: "size",
			BucketMs:     3 * 3600 * 1000,
		},
		"filtered, no match": {
			Query: &logs_core.QueryNode{
				Type: logs_core.QueryNodeTypeCondition,
				Condition: &logs_core.ConditionNode{
					Field:    "ip",
					Operator: logs_core.ConditionOperatorEquals,
					Value:    "none",
				},
			},
		},
	}
	for name, shape := range cases {
		t.Run(name, func(t *testing.T) {
			request := func() *logs_core.AggregationRequestDTO {
				r := shape
				r.TimeRange = &logs_core.TimeRangeDTO{From: &from, To: &to}
				return &r
			}
			want, err := uncached.ExecuteAggregation(context.Background(), projectID, request())
			require.NoError(t, err)
			first, err := cached.ExecuteAggregation(context.Background(), projectID, request())
			require.NoError(t, err)
			second, err := cached.ExecuteAggregation(context.Background(), projectID, request())
			require.NoError(t, err)

			require.NotEmpty(t, want.Buckets)
			requireSameBuckets(t, want, first)
			requireSameBuckets(t, want, second)
		})
	}
	require.NotEmpty(t, store.Values, "finished hours were stored")
}

// A top N reads a planted count from the cache instead of rescanning.
func Test_AggregateWholeByPartition_ReusesFinishedHours(t *testing.T) {
	dir := t.TempDir()
	projectID := uuid.New()
	to := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Hour)
	from := to.Add(-4 * time.Hour)
	require.NoError(t, storage.GetDb().Create(writeMeasuredLogSegments(t, dir, projectID, from, to, 2, 140)).Error)
	store := &partcache.Memory{}
	querier, err := NewLogQuerier(WithQueryDir(dir), WithPartitionCache(partcache.New(store, time.Hour, 5*time.Minute)))
	require.NoError(t, err)
	defer func() { _ = querier.Close() }()
	request := func() *logs_core.AggregationRequestDTO {
		return &logs_core.AggregationRequestDTO{
			TimeRange:  &logs_core.TimeRangeDTO{From: &from, To: &to},
			GroupField: "ip",
		}
	}

	before, err := querier.ExecuteAggregation(context.Background(), projectID, request())
	require.NoError(t, err)
	require.Len(t, store.Values, 4, "the four whole hours")
	for key, raw := range store.Values {
		var stored []partitionCount
		require.NoError(t, json.Unmarshal(raw, &stored))
		stored = append(stored, partitionCount{Bucket: stored[0].Bucket, Group: "198.51.100.99", Count: 5000})
		store.Values[key], _ = json.Marshal(stored)
		break
	}
	after, err := querier.ExecuteAggregation(context.Background(), projectID, request())
	require.NoError(t, err)

	require.Equal(t, "198.51.100.99", after.Buckets[0].GroupKey, "the planted group, read from the cache, leads")
	require.Equal(t, total(before)+5000, total(after))
}

func requireSameBuckets(t *testing.T, want, got *logs_core.AggregationResponseDTO) {
	t.Helper()
	require.Len(t, got.Buckets, len(want.Buckets))
	for i := range want.Buckets {
		w, g := want.Buckets[i], got.Buckets[i]
		require.Equal(t, w.GroupKey, g.GroupKey, "bucket %d", i)
		require.Equal(t, w.Timestamp == nil, g.Timestamp == nil, "bucket %d", i)
		if w.Timestamp != nil {
			require.True(t, w.Timestamp.Equal(*g.Timestamp), "bucket %d", i)
		}
		require.Equal(t, w.Count, g.Count, "bucket %d", i)
		require.Equal(t, w.Value == nil, g.Value == nil, "bucket %d", i)
		if w.Value != nil {
			require.InDelta(t, *w.Value, *g.Value, 1e-6, "bucket %d", i)
		}
	}
}

// writeMeasuredLogSegments is writeLogSegments with an ip (7 values, not
// evenly used) and a numeric size in every row's fields.
func writeMeasuredLogSegments(
	t *testing.T, dir string, projectID uuid.UUID, from, to time.Time, files, rowsPerFile int,
) []*segments.SegmentRecord {
	t.Helper()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	step := to.Sub(from) / time.Duration(files*rowsPerFile)
	var records []*segments.SegmentRecord
	for f := range files {
		path := filepath.Join(dir, fmt.Sprintf("measured-%d.parquet", f))
		_, err := db.Exec(fmt.Sprintf(`COPY (
			SELECT 'id-%d-' || lpad(r::VARCHAR, 6, '0') AS id, '%s' AS project_id,
			       (TIMESTAMP '%s' + to_microseconds(((r * %d + %d) * %d)::BIGINT))::TIMESTAMP_NS AS timestamp,
			       'info' AS level, 'm' || r AS message, '' AS client_ip, '' AS trace_id, '' AS span_id,
			       '{"ip":"192.0.2.' || ((r * r) %% 7) || '","size":' || ((r * 37) %% 1000) || '.5}' AS fields
			FROM range(%d) t(r)) TO '%s' (FORMAT PARQUET)`,
			f, projectID, from.Format("2006-01-02 15:04:05"), files, f, step.Microseconds(), rowsPerFile, path))
		require.NoError(t, err)
		records = append(records, &segments.SegmentRecord{
			ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path, RowCount: int64(rowsPerFile),
			MinTime: from, MaxTime: to, SchemaVersion: segments.CurrentSchemaVersion,
		})
	}
	return records
}
