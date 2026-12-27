package spans_compactor

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	spans_core "obzly/internal/features/spans/core"
	spans_ingester "obzly/internal/features/spans/ingester"
	spans_uploader "obzly/internal/features/spans/uploader"
	"obzly/internal/storage/segments"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The legacy rewrite replaces a file and deletes it at once: its spans are in
// the new one, so a merge that listed the old one must not go on without it.
func Test_Siblings_OneWasReplacedSinceTheDayWasListed_IsNotTakenForLost(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	ingester, err := spans_ingester.NewSpanIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: {{
		ID: uuid.New(), ProjectID: projectID, TraceID: "t", SpanID: "s", Name: "op", ServiceName: "svc",
		StartTime: day, EndTime: day.Add(time.Millisecond), StatusCode: spans_core.StatusCodeOK,
	}}}))
	compactor, err := NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	siblings, err := compactor.daySiblings(projectID, day)
	require.NoError(t, err)
	require.Len(t, siblings, 1)
	require.NoError(t, compactor.segmentRepo.DeleteRecords(siblings))
	require.NoError(t, os.Remove(siblings[0].Path))
	unreadable := map[uuid.UUID]bool{}

	_, _, _, err = compactor.samplingFilter(siblings, nil, unreadable, spans_core.SpanSampling{Rate: 0.5})

	require.ErrorIs(t, err, errDayChanged)
	require.Empty(t, unreadable)
}

// Two passes shared a temp file, and one took the file the other was still
// writing for a damaged segment.
func Test_SamplingFilter_TwoPassesAtOnce_ReadEveryFile(t *testing.T) {
	// The uploader tests delete every uploaded row of the shared catalog.
	test_utils.AcquireExclusiveGlobalQueue(t, "spans-uploaded-queue")
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	ingester, err := spans_ingester.NewSpanIngester(dataDir, segments.WithMaxRows(1))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	for i := range 4 {
		at := day.Add(time.Duration(i) * time.Hour)
		require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: {{
			ID: uuid.New(), ProjectID: projectID, TraceID: uuid.NewString(), SpanID: "s", Name: "op", ServiceName: "svc",
			StartTime: at, EndTime: at.Add(time.Millisecond), StatusCode: spans_core.StatusCodeError,
		}}}))
	}
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = spans_uploader.NewSpanUploader(store).UploadPending(context.Background(), 10)
	require.NoError(t, err)
	compactor, err := NewSpanCompactor(dataDir, WithObjectStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	siblings, err := compactor.daySiblings(projectID, day)
	require.NoError(t, err)
	require.Len(t, siblings, 4)
	for _, record := range siblings {
		require.NoError(t, os.Remove(record.Path))
	}

	for range 10 {
		require.NoError(t, os.RemoveAll(compactor.traceListDir(projectID)))
		unreadable := [2]map[uuid.UUID]bool{{}, {}}
		var errs [2]error
		var wg sync.WaitGroup
		for pass := range 2 {
			wg.Go(func() {
				_, _, _, errs[pass] = compactor.samplingFilter(
					siblings, nil, unreadable[pass], spans_core.SpanSampling{Rate: 0.5})
			})
		}
		wg.Wait()
		for pass := range 2 {
			require.NoError(t, errs[pass])
			require.Empty(t, unreadable[pass])
		}
	}
	left, err := os.ReadDir(compactor.traceListDir(projectID))
	require.NoError(t, err)
	require.Len(t, left, 4, "one list per file, and no temp file")
}

func Test_DeleteOldTraceLists_OfEveryProject_KeepsTheUsedOnes(t *testing.T) {
	compactor, err := NewSpanCompactor(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	write := func(age time.Duration) string {
		path := filepath.Join(compactor.traceListDir(uuid.New()), "a.parquet")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o644))
		at := time.Now().Add(-age)
		require.NoError(t, os.Chtimes(path, at, at))
		return path
	}
	old, used := write(3*24*time.Hour), write(time.Hour)

	compactor.deleteOldTraceLists()

	require.NoFileExists(t, old)
	require.FileExists(t, used)
}
