package segments

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A segment with more trace ids than the cap gets no filter (and no file),
// on the exact and on the approximate (out of memory) path alike.
func Test_BuildTraceBloom_OverTheCap_BuildsNone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.parquet")
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.Exec(fmt.Sprintf(`COPY (SELECT md5(i::VARCHAR) AS trace_id FROM range(5000) t(i))
		TO '%s' (FORMAT PARQUET)`, path))
	require.NoError(t, err)
	previous := maxTraceBloomIDs
	maxTraceBloomIDs = 1000
	t.Cleanup(func() { maxTraceBloomIDs = previous })

	built, err := BuildTraceBloom(context.Background(), db, "spans", path)
	require.ErrorIs(t, err, ErrTooManyTraceIDs)
	require.False(t, built)
	require.NoFileExists(t, TraceBloomPath(path))

	_, err = approxTokenBloom(context.Background(), db, fmt.Sprintf(traceIDsSQL, "trace_id"), path, maxTraceBloomIDs)
	require.ErrorIs(t, err, ErrTooManyTraceIDs)

	maxTraceBloomIDs = 5000
	built, err = BuildTraceBloom(context.Background(), db, "spans", path)
	require.NoError(t, err)
	require.True(t, built)
}

// Deleting a segment deletes the filters uploaded beside it, and only those.
func Test_ObjectKeyOf_ListsTheSegmentAndItsFilters(t *testing.T) {
	record := &SegmentRecord{ObjectKey: "spans/p/2026/12/21/1/s.parquet"}
	require.Equal(t, []string{record.ObjectKey}, objectKeyOf(record))

	record.Stats = &SegmentStats{TraceBloom: new(false)}
	require.Equal(t, []string{record.ObjectKey}, objectKeyOf(record))

	record.Stats = &SegmentStats{TokenBloom: true, TraceBloom: new(true)}
	require.Equal(t, []string{record.ObjectKey, record.ObjectKey + BloomSuffix, record.ObjectKey + TraceBloomSuffix},
		objectKeyOf(record))
}
