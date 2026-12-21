package logs_uploader_test

import (
	"context"
	"path/filepath"
	"testing"

	logs_uploader "obzly/internal/features/logs/uploader"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// A compacted log segment goes up with a token and a trace filter, both
// recorded; the token filter's flag and the stats lists stay.
func Test_Upload_CompactedLogSegment_UploadsItsTraceFilterToo(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	projectID := seedOneSegment(t, dataDir)
	store := newMemStore(t)
	uploader := logs_uploader.NewLogUploader(store)
	blooms, err := segments.NewTokenBlooms(filepath.Join(dataDir, "spill"))
	require.NoError(t, err)
	uploader.SetTokenBlooms(blooms)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.NoError(t, storage.GetDb().Model(&segments.SegmentRecord{}).Where("id = ?", records[0].ID).
		Update("level", segments.LevelCompacted).Error)
	records[0].Level = segments.LevelCompacted

	require.NoError(t, uploader.Upload(ctx, records[0]))

	records, err = repo.ListByProject(projectID, "logs")
	require.NoError(t, err)
	require.True(t, records[0].Stats.HasTraceBloom())
	require.True(t, records[0].Stats.HasTokenBloom())
	require.Equal(t, []string{"info"}, records[0].Stats.Levels)
	for _, suffix := range []string{segments.BloomSuffix, segments.TraceBloomSuffix} {
		exists, err := store.Exists(ctx, records[0].ObjectKey+suffix)
		require.NoError(t, err)
		require.True(t, exists, suffix)
	}
}
