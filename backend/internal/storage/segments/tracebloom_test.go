package segments_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"obzly/internal/storage"
	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/memblob"
)

// A trace filter says yes to every trace id of its file and no to others;
// SkipByTraceIDs keeps a segment holding any of the ids and every segment
// without a filter. The empty trace id ("no trace") is never in it.
func Test_TraceBloom_BuildAndSkip(t *testing.T) {
	dir := t.TempDir()
	path := writeTraceIDs(t, dir, "spans.parquet", "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", "", "")
	db := openDuckDB(t)
	built, err := segments.BuildTraceBloom(context.Background(), db, "spans", path)
	require.NoError(t, err)
	require.True(t, built)
	withFilter := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans", Path: path,
		Stats: &segments.SegmentStats{TraceBloom: new(true)}}
	noFilter := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans",
		Path: filepath.Join(dir, "other.parquet")}
	skip := func(ids ...string) []*segments.SegmentRecord {
		return segments.SkipByTraceIDs(context.Background(), nil, dir,
			[]*segments.SegmentRecord{withFilter, noFilter}, ids)
	}

	require.Len(t, skip("4bf92f3577b34da6a3ce929d0e0e4736"), 2)
	require.Len(t, skip("00f067aa0ba902b7"), 2)
	require.Len(t, skip("ffffffffffffffffffffffffffffffff", "00f067aa0ba902b7"), 2, "any of the ids")
	require.Equal(t, []*segments.SegmentRecord{noFilter}, skip("ffffffffffffffffffffffffffffffff"))
	require.Equal(t, []*segments.SegmentRecord{noFilter}, skip("4BF92F3577B34DA6A3CE929D0E0E4736"),
		"exact, as trace_id = is")
	require.Len(t, skip(), 2, "no ids: no skipping")

	built, err = segments.BuildTraceBloom(context.Background(), db, "metrics", path)
	require.NoError(t, err)
	require.False(t, built, "metrics keep no trace filters")
}

// A filter whose file can't be read (missing, corrupt) never skips: the
// segment is read, so a lookup never misses rows.
func Test_SkipByTraceIDs_UnreadableFilter_KeepsTheSegment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gone.parquet")
	missing := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans", Path: path,
		Stats: &segments.SegmentStats{TraceBloom: new(true)}}
	corruptPath := filepath.Join(dir, "corrupt.parquet")
	require.NoError(t, os.WriteFile(segments.TraceBloomPath(corruptPath), []byte("junk"), 0o644))
	corrupt := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans", Path: corruptPath,
		Stats: &segments.SegmentStats{TraceBloom: new(true)}}
	none := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans", Path: path,
		Stats: &segments.SegmentStats{TraceBloom: new(false)}}

	kept := segments.SkipByTraceIDs(context.Background(), nil, dir,
		[]*segments.SegmentRecord{missing, corrupt, none}, []string{"4bf92f3577b34da6a3ce929d0e0e4736"})

	require.Len(t, kept, 3)
}

// No false negatives over a large file, and about the 1% false positive
// rate the filter is sized for.
func Test_TraceBloom_ManyTraces_MissesNoneAndFalsePositivesStayNearOnePercent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "many.parquet")
	db := openDuckDB(t)
	const traces = 200_000
	_, err := db.Exec(fmt.Sprintf(`COPY (SELECT md5(i::VARCHAR) AS trace_id FROM range(%d) t(i), range(3) r(j))
		TO '%s' (FORMAT PARQUET)`, traces, path))
	require.NoError(t, err)
	built, err := segments.BuildTraceBloom(context.Background(), db, "spans", path)
	require.NoError(t, err)
	require.True(t, built)
	info, err := os.Stat(segments.TraceBloomPath(path))
	require.NoError(t, err)
	require.Less(t, info.Size(), int64(traces*13/10), "about 1.2 bytes a trace")
	record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "spans", Path: path,
		Stats: &segments.SegmentStats{TraceBloom: new(true)}}
	kept := func(id string) bool {
		return len(segments.SkipByTraceIDs(context.Background(), nil, dir,
			[]*segments.SegmentRecord{record}, []string{id})) == 1
	}

	var present, absent string
	require.NoError(t, db.QueryRow(fmt.Sprintf(
		`SELECT string_agg(md5(i::VARCHAR), ','), string_agg(md5((i + %d)::VARCHAR), ',')
		FROM range(0, %d, 10) t(i)`, traces, traces)).Scan(&present, &absent))
	for _, id := range strings.Split(present, ",") {
		require.True(t, kept(id), id)
	}
	falsePositives := 0
	checked := strings.Split(absent, ",")
	for _, id := range checked {
		if kept(id) {
			falsePositives++
		}
	}
	require.Less(t, float64(falsePositives)/float64(len(checked)), 0.02)
}

// A logs file from before the trace_id column gets an empty filter: none of
// its rows can match a trace id.
func Test_TraceBloom_FileWithoutTheColumn_HoldsNoTrace(t *testing.T) {
	dir := t.TempDir()
	path := writeMessages(t, dir, "old.parquet", "trace 4bf92f3577b34da6a3ce929d0e0e4736 in the message only")
	db := openDuckDB(t)

	built, err := segments.BuildTraceBloom(context.Background(), db, "logs", path)

	require.NoError(t, err)
	require.True(t, built)
	record := &segments.SegmentRecord{ID: uuid.New(), ProjectID: uuid.New(), Stream: "logs", Path: path,
		Stats: &segments.SegmentStats{TraceBloom: new(true)}}
	require.Empty(t, segments.SkipByTraceIDs(context.Background(), nil, dir,
		[]*segments.SegmentRecord{record}, []string{"4bf92f3577b34da6a3ce929d0e0e4736"}))
}

// Slim planning stats keep the filter flags (booleans: the filters are
// files), and retention deletes a segment's trace filter with it.
func Test_TraceBloomFlag_ListedForPlanningAndDeletedWithItsSegment(t *testing.T) {
	repo := &segments.SegmentRepository{}
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	projectID := uuid.New()
	old := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Second)
	record := segments.FromSegment(sampleSegment(projectID, "spans", old, old.Add(time.Minute)))
	record.Level = segments.LevelCompacted
	record.ObjectKey = segments.ObjectKeyFor(record)
	uploaded := time.Now().UTC()
	record.UploadedAt = &uploaded
	segments.SetTraceBloom(record, new(true))
	require.NoError(t, repo.Create(record))
	local := filepath.Join(t.TempDir(), "filter")
	require.NoError(t, os.WriteFile(local, []byte("filter"), 0o644))
	require.NoError(t, store.Upload(context.Background(), record.ObjectKey, local))
	require.NoError(t, store.Upload(context.Background(), record.ObjectKey+segments.TraceBloomSuffix, local))

	expired, err := repo.ListExpired(projectID, "spans", old.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, expired, 1)
	require.True(t, expired[0].Stats.HasTraceBloom())
	compactable, err := repo.ListCompactable(projectID, "spans")
	require.NoError(t, err)
	require.True(t, compactable[0].Stats.HasTraceBloom())

	compactor, err := segments.NewCompactor(segments.WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	require.NoError(t, repo.DeleteRecords(expired))
	require.NoError(t, segments.DeleteNow(context.Background(), compactor, store, expired, nil))
	for _, key := range []string{record.ObjectKey, record.ObjectKey + segments.TraceBloomSuffix} {
		exists, err := store.Exists(context.Background(), key)
		require.NoError(t, err)
		require.False(t, exists, key)
	}
}

// The backfill gives an uploaded segment without a trace filter one,
// reading only its trace id column from object storage; a segment over the
// cap is marked without one so it isn't retried.
func Test_BackfillTraceBlooms_FetchesTheTraceColumnAndUploadsAFilter(t *testing.T) {
	ctx := context.Background()
	store, err := segments.NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	dir := t.TempDir()
	db := openDuckDB(t)
	path := filepath.Join(dir, "spans.parquet")
	_, err = db.Exec(fmt.Sprintf(`COPY (SELECT md5(i::VARCHAR) AS trace_id, repeat('x', 200) AS attributes
		FROM range(5000) t(i)) TO '%s' (FORMAT PARQUET)`, path))
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	// Newest first: far in the future, so this runs ahead of rows other
	// tests left in the shared catalog.
	future := time.Date(2190, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(time.Now().UnixNano() % 1e9))
	record := segments.FromSegment(segments.Segment{Path: path, ProjectID: uuid.New(), Stream: "spans",
		RowCount: 5000, SizeBytes: info.Size(), MinTime: future, MaxTime: future, CreatedAt: time.Now().UTC()})
	record.Level = segments.LevelCompacted
	record.ObjectKey = segments.ObjectKeyFor(record)
	uploaded := time.Now().UTC()
	record.UploadedAt = &uploaded
	require.NoError(t, store.Upload(ctx, record.ObjectKey, path))
	require.NoError(t, (&segments.SegmentRepository{}).Create(record))
	require.NoError(t, os.Remove(path))
	blooms, err := segments.NewTokenBlooms(filepath.Join(dir, "spill"))
	require.NoError(t, err)

	done, err := segments.BackfillTraceBlooms(ctx, blooms, store, "spans", 1, t.TempDir(), time.Minute)

	require.NoError(t, err)
	require.Equal(t, 1, done)
	var stored segments.SegmentRecord
	require.NoError(t, storage.GetDb().Where("id = ?", record.ID).First(&stored).Error)
	require.True(t, stored.Stats.HasTraceBloom())
	cacheDir := t.TempDir()
	kept := func(id string) int {
		return len(segments.SkipByTraceIDs(ctx, store, cacheDir, []*segments.SegmentRecord{&stored}, []string{id}))
	}
	var traceID string
	require.NoError(t, db.QueryRow(`SELECT md5(4321::VARCHAR)`).Scan(&traceID))
	require.Equal(t, 1, kept(traceID), "downloaded once, then read from the cache")
	require.Equal(t, 0, kept("ffffffffffffffffffffffffffffffff"))
	require.FileExists(t, filepath.Join(cacheDir, "spans", record.ProjectID.String(),
		record.ID.String()+segments.TraceBloomSuffix))
}

func writeTraceIDs(t *testing.T, dir, name string, traceIDs ...string) string {
	t.Helper()
	db := openDuckDB(t)
	path := filepath.Join(dir, name)
	values := make([]string, len(traceIDs))
	for i, id := range traceIDs {
		values[i] = fmt.Sprintf("('%s')", id)
	}
	_, err := db.Exec(fmt.Sprintf("COPY (SELECT * FROM (VALUES %s, (NULL)) v(trace_id)) TO '%s' (FORMAT PARQUET)",
		strings.Join(values, ", "), path))
	require.NoError(t, err)
	return path
}

// A segment's filters beside it in object storage aren't orphans; a filter
// of no segment is reported as one.
func Test_Reconcile_FiltersOfKnownSegments_AreNotFindings(t *testing.T) {
	ctx := context.Background()
	store, err := segments.NewObjectStore(ctx, "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project := uuid.New()
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM stream_segments WHERE project_id = ?", project) })
	record := writeSegment(t, t.TempDir(), project, time.Now().UTC().Add(-48*time.Hour).Truncate(time.Hour))
	record.Stream = "spans"
	record.ObjectKey = segments.ObjectKeyFor(record)
	segments.SetTraceBloom(record, new(true))
	require.NoError(t, storage.GetDb().Create(record).Error)
	for _, key := range []string{record.ObjectKey, record.ObjectKey + segments.TraceBloomSuffix,
		record.ObjectKey + segments.BloomSuffix} {
		require.NoError(t, store.Upload(ctx, key, record.Path))
	}
	stray := strings.Replace(record.ObjectKey, record.ID.String(), uuid.NewString(), 1) + segments.TraceBloomSuffix
	require.NoError(t, store.Upload(ctx, stray, record.Path))

	report, err := segments.Reconcile(ctx, store, segments.ReconcileOptions{
		Streams: []string{"spans"}, Projects: []uuid.UUID{project}, DataDir: t.TempDir(),
	})

	require.NoError(t, err)
	require.Len(t, report.Findings, 1)
	require.Equal(t, stray, report.Findings[0].ObjectKey)
}
