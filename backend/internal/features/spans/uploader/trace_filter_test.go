package spans_uploader_test

import (
	"context"
	"path/filepath"
	"testing"

	spans_uploader "obzly/internal/features/spans/uploader"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/stretchr/testify/require"
)

// A compacted segment goes up with its trace filter and is recorded with
// it; a first-level flush gets none (it is merged soon).
func Test_Upload_CompactedSegment_UploadsItsTraceFilter(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	projectID := seedOneSegment(t, dataDir)
	store := newMemStore(t)
	uploader := spans_uploader.NewSpanUploader(store)
	blooms, err := segments.NewTokenBlooms(filepath.Join(dataDir, "spill"))
	require.NoError(t, err)
	uploader.SetTokenBlooms(blooms)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, records, 1)
	flush := *records[0]

	require.NoError(t, uploader.Upload(ctx, &flush))

	records, err = repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Nil(t, records[0].Stats.TraceBloom, "a flush gets no filter")
	require.NoFileExists(t, segments.TraceBloomPath(records[0].Path))

	require.NoError(t, storage.GetDb().Model(&segments.SegmentRecord{}).Where("id = ?", records[0].ID).
		Updates(map[string]any{"level": segments.LevelCompacted, "uploaded_at": nil}).Error)
	records[0].Level = segments.LevelCompacted
	require.NoError(t, uploader.Upload(ctx, records[0]))

	records, err = repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.True(t, records[0].Stats.HasTraceBloom())
	require.Equal(t, []string{"gateway"}, records[0].Stats.Services, "the other stats stay")
	exists, err := store.Exists(ctx, records[0].ObjectKey+segments.TraceBloomSuffix)
	require.NoError(t, err)
	require.True(t, exists)
	kept := segments.SkipByTraceIDs(ctx, store, t.TempDir(), records, []string{"ffffffffffffffffffffffffffffffff"})
	require.Empty(t, kept)
	kept = segments.SkipByTraceIDs(ctx, store, t.TempDir(), records, []string{"0102030405060708090a0b0c0d0e0f10"})
	require.Len(t, kept, 1)
}

// A merge is published before its catalog row exists: the filter goes up
// first and the flag rides on the record the row is written from.
func Test_Publish_SetsTheTraceFilterFlagOnTheRecord(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	projectID := seedOneSegment(t, dataDir)
	store := newMemStore(t)
	uploader := spans_uploader.NewSpanUploader(store)
	blooms, err := segments.NewTokenBlooms(filepath.Join(dataDir, "spill"))
	require.NoError(t, err)
	uploader.SetTokenBlooms(blooms)
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "spans")
	require.NoError(t, err)
	merged := *records[0]

	require.NoError(t, uploader.Publish(ctx, &merged))

	require.True(t, merged.Stats.HasTraceBloom())
	exists, err := store.Exists(ctx, merged.ObjectKey+segments.TraceBloomSuffix)
	require.NoError(t, err)
	require.True(t, exists)
}
