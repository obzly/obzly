package segments

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/memblob"
)

// With the disk below the download reserve, every download evicts what it
// can. Files a query is fetching, or has just fetched, must not be among
// them: a cold query failed with "No files found", and a partial file was
// deleted under the call extending it ("too small to be a Parquet file").
func Test_ResolveFiles_WhenTheDiskIsShortOfRoom_ReturnsEveryFetchedFile(t *testing.T) {
	fakeFullDisk(t)
	ctx := context.Background()
	store, err := NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	dir := t.TempDir()
	projectID := uuid.New()
	var records []*SegmentRecord
	for i := range 40 {
		local := filepath.Join(dir, fmt.Sprintf("upload-%d.parquet", i))
		require.NoError(t, os.WriteFile(local, fmt.Appendf(nil, "segment %d", i), 0o644))
		record := &SegmentRecord{ID: uuid.New(), ProjectID: projectID, Stream: "metrics",
			Path: filepath.Join(dir, "elsewhere", fmt.Sprintf("%d.parquet", i))}
		record.ObjectKey = "lowdisk/" + record.ID.String() + ".parquet"
		require.NoError(t, store.Upload(ctx, record.ObjectKey, local))
		records = append(records, record)
	}
	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	files, failed := resolveFiles(queryCtx, store, filepath.Join(dir, "cache"), records, nil)

	require.Empty(t, failed)
	require.Len(t, files, len(records))
	for i, file := range files {
		content, err := os.ReadFile(file.Path)
		require.NoError(t, err, "file %d was evicted before the query read it", i)
		require.Equal(t, fmt.Sprintf("segment %d", i), string(content))
	}
}

func Test_ResolvePartial_WhenTheDiskIsShortOfRoom_KeepsTheFileItExtends(t *testing.T) {
	fakeFullDisk(t)
	partialMinSize = 0
	t.Cleanup(func() { partialMinSize = defaultPartialMinSize })
	ctx := context.Background()
	store, err := NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	source := filepath.Join(t.TempDir(), "segment.parquet")
	_, err = db.Exec(`COPY (SELECT i AS id, ['info', 'warn', 'error'][1 + i % 3] AS level, i % 7 AS service,
		(SELECT string_agg(md5((i * 31 + x)::VARCHAR), '') FROM range(30) r(x)) AS message
		FROM range(20000) t(i)) TO '` + source + `' (FORMAT PARQUET, ROW_GROUP_SIZE 4096)`)
	require.NoError(t, err)
	info, err := os.Stat(source)
	require.NoError(t, err)
	record := &SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", Path: "/nowhere/x.parquet",
		ObjectKey: "logs/lowdisk.parquet", SizeBytes: info.Size(), SchemaVersion: CurrentSchemaVersion}
	require.NoError(t, store.Upload(ctx, record.ObjectKey, source))
	cacheDir := t.TempDir()
	services := "SELECT sum(service)::VARCHAR FROM read_parquet(?) WHERE level = 'warn'"
	query := func(path string) string {
		var result string
		require.NoError(t, db.QueryRow(services, path).Scan(&result))
		return result
	}

	_, err = resolvePartial(ctx, store, cacheDir, record, []string{"level"})
	require.NoError(t, err)
	path, err := resolvePartial(ctx, store, cacheDir, record, []string{"level", "service"})

	require.NoError(t, err)
	require.Equal(t, query(source), query(path))
}

// Fetching a small column of a large segment into a full cache evicts about
// what it takes, not the segment's size.
func Test_ResolvePartial_WhenTheCacheIsFull_EvictsOnlyWhatItNeeds(t *testing.T) {
	partialMinSize = 0
	t.Cleanup(func() { partialMinSize = defaultPartialMinSize })
	ctx := context.Background()
	store, err := NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	source := filepath.Join(t.TempDir(), "segment.parquet")
	_, err = db.Exec(`COPY (SELECT ['info', 'warn', 'error'][1 + i % 3] AS level,
		(SELECT string_agg(md5((i * 31 + x)::VARCHAR), '') FROM range(30) r(x)) AS message
		FROM range(20000) t(i)) TO '` + source + `' (FORMAT PARQUET, ROW_GROUP_SIZE 4096)`)
	require.NoError(t, err)
	info, err := os.Stat(source)
	require.NoError(t, err)
	record := &SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", Path: "/nowhere/x.parquet",
		ObjectKey: "logs/full.parquet", SizeBytes: info.Size(), SchemaVersion: CurrentSchemaVersion}
	require.NoError(t, store.Upload(ctx, record.ObjectKey, source))
	cacheDir := t.TempDir()
	const files, each = 16, 256 << 10
	for i := range files {
		path := filepath.Join(cacheDir, fmt.Sprintf("old-%d.parquet", i))
		require.NoError(t, os.WriteFile(path, make([]byte, each), 0o644))
	}
	require.Greater(t, info.Size(), int64(files*each), "the whole segment would take the whole cache")
	scratch.Store(&ScratchShares{Limit: 1 << 30, Cache: files * each})
	t.Cleanup(func() { scratch.Store(nil) })

	_, err = resolvePartial(ctx, store, cacheDir, record, []string{"level"})
	require.NoError(t, err)
	left, err := filepath.Glob(filepath.Join(cacheDir, "old-*.parquet"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(left), files-2)
	assert.Less(t, len(left), files)
}

// fakeFullDisk reports a disk with no free space, so every download tries
// to evict.
func fakeFullDisk(t *testing.T) {
	t.Helper()
	diskSpaceOf = func(string) (int64, int64, bool) { return 100 << 30, 0, true }
	t.Cleanup(func() { diskSpaceOf = diskSpace })
}
