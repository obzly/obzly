package logs_querier

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_RequiredTraceIDs_AreTheTraceIDsEveryMatchHasOneOf(t *testing.T) {
	traceIs := func(operator logs_core.ConditionOperator, value any) logs_core.QueryNode {
		return logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
			Field: "trace_id", Operator: operator, Value: value,
		}}
	}
	levelIs := logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
		Field: "level", Operator: logs_core.ConditionOperatorEquals, Value: "error",
	}}
	logic := func(operator logs_core.LogicalOperator, children ...logs_core.QueryNode) *logs_core.QueryNode {
		return &logs_core.QueryNode{Type: logs_core.QueryNodeTypeLogical,
			Logic: &logs_core.LogicalNode{Operator: operator, Children: children}}
	}
	equals := traceIs(logs_core.ConditionOperatorEquals, "aaaa")
	in := traceIs(logs_core.ConditionOperatorIn, []any{"aaaa", "bbbb"})

	require.Equal(t, []string{"aaaa"}, requiredTraceIDs(&equals))
	require.Equal(t, []string{"aaaa", "bbbb"}, requiredTraceIDs(&in))
	require.Equal(t, []string{"aaaa"}, requiredTraceIDs(logic(logs_core.LogicalOperatorAnd, levelIs, in, equals)),
		"ANDed conditions intersect")
	require.Nil(t, requiredTraceIDs(logic(logs_core.LogicalOperatorOr, levelIs, equals)), "an OR branch can't prune")
	require.Nil(t, requiredTraceIDs(&levelIs))
	notEquals := traceIs(logs_core.ConditionOperatorNotEquals, "aaaa")
	require.Nil(t, requiredTraceIDs(&notEquals))
	empty := traceIs(logs_core.ConditionOperatorEquals, "")
	require.Nil(t, requiredTraceIDs(&empty), "the filters don't hold the empty trace id")
	disjoint := logic(logs_core.LogicalOperatorAnd, equals, traceIs(logs_core.ConditionOperatorEquals, "bbbb"))
	require.Nil(t, requiredTraceIDs(disjoint))
	require.Nil(t, requiredTraceIDs(nil))
}

// A search for a trace's logs (trace_id = / IN) reads only segments whose
// trace filter may hold it, and segments without one: the other segment's
// file isn't Parquet once its filter is built, so reading it would fail.
func Test_TraceIDSearch_SkipsSegmentsWhoseFilterLacksTheTrace(t *testing.T) {
	dir := t.TempDir()
	projectID := uuid.New()
	now := time.Now().UTC().Truncate(time.Second)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	segment := func(name string, filtered bool, traceIDs ...string) *segments.SegmentRecord {
		path := filepath.Join(dir, name)
		values := ""
		for i, traceID := range traceIDs {
			if i > 0 {
				values += ", "
			}
			values += fmt.Sprintf("('%s-%d', '%s')", name, i, traceID)
		}
		_, err := db.Exec(fmt.Sprintf(`COPY (
			SELECT id, '%s' AS project_id, TIMESTAMP '%s' AS timestamp, 'info' AS level, 'handled ' || id AS message,
			       '' AS client_ip, trace_id, '' AS span_id, '{}' AS fields
			FROM (VALUES %s) v(id, trace_id)) TO '%s' (FORMAT PARQUET)`,
			projectID, now.Format("2006-01-02 15:04:05"), values, path))
		require.NoError(t, err)
		record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path,
			RowCount: int64(len(traceIDs)), MinTime: now, MaxTime: now, SchemaVersion: segments.CurrentSchemaVersion}
		if filtered {
			built, err := segments.BuildTraceBloom(context.Background(), db, "logs", path)
			require.NoError(t, err)
			require.True(t, built)
			segments.SetTraceBloom(record, new(true))
		}
		require.NoError(t, storage.GetDb().Create(record).Error)
		return record
	}
	segment("with-trace.parquet", true, "4bf92f3577b34da6a3ce929d0e0e4736", "4bf92f3577b34da6a3ce929d0e0e4736", "")
	other := segment("other-trace.parquet", true, "00f067aa0ba902b7aaaaaaaaaaaaaaaa", "")
	segment("no-filter.parquet", false, "4bf92f3577b34da6a3ce929d0e0e4736", "")
	require.NoError(t, os.WriteFile(other.Path, []byte("not parquet"), 0o644))
	q, err := NewLogQuerier(WithQueryDir(filepath.Join(dir, "query")))
	require.NoError(t, err)
	defer func() { _ = q.Close() }()
	from, to := now.Add(-time.Hour), now.Add(time.Hour)
	search := func(node *logs_core.QueryNode) (int, int64) {
		response, err := q.ExecuteQuery(projectID, &logs_core.LogQueryRequestDTO{
			TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &to}, Query: node,
		})
		require.NoError(t, err)
		return len(response.Logs), response.Total
	}

	logs, total := search(&logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{Field: "trace_id", Operator: logs_core.ConditionOperatorEquals,
			Value: "4bf92f3577b34da6a3ce929d0e0e4736"}})
	require.Equal(t, 3, logs, "two in the filtered segment, one in the unfiltered one")
	require.EqualValues(t, 3, total)

	logs, _ = search(&logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition,
		Condition: &logs_core.ConditionNode{Field: "trace_id", Operator: logs_core.ConditionOperatorIn,
			Value: []any{"4bf92f3577b34da6a3ce929d0e0e4736", "ffffffffffffffffffffffffffffffff"}}})
	require.Equal(t, 3, logs)
}
