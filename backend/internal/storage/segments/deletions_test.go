package segments_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCatalog lists the ids it holds.
type fakeCatalog map[uuid.UUID]bool

func (c fakeCatalog) Listed(records []*segments.SegmentRecord) (map[uuid.UUID]bool, error) {
	listed := map[uuid.UUID]bool{}
	for _, record := range records {
		listed[record.ID] = c[record.ID]
	}
	return listed, nil
}

func Test_ResolveFilesChecked_SegmentReplacedSincePlanning_ReturnsErrStaleSegments(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore(t)
	dir := t.TempDir()
	readable := uploadedRecord(t, store, dir)
	replaced := goneRecord(dir)

	_, err := segments.ResolveFilesChecked(ctx, store, filepath.Join(dir, "cache"),
		[]*segments.SegmentRecord{readable, replaced}, nil, fakeCatalog{readable.ID: true})

	require.ErrorIs(t, err, segments.ErrStaleSegments)
}

func Test_ResolveFilesChecked_SegmentStillCatalogedButObjectGone_SkipsIt(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore(t)
	dir := t.TempDir()
	readable := uploadedRecord(t, store, dir)
	lost := goneRecord(dir)

	files, err := segments.ResolveFilesChecked(ctx, store, filepath.Join(dir, "cache"),
		[]*segments.SegmentRecord{readable, lost}, nil, fakeCatalog{readable.ID: true, lost.ID: true})

	require.NoError(t, err)
	assert.Len(t, files, 1, "a lost segment is left out, as reconcile retires it")
}

func Test_ResolveFilesChecked_SegmentNotUploadedYet_SkipsIt(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore(t)
	dir := t.TempDir()
	pending := &segments.SegmentRecord{
		ID: uuid.New(), ProjectID: uuid.New(), Stream: "metrics", Path: filepath.Join(dir, "other-replica.parquet"),
	}

	files, err := segments.ResolveFilesChecked(ctx, store, filepath.Join(dir, "cache"),
		[]*segments.SegmentRecord{pending}, nil, fakeCatalog{})

	require.NoError(t, err)
	assert.Empty(t, files)
}

func Test_DeleteLater_WithObjectStore_KeepsTheObjectUntilTheGracePasses(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore(t)
	dir := t.TempDir()
	record := uploadedRecord(t, store, dir)
	require.NoError(t, os.WriteFile(record.Path, []byte("local copy"), 0o644))
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM segment_deletions WHERE object_key = ?", record.ObjectKey) })

	require.NoError(t, segments.DeleteLater(newCompactor(t), store, []*segments.SegmentRecord{record}, nil))

	assert.NoFileExists(t, record.Path, "readers fetch the object meanwhile")
	requireObject(t, store, record.ObjectKey, true)
	_, err := segments.SweepDeletions(ctx, store, []string{record.Stream}, time.Now().UTC())
	require.NoError(t, err)
	requireObject(t, store, record.ObjectKey, true)

	_, err = segments.SweepDeletions(ctx, store, []string{record.Stream}, time.Now().UTC().Add(segments.DeleteGrace))
	require.NoError(t, err)
	requireObject(t, store, record.ObjectKey, false)
	var queued int64
	require.NoError(t, storage.GetDb().Model(&segments.SegmentDeletion{}).
		Where("object_key = ?", record.ObjectKey).Count(&queued).Error)
	assert.Zero(t, queued, "a swept deletion leaves the queue")
}

func Test_DeleteLater_WithoutObjectStore_KeepsTheLocalFileUntilTheGracePasses(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	record := &segments.SegmentRecord{
		ID: uuid.New(), ProjectID: uuid.New(), Stream: "metrics", Path: filepath.Join(dir, "local.parquet"),
	}
	require.NoError(t, os.WriteFile(record.Path, []byte("only copy"), 0o644))
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM segment_deletions WHERE path = ?", record.Path) })

	require.NoError(t, segments.DeleteLater(newCompactor(t), nil, []*segments.SegmentRecord{record}, nil))

	assert.FileExists(t, record.Path)
	_, err := segments.SweepDeletions(ctx, nil, []string{"no-such-stream"}, time.Now().UTC().Add(time.Hour))
	require.NoError(t, err)
	assert.FileExists(t, record.Path, "a sweep of other streams keeps it")
	var queued []segments.SegmentDeletion
	require.NoError(t, storage.GetDb().Where("path = ?", record.Path).Find(&queued).Error)
	require.Len(t, queued, 1)
	assert.WithinDuration(t, time.Now().Add(segments.DeleteGrace), queued[0].DeleteAfter, time.Minute)
}

func Test_Reconcile_ObjectQueuedForDeletion_IsNotAnOrphan(t *testing.T) {
	ctx := context.Background()
	store := newMemObjectStore(t)
	dir := t.TempDir()
	project := uuid.New()
	retired := writeSegment(t, dir, project, time.Now().UTC().Add(-time.Hour).Truncate(time.Hour))
	require.NoError(t, store.Upload(ctx, retired.ObjectKey, retired.Path))
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM segment_deletions WHERE object_key = ?", retired.ObjectKey) })
	require.NoError(t, segments.DeleteLater(newCompactor(t), store, []*segments.SegmentRecord{retired}, nil))

	report, err := segments.Reconcile(ctx, store, segments.ReconcileOptions{
		Streams: []string{"logs"}, Projects: []uuid.UUID{project}, DataDir: t.TempDir(),
		AdoptSince: time.Now().Add(-24 * time.Hour),
	})

	require.NoError(t, err)
	assert.NotContains(t, findingsByID(report), retired.ID.String(),
		"adopting it would bring merged-away rows back twice")
}

// uploadedRecord is a metrics segment whose only copy is an object.
func uploadedRecord(t *testing.T, store *segments.ObjectStore, dir string) *segments.SegmentRecord {
	t.Helper()
	record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "metrics"}
	record.Path = filepath.Join(dir, record.ID.String()+".parquet")
	record.ObjectKey = "deletions-test/" + record.ID.String() + ".parquet"
	upload := filepath.Join(dir, "upload-"+record.ID.String())
	require.NoError(t, os.WriteFile(upload, []byte("segment"), 0o644))
	require.NoError(t, store.Upload(context.Background(), record.ObjectKey, upload))
	return record
}

// goneRecord is a segment with an object key but neither object nor file.
func goneRecord(dir string) *segments.SegmentRecord {
	record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "metrics"}
	record.Path = filepath.Join(dir, record.ID.String()+".parquet")
	record.ObjectKey = "deletions-test/" + record.ID.String() + ".parquet"
	return record
}

func newCompactor(t *testing.T) *segments.Compactor {
	t.Helper()
	compactor, err := segments.NewCompactor()
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	return compactor
}

func requireObject(t *testing.T, store *segments.ObjectStore, key string, want bool) {
	t.Helper()
	exists, err := store.Exists(context.Background(), key)
	require.NoError(t, err)
	require.Equal(t, want, exists)
}
