package segments

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Three cold merges at once ran out of memory in a 2 GiB worker's 429 MB.
func Test_StreamingWeightWithin_ASmallLimit_RunsFewerMergesTogether(t *testing.T) {
	for limitMB, together := range map[int64]int64{200: 1, 214: 1, 429: 1, 644: 2, 859: 2, 1000: 4} {
		weight := streamingWeightWithin(limitMB * 1_000_000)
		require.Equal(t, together, compactorGateSlots/weight, "%d MB", limitMB)
		require.LessOrEqual(t, weight, int64(compactorGateSlots), "%d MB: a merge always gets in", limitMB)
	}
}

func Test_RowsWithin_FollowsTheMergeLimit(t *testing.T) {
	require.Equal(t, int64(2_000_000), rowsWithin(2_000_000, maxCompactorMemory))
	require.Equal(t, int64(428_000), rowsWithin(2_000_000, 214_000_000))
	require.Equal(t, int64(2_000_000), rowsWithin(2_000_000, 4_000_000_000), "never more than was measured")
	require.Equal(t, int64(1), rowsWithin(1, 1))
}

func Test_BuildGroupedRollup_TooManyGroupsForTheMemory_IsBuiltInPartsWithTheSameRows(t *testing.T) {
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	path := filepath.Join(t.TempDir(), "source.parquet")
	projectID := uuid.New()
	_, err = compactor.db.Exec(fmt.Sprintf(`COPY (SELECT '%s' AS project_id, md5((i %% 200000)::VARCHAR) AS name,
		'node-' || md5(i::VARCHAR) AS node, TIMESTAMP '2026-12-29 01:00:00' + to_seconds(i %% 3600) AS timestamp
		FROM range(400000) r(i)) TO '%s' (FORMAT PARQUET)`, projectID, path))
	require.NoError(t, err)
	record := &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "test_source", Path: path,
		RowCount: 400_000, SchemaVersion: CurrentSchemaVersion,
		MinTime: time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC), MaxTime: time.Date(2026, 12, 29, 1, 59, 59, 0, time.UTC)}
	build := func() (*Segment, error) {
		return compactor.BuildGroupedRollup(record, record.Stream, "test_rollup",
			`project_id, time_bucket(INTERVAL '1 minute', timestamp) AS timestamp, name,
				count(*)::BIGINT AS cnt, arg_max(node, timestamp) AS node`, "1, 2, 3 ORDER BY 2", t.TempDir())
	}
	whole, err := build()
	require.NoError(t, err)

	_, err = compactor.db.Exec("SET memory_limit = '100MB'")
	require.NoError(t, err)
	usual := rollupTimeSlices
	t.Cleanup(func() { rollupTimeSlices = usual })
	rollupTimeSlices = nil
	_, err = build()
	require.True(t, isOutOfMemory(err), "too big for one part: %v", err)
	rollupTimeSlices = usual
	inParts, err := build()
	require.NoError(t, err)

	_, err = compactor.db.Exec("SET memory_limit = '1GB'")
	require.NoError(t, err)
	require.Equal(t, whole.RowCount, inParts.RowCount)
	require.True(t, whole.MinTime.Equal(inParts.MinTime) && whole.MaxTime.Equal(inParts.MaxTime))
	var different int
	require.NoError(t, compactor.db.QueryRow(`SELECT count(*) FROM (SELECT project_id, timestamp, name, cnt
		FROM read_parquet(?) EXCEPT SELECT project_id, timestamp, name, cnt FROM read_parquet(?))`,
		whole.Path, inParts.Path).Scan(&different))
	require.Zero(t, different)
	left, err := filepath.Glob(filepath.Join(filepath.Dir(inParts.Path), "*"))
	require.NoError(t, err)
	require.Equal(t, []string{inParts.Path}, left, "the parts are removed")
	_, err = os.Stat(inParts.Path)
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), inParts.CreatedAt, time.Minute)
}
