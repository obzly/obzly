package spans_compactor_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	spans_compactor "obzly/internal/features/spans/compactor"
	spans_core "obzly/internal/features/spans/core"
	spans_ingester "obzly/internal/features/spans/ingester"
	spans_uploader "obzly/internal/features/spans/uploader"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	_ "github.com/marcboeker/go-duckdb/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	_ "gocloud.dev/blob/memblob"
)

const fanOut = 6

// Traces whose spans land in different flush files are tail sampled whole
// when their day merges cold: error and slow traces always, the rest at
// about the rate. Late spans for the same day get the same decision.
func Test_TailSampling_FanOut_KeepsTracesWholeOrDropsThem(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3).Add(9 * time.Hour)
	random := rand.New(rand.NewSource(11))
	const traceCount = 500
	traces := make([]string, traceCount)
	kind := make(map[string]string, traceCount)
	for i := range traces {
		traces[i] = fmt.Sprintf("%016x%016x", random.Uint64(), random.Uint64())
		switch {
		case i%10 == 0:
			kind[traces[i]] = "error"
		case i%10 == 1:
			kind[traces[i]] = "slow"
		default:
			kind[traces[i]] = "plain"
		}
	}
	ingester, err := spans_ingester.NewSpanIngester(dataDir, segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ingester.Close() })
	// Each service's spans flush on their own: a trace spans 6 files.
	for service := range fanOut {
		var batch []*spans_core.Span
		for i, traceID := range traces {
			start := day.Add(time.Duration(i) * time.Second)
			span := &spans_core.Span{
				ID: uuid.New(), ProjectID: projectID, TraceID: traceID,
				SpanID: fmt.Sprintf("%016x", random.Uint64()), Name: "op",
				ServiceName: fmt.Sprintf("svc-%d", service),
				StartTime:   start, EndTime: start.Add(5 * time.Millisecond), StatusCode: spans_core.StatusCodeOK,
			}
			if service == 3 && kind[traceID] == "error" {
				span.StatusCode = spans_core.StatusCodeError
			}
			if service == 4 && kind[traceID] == "slow" {
				span.EndTime = start.Add(2 * time.Second)
			}
			batch = append(batch, span)
		}
		require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: batch}))
		_, err := ingester.FlushAll()
		require.NoError(t, err)
	}

	compactor, err := spans_compactor.NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	sampling := spans_core.SpanSampling{Rate: 0.2, SlowMs: 1000}
	compactUntilCold(t, compactor, projectID, sampling)

	counts := spansPerTrace(t, projectID)
	kept := 0
	for _, traceID := range traces {
		n := counts[traceID]
		require.Contains(t, []int{0, fanOut}, n, "trace %s (%s) is whole or gone", traceID, kind[traceID])
		if kind[traceID] != "plain" {
			require.Equal(t, fanOut, n, "%s traces are always kept", kind[traceID])
		} else if n > 0 {
			kept++
		}
	}
	plain := traceCount * 8 / 10
	require.InDelta(t, 0.2*float64(plain), kept, 0.08*float64(plain), "plain traces kept at about the rate")

	// Late spans for every trace merge into the same day afterwards and
	// follow the decision already made.
	var late []*spans_core.Span
	for i, traceID := range traces {
		start := day.Add(time.Duration(i)*time.Second + time.Second/2)
		late = append(late, &spans_core.Span{
			ID: uuid.New(), ProjectID: projectID, TraceID: traceID, SpanID: fmt.Sprintf("%016x", random.Uint64()),
			Name: "late", ServiceName: "svc-late", StartTime: start, EndTime: start.Add(time.Millisecond),
			StatusCode: spans_core.StatusCodeOK,
		})
	}
	require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: late}))
	_, err = ingester.FlushAll()
	require.NoError(t, err)
	compactUntilCold(t, compactor, projectID, sampling)

	after := spansPerTrace(t, projectID)
	for _, traceID := range traces {
		if counts[traceID] == 0 {
			require.Zero(t, after[traceID], "trace %s stays dropped", traceID)
		} else {
			require.Equal(t, fanOut+1, after[traceID], "trace %s keeps its late span", traceID)
		}
	}
}

// Without sampling (rate 1) every span stays.
func Test_TailSampling_RateOne_KeepsEverySpan(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	seedTinySegments(t, dataDir, projectID, 20, time.Now().UTC().AddDate(0, 0, -3))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	compactUntilCold(t, compactor, projectID, spans_core.SpanSampling{Rate: 1})
	total := 0
	for _, n := range spansPerTrace(t, projectID) {
		total += n
	}
	require.Equal(t, 20, total)
}

// A batch stored twice is sampled as if it were stored once, and its copies
// don't count as sampled out.
func Test_TailSampling_BatchStoredTwice_KeepsOneCopyAndCountsNoneAsSampled(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3).Add(9 * time.Hour)
	var batch []*spans_core.Span
	for i := range 20 {
		span := plainSpan(projectID, fmt.Sprintf("%032x", i+1), day.Add(time.Duration(i)*time.Second))
		if i < 5 {
			span.StatusCode = spans_core.StatusCodeError
		}
		batch = append(batch, span)
	}
	flushSpans(t, dataDir, projectID, batch...)
	flushSpans(t, dataDir, projectID, batch...)
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.NoError(t, (&segments.SegmentRepository{}).SetLevel(records, segments.LevelCompacted))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	before := testutil.ToFloat64(telemetry.SpansSampledOut)

	compactUntilCold(t, compactor, projectID, spans_core.SpanSampling{Rate: 0.000001})

	kept := spansPerTrace(t, projectID)
	require.Len(t, kept, 5, "the traces with an error")
	for traceID, spans := range kept {
		require.Equal(t, 1, spans, traceID)
	}
	require.Equal(t, 15.0, testutil.ToFloat64(telemetry.SpansSampledOut)-before)
}

// compactUntilCold runs compaction passes, with L0 files aged past
// promotion, until every file is cold (the day is over).
func compactUntilCold(
	t *testing.T, compactor *spans_compactor.SpanCompactor, projectID uuid.UUID, sampling spans_core.SpanSampling,
) {
	t.Helper()
	allCold := func() bool {
		records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "spans")
		require.NoError(t, err)
		for _, record := range records {
			if record.Level != segments.LevelCold {
				return false
			}
		}
		return true
	}
	for range 6 {
		test_utils.AgeSegments(t, projectID, "spans", 48*time.Hour)
		_, err := compactor.CompactSmallSegments(projectID, sampling)
		require.NoError(t, err)
		if allCold() {
			return
		}
	}
	require.True(t, allCold(), "everything ends cold")
}

// spansPerTrace counts the project's spans per trace in its segment files.
func spansPerTrace(t *testing.T, projectID uuid.UUID) map[string]int {
	t.Helper()
	records, err := (&segments.SegmentRepository{}).ListByProject(projectID, "spans")
	require.NoError(t, err)
	counts := map[string]int{}
	if len(records) == 0 {
		return counts
	}
	paths := make([]string, len(records))
	for i, record := range records {
		paths[i] = record.Path
	}
	from, args := segments.ParquetFilesExpr(paths)
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	rows, err := db.Query("SELECT trace_id, count(*) FROM "+from+" GROUP BY 1", args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var traceID string
		var n int
		require.NoError(t, rows.Scan(&traceID, &n))
		counts[traceID] = n
	}
	return counts
}

// flushSpans writes spans to one segment file.
func flushSpans(t *testing.T, dataDir string, projectID uuid.UUID, batch ...*spans_core.Span) {
	t.Helper()
	ingester, err := spans_ingester.NewSpanIngester(dataDir, segments.WithMaxRows(1_000_000))
	require.NoError(t, err)
	defer func() { _ = ingester.Close() }()
	require.NoError(t, ingester.StoreSpansBatch(map[uuid.UUID][]*spans_core.Span{projectID: batch}))
	_, err = ingester.FlushAll()
	require.NoError(t, err)
}

func plainSpan(projectID uuid.UUID, traceID string, start time.Time) *spans_core.Span {
	return &spans_core.Span{
		ID: uuid.New(), ProjectID: projectID, TraceID: traceID, SpanID: uuid.NewString()[:16],
		Name: "op", ServiceName: "svc", StartTime: start, EndTime: start.Add(time.Millisecond),
		StatusCode: spans_core.StatusCodeOK,
	}
}

// One damaged or lost file failed every sampled merge of its day for good.
// The day now merges without it, keeping whole the traces it may have held an
// error of.
func Test_CompactSmallSegments_ASampledDaysOtherFileIsUnreadable_MergesTheDayWithoutIt(t *testing.T) {
	// The uploader tests delete every uploaded row of the shared catalog.
	test_utils.AcquireExclusiveGlobalQueue(t, "spans-uploaded-queue")
	overwrite := func(at func(size int) int) func(*testing.T, *segments.ObjectStore, *segments.SegmentRecord) {
		return func(t *testing.T, _ *segments.ObjectStore, record *segments.SegmentRecord) {
			data, err := os.ReadFile(record.Path)
			require.NoError(t, err)
			for i := 4; i < at(len(data)); i++ {
				data[i] ^= 0xff
			}
			require.NoError(t, os.WriteFile(record.Path, data, 0o644))
		}
	}
	remotely := func(
		overwrite func(*testing.T, *segments.ObjectStore, *segments.SegmentRecord),
	) func(*testing.T, *segments.ObjectStore, *segments.SegmentRecord) {
		return func(t *testing.T, store *segments.ObjectStore, record *segments.SegmentRecord) {
			overwrite(t, store, record)
			require.NoError(t, store.Upload(context.Background(), record.ObjectKey, record.Path))
			require.NoError(t, os.Remove(record.Path))
		}
	}
	for _, tt := range []struct {
		name     string
		uploaded bool
		breakIt  func(t *testing.T, store *segments.ObjectStore, record *segments.SegmentRecord)
	}{
		{"damaged file", false, overwrite(func(size int) int { return size })},
		{"damaged data, intact footer", false, overwrite(func(size int) int { return size / 3 })},
		{"damaged object", true, remotely(overwrite(func(size int) int { return size }))},
		{"damaged object, intact footer", true, remotely(overwrite(func(size int) int { return size / 3 }))},
		{"gone without object storage", false,
			func(t *testing.T, _ *segments.ObjectStore, record *segments.SegmentRecord) {
				require.NoError(t, os.Remove(record.Path))
			}},
		{"gone from object storage", true,
			func(t *testing.T, store *segments.ObjectStore, record *segments.SegmentRecord) {
				require.NoError(t, os.Remove(record.Path))
				require.NoError(t, store.Delete(context.Background(), record.ObjectKey))
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			test_utils.UseIsolatedSegmentWriter(t)
			dataDir := t.TempDir()
			projectID := uuid.New()
			day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
			// The only error of "failed" is in the file that breaks.
			failed := plainSpan(projectID, "failed", day.Add(time.Hour))
			failed.StatusCode = spans_core.StatusCodeError
			flushSpans(t, dataDir, projectID, failed, plainSpan(projectID, "broken-only", day.Add(2*time.Hour)))
			repo := &segments.SegmentRepository{}
			broken, err := repo.ListByProject(projectID, "spans")
			require.NoError(t, err)
			require.Len(t, broken, 1)
			require.NoError(t, repo.SetLevel(broken, segments.LevelCold))
			// Its root starts before that file's time, as parents do.
			root := plainSpan(projectID, "failed", failed.StartTime.Add(-500*time.Millisecond))
			root.EndTime = failed.StartTime.Add(100 * time.Millisecond)
			ordinary := []*spans_core.Span{root, plainSpan(projectID, "failed", day.Add(5*time.Hour))}
			for i := range 50 {
				ordinary = append(ordinary, plainSpan(projectID, fmt.Sprintf("plain-%d", i), day.Add(10*time.Hour)))
			}
			flushSpans(t, dataDir, projectID, ordinary...)
			var store *segments.ObjectStore
			var opts []spans_compactor.Option
			if tt.uploaded {
				store, err = segments.NewObjectStore(context.Background(), "mem://")
				require.NoError(t, err)
				defer func() { _ = store.Close() }()
				_, err = spans_uploader.NewSpanUploader(store).UploadPending(context.Background(), 10)
				require.NoError(t, err)
				opts = append(opts, spans_compactor.WithObjectStore(store))
			}
			records, err := repo.ListByProject(projectID, "spans")
			require.NoError(t, err)
			require.Len(t, records, 2)
			for _, record := range records {
				if record.ID == broken[0].ID {
					tt.breakIt(t, store, record)
				} else {
					require.NoError(t, repo.SetLevel([]*segments.SegmentRecord{record}, segments.LevelCompacted))
				}
			}
			compactor, err := spans_compactor.NewSpanCompactor(dataDir, opts...)
			require.NoError(t, err)
			defer func() { _ = compactor.Close() }()

			result, err := compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 1e-6, SlowMs: 1000})

			require.NoError(t, err)
			require.Equal(t, 1, result.MergedGroups)
			require.NoError(t, repo.DeleteRecords(broken))
			require.Equal(t, map[string]int{"failed": 2}, spansPerTrace(t, projectID),
				"the trace running in the broken file's time stays whole, the others are sampled")
		})
	}
}

// A sampled day downloaded whole filled a worker's volume.
func Test_CompactSmallSegments_ASampledDaysOtherFileIsRemote_ListsItsTracesOnly(t *testing.T) {
	// The uploader tests delete every uploaded row of the shared catalog.
	test_utils.AcquireExclusiveGlobalQueue(t, "spans-uploaded-queue")
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	failed := plainSpan(projectID, "failed", day.Add(time.Hour))
	failed.StatusCode = spans_core.StatusCodeError
	flushSpans(t, dataDir, projectID, failed)
	repo := &segments.SegmentRepository{}
	other, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, other, 1)
	require.NoError(t, repo.SetLevel(other, segments.LevelCold))
	flushSpans(t, dataDir, projectID,
		plainSpan(projectID, "failed", day.Add(5*time.Hour)), plainSpan(projectID, "plain", day.Add(6*time.Hour)))
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = spans_uploader.NewSpanUploader(store).UploadPending(context.Background(), 10)
	require.NoError(t, err)
	records, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, records, 2)
	for _, record := range records {
		if record.ID != other[0].ID {
			require.NoError(t, repo.SetLevel([]*segments.SegmentRecord{record}, segments.LevelCompacted))
		}
	}
	require.NoError(t, os.Remove(other[0].Path))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir, spans_compactor.WithObjectStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	result, err := compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 1e-6})

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.NoFileExists(t, other[0].Path)
	left, err := filepath.Glob(filepath.Join(dataDir, "kept_traces", projectID.String(), "*"))
	require.NoError(t, err)
	require.Len(t, left, 1, "only the list of its traces stays, for the day's next merge")
	require.NoError(t, repo.DeleteRecords(other))
	require.Equal(t, map[string]int{"failed": 1}, spansPerTrace(t, projectID), "its error keeps the trace")
}

// A crash of the node can leave a list empty, which failed every retry.
func Test_CompactSmallSegments_ATraceListIsDamaged_MakesItAgain(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	failed := plainSpan(projectID, "failed", day.Add(time.Hour))
	failed.StatusCode = spans_core.StatusCodeError
	flushSpans(t, dataDir, projectID, failed)
	repo := &segments.SegmentRepository{}
	other, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.NoError(t, repo.SetLevel(other, segments.LevelCold))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	merge := func(at time.Duration) (*spans_compactor.CompactionResult, error) {
		flushSpans(t, dataDir, projectID, plainSpan(projectID, "failed", day.Add(at)))
		records, err := repo.ListByProject(projectID, "spans")
		require.NoError(t, err)
		for _, record := range records {
			if record.Level != segments.LevelCold {
				require.NoError(t, repo.SetLevel([]*segments.SegmentRecord{record}, segments.LevelCompacted))
			}
		}
		return compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 1e-6})
	}
	_, err = merge(5 * time.Hour)
	require.NoError(t, err)
	lists, err := filepath.Glob(filepath.Join(dataDir, "kept_traces", projectID.String(), "*.parquet"))
	require.NoError(t, err)
	require.Len(t, lists, 1)
	require.NoError(t, os.Truncate(lists[0], 0))

	_, err = merge(6 * time.Hour)
	require.Error(t, err)
	result, err := compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 1e-6})

	require.NoError(t, err)
	require.Equal(t, 1, result.MergedGroups)
	require.Equal(t, map[string]int{"failed": 3}, spansPerTrace(t, projectID))
}

// restoringPublisher restores a file once a merge is uploaded.
type restoringPublisher struct {
	path string
	data []byte
}

func (p restoringPublisher) Publish(context.Context, *segments.SegmentRecord) error {
	return os.WriteFile(p.path, p.data, 0o644)
}

func (p restoringPublisher) Published(*segments.SegmentRecord) error { return nil }

// A file that couldn't be read for one merge of a pass may be readable for its
// own: leaving it out there too would drop the errors only it holds.
func Test_CompactSmallSegments_AFileIsUnreadableForAnotherMergeOnly_KeepsItsOwnErrors(t *testing.T) {
	dataDir := t.TempDir()
	projectID := uuid.New()
	day := time.Now().UTC().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	flushSpans(t, dataDir, projectID, plainSpan(projectID, "plain", day.Add(time.Hour)))
	failed := plainSpan(projectID, "failed", day.Add(5*time.Hour))
	failed.StatusCode = spans_core.StatusCodeError
	flushSpans(t, dataDir, projectID, failed)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.NoError(t, repo.SetLevel(records, segments.LevelCompacted))
	// Retried groups merge first, apart from the others.
	require.NoError(t, storage.GetDb().Exec("UPDATE stream_segments SET compaction_attempts = ? WHERE id = ?",
		segments.MaxCompactionAttempts, records[0].ID).Error)
	data, err := os.ReadFile(records[1].Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(records[1].Path, []byte("not parquet"), 0o644))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	compactor.SetPublisher(restoringPublisher{records[1].Path, data})

	result, err := compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 1e-6})

	require.NoError(t, err)
	require.Equal(t, 2, result.MergedGroups)
	require.Equal(t, map[string]int{"failed": 1}, spansPerTrace(t, projectID))
}

// A file that can't be fetched right now may be back soon: its day waits, and
// that says nothing about the group being merged.
func Test_CompactSmallSegments_ASampledDaysOtherFileCannotBeFetched_IsAnOutageForTheGroup(t *testing.T) {
	// The uploader tests delete every uploaded row of the shared catalog.
	test_utils.AcquireExclusiveGlobalQueue(t, "spans-uploaded-queue")
	test_utils.UseIsolatedSegmentWriter(t)
	dataDir := t.TempDir()
	projectID := uuid.New()
	dayOne := time.Now().UTC().AddDate(0, 0, -4).Truncate(24 * time.Hour).Add(time.Hour)
	seedTinySegments(t, dataDir, projectID, 3, dayOne)
	seedTinySegments(t, dataDir, projectID, 2, dayOne.AddDate(0, 0, 1))
	store, err := segments.NewObjectStore(context.Background(), "mem://")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, err = spans_uploader.NewSpanUploader(store).UploadPending(context.Background(), 10)
	require.NoError(t, err)
	repo := &segments.SegmentRepository{}
	records, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, records, 5)
	lost, group := records[0], records[1:3]
	require.NoError(t, repo.SetLevel([]*segments.SegmentRecord{lost}, segments.LevelCold))
	require.NoError(t, repo.SetLevel(records[1:], segments.LevelCompacted))
	for range segments.MaxCompactionAttempts {
		require.NoError(t, repo.RecordCompactionAttempt(group))
	}
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE stream_segments SET compaction_retry_at = NULL WHERE project_id = ?", projectID).Error)
	require.NoError(t, os.WriteFile(lost.Path, []byte("not parquet"), 0o644))
	require.NoError(t, store.Upload(context.Background(), lost.ObjectKey, lost.Path))
	require.NoError(t, os.Remove(lost.Path))
	require.NoError(t, os.MkdirAll(filepath.Join(lost.Path+".tmp", "in the way"), 0o755))
	compactor, err := spans_compactor.NewSpanCompactor(dataDir, spans_compactor.WithObjectStore(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })

	result, err := compactor.CompactSmallSegments(projectID, spans_core.SpanSampling{Rate: 0.5})

	require.Error(t, err)
	require.Equal(t, 1, result.MergedGroups, "the other day still merges")
	after, err := repo.ListByProject(projectID, "spans")
	require.NoError(t, err)
	require.Len(t, after, 4)
	require.Zero(t, after[0].CompactionAttempts)
	for _, record := range after[1:3] {
		require.Equal(t, segments.MaxCompactionAttempts, record.CompactionAttempts)
		require.NotNil(t, record.CompactionRetryAt)
		require.WithinDuration(t, time.Now().Add(time.Hour), *record.CompactionRetryAt, time.Minute)
	}
}
