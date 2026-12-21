package segments

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// rowGroupsOverlapping is how many of file's row groups a filter on
// timestamp in [from, to) reads: those whose min/max don't rule it out.
func rowGroupsOverlapping(t *testing.T, compactor *Compactor, file string, from, to time.Time) (read, total int) {
	t.Helper()
	require.NoError(t, compactor.db.QueryRow(`
		SELECT count(*) FILTER (WHERE stats_min::TIMESTAMP < ?::TIMESTAMP AND stats_max::TIMESTAMP >= ?::TIMESTAMP),
		       count(*)
		FROM parquet_metadata(?) WHERE path_in_schema = 'timestamp'`,
		to.Format(time.DateTime), from.Format(time.DateTime), file).Scan(&read, &total))
	return read, total
}

// A 15-minute search of a merged hour read every row group with hour
// buckets (each sorted by service across the hour); 10-minute buckets
// leave it about two.
func Test_MergeSegmentsAt_TenMinuteBuckets_AFifteenMinuteWindowReadsFewerRowGroups(t *testing.T) {
	defer func(previous time.Duration) { CompactionTimeBucket["logs"] = previous }(CompactionTimeBucket["logs"])
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	defer func() { _ = compactor.Close() }()
	dir := t.TempDir()
	projectID := uuid.New()
	base := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	var records []*SegmentRecord
	for i := range 4 {
		path := filepath.Join(dir, fmt.Sprintf("flush_%d.parquet", i))
		_, err := compactor.db.Exec(fmt.Sprintf(`COPY (
			SELECT uuid()::VARCHAR AS id, 'svc' || (random() * 30)::INT AS service_name,
			       (TIMESTAMP '%s' + to_microseconds((random() * 3600e6)::BIGINT))::TIMESTAMP_NS AS timestamp,
			       md5(random()::VARCHAR) AS message
			FROM range(300000)) TO '%s' (FORMAT PARQUET)`, base.Format(time.DateTime), path))
		require.NoError(t, err)
		records = append(records, &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "logs", Path: path,
			RowCount: 300_000, SchemaVersion: CurrentSchemaVersion})
	}
	from, to := base.Add(20*time.Minute), base.Add(35*time.Minute)

	CompactionTimeBucket["logs"] = time.Hour
	hourly, err := compactor.MergeSegmentsAt(records, dir, LevelCompacted)
	require.NoError(t, err)
	hourlyRead, total := rowGroupsOverlapping(t, compactor, hourly.Path, from, to)

	CompactionTimeBucket["logs"] = 10 * time.Minute
	bucketed, err := compactor.MergeSegmentsAt(records, dir, LevelCompacted)
	require.NoError(t, err)
	bucketedRead, bucketedTotal := rowGroupsOverlapping(t, compactor, bucketed.Path, from, to)

	t.Logf("15-minute window: %d of %d row groups with hour buckets, %d of %d with 10-minute buckets",
		hourlyRead, total, bucketedRead, bucketedTotal)
	require.Equal(t, total, hourlyRead)
	require.LessOrEqual(t, bucketedRead, 3)
	var rows int64
	require.NoError(t, compactor.db.QueryRow("SELECT count(*) FROM read_parquet(?) WHERE timestamp >= ? AND timestamp < ?",
		bucketed.Path, from, to).Scan(&rows))
	require.Positive(t, rows)
}
