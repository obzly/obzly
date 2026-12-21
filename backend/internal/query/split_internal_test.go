package query

import (
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func Test_SplitRuns_CutsByPlannedBytesInOrder(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var records []*segments.SegmentRecord
	for i := range 10 {
		records = append(records, &segments.SegmentRecord{
			ID: uuid.New(), SizeBytes: 30 << 20,
			MinTime: start.Add(time.Duration(i) * time.Minute), MaxTime: start.Add(time.Duration(i+1) * time.Minute),
		})
	}

	runs := splitRuns(records, 100<<20)

	require.Len(t, runs, 4, "three 30 MB segments fit 100 MB, a fourth doesn't")
	var joined []*segments.SegmentRecord
	for _, run := range runs {
		var bytes int64
		for _, record := range run {
			bytes += record.SizeBytes
		}
		require.LessOrEqual(t, bytes, int64(100<<20))
		joined = append(joined, run...)
	}
	require.Equal(t, records, joined, "every segment once, in order")
}

// Small segments spread over a week still split by time once a run holds an
// eighth of the bound, so a bucketed fragment returns fewer buckets.
func Test_SplitRuns_LongSpanPastAnEighthOfTheBound_IsCut(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var records []*segments.SegmentRecord
	for i := range 7 * 24 {
		records = append(records, &segments.SegmentRecord{
			ID: uuid.New(), SizeBytes: 40 << 20,
			MinTime: start.Add(time.Duration(i) * time.Hour), MaxTime: start.Add(time.Duration(i+1) * time.Hour),
		})
	}

	runs := splitRuns(records, 1<<30)

	require.Len(t, runs, 7*24/6, "6 hours (240 MB) each, though 1 GiB would fit")
	for _, run := range runs {
		require.LessOrEqual(t, run[len(run)-1].MaxTime.Sub(run[0].MinTime), maxFragmentSpan)
	}
	require.Len(t, splitRuns(records[:3], 1<<30), 1, "a little data is one fragment, however long")
	require.Len(t, splitRuns(records, 0), 1, "no bound")
}
