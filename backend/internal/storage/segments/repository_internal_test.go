package segments

import (
	"strings"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// By id alone Postgres probed every stream and month partition of the
// catalog; a statement on records must touch only the partitions holding them.
func Test_ByRecords_StatementOnRecords_ScansOnlyTheirPartition(t *testing.T) {
	now := time.Now().UTC()
	require.NoError(t, (&SegmentRepository{}).EnsurePartitions(now))
	record := &SegmentRecord{ID: uuid.New(), Stream: "logs", MaxTime: now}

	plan := explain(t, func(db *gorm.DB) *gorm.DB {
		return byRecords(db.Model(&SegmentRecord{}), []*SegmentRecord{record}).Find(&[]*SegmentRecord{})
	})

	require.Contains(t, plan, "stream_segments_logs_"+now.Format("200601"))
	for _, other := range []string{"stream_segments_spans", "stream_segments_metrics", "stream_segments_other"} {
		require.NotContains(t, plan, other)
	}
	require.Equal(t, 1, strings.Count(plan, " on stream_segments_"), plan)
}

// A record built in Go has nanoseconds that Postgres doesn't keep.
func Test_StatementsOnRecords_NanosecondTimes_StillFindTheStoredRow(t *testing.T) {
	repo := &SegmentRepository{}
	now := time.Now().UTC().Truncate(time.Second).Add(999_999_999 * time.Nanosecond)
	projectID := uuid.New()
	record := &SegmentRecord{
		ProjectID: projectID, Stream: "logs", Path: "/tmp/" + uuid.NewString() + ".parquet",
		RowCount: 1, SizeBytes: 1, MinTime: now.Add(-time.Minute), MaxTime: now,
	}
	require.NoError(t, repo.Create(record))
	t.Cleanup(func() { _, _ = repo.DeleteByProject(projectID, "logs") })

	require.NoError(t, repo.MarkUploaded(record, "logs/"+record.ID.String()+".parquet"))
	require.NoError(t, repo.SetLevel([]*SegmentRecord{record}, LevelCompacted))
	exists, err := repo.Exists(record)
	require.NoError(t, err)
	require.True(t, exists)
	listed, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NotNil(t, listed[0].UploadedAt)
	require.Equal(t, LevelCompacted, listed[0].Level)

	require.NoError(t, repo.DeleteRecords([]*SegmentRecord{record}))
	exists, err = repo.Exists(record)
	require.NoError(t, err)
	require.False(t, exists)
}

func explain(t *testing.T, build func(*gorm.DB) *gorm.DB) string {
	t.Helper()
	statement := build(storage.GetDb().Session(&gorm.Session{DryRun: true})).Statement
	var lines []string
	require.NoError(t, storage.GetDb().Raw("EXPLAIN "+statement.SQL.String(), statement.Vars...).
		Scan(&lines).Error)
	return strings.Join(lines, "\n")
}
