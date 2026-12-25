package aiusage

import (
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// time_bucket counts from 2000-01-03 UTC; these are DuckDB's answers.
func Test_BucketStart_IsTimeBucketsBucket(t *testing.T) {
	at := time.Date(2026, 12, 20, 4, 30, 0, 0, time.UTC).UnixMilli()

	assert.Equal(t, time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC).UnixMilli(), bucketStart(at, 10800))
	assert.Equal(t, time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC).UnixMilli(), bucketStart(at, 172800))
	assert.Equal(t, time.Date(2026, 12, 20, 4, 30, 0, 0, time.UTC).UnixMilli(), bucketStart(at, 300))
}

func Test_PrintMatches_OnlyWhileTheHoursSegmentsAreTheBuildsOwn(t *testing.T) {
	uploaded := time.Now().UTC()
	kept := &segments.SegmentRecord{ID: uuid.New(), UploadedAt: &uploaded}
	pending := &segments.SegmentRecord{ID: uuid.New()}
	print := printOf([]*segments.SegmentRecord{kept, pending})

	assert.True(t, printMatches(print, []*segments.SegmentRecord{pending, kept}))
	assert.False(t, printMatches(print, []*segments.SegmentRecord{kept, pending, {ID: uuid.New()}}), "late rows")
	assert.False(t, printMatches(print, []*segments.SegmentRecord{kept}), "a segment left (merged or retired)")
	nowUploaded := &segments.SegmentRecord{ID: pending.ID, UploadedAt: &uploaded}
	assert.False(t, printMatches(print, []*segments.SegmentRecord{kept, nowUploaded}),
		"uploaded since: the build may not have read it")
}

func Test_SegmentsByHour_MapsEachSegmentToTheHoursItHoldsRowsOf(t *testing.T) {
	hour := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	spanning := &segments.SegmentRecord{ID: uuid.New(), MinTime: hour.Add(-30 * time.Minute),
		MaxTime: hour.Add(time.Hour)}
	inside := &segments.SegmentRecord{ID: uuid.New(), MinTime: hour.Add(5 * time.Minute),
		MaxTime: hour.Add(10 * time.Minute)}

	byHour := segmentsByHour([]*segments.SegmentRecord{spanning, inside}, hour, hour.Add(3*time.Hour))

	assert.ElementsMatch(t, []*segments.SegmentRecord{spanning, inside}, byHour[hour])
	assert.Equal(t, []*segments.SegmentRecord{spanning}, byHour[hour.Add(time.Hour)],
		"a row exactly on the hour is the next hour's")
	assert.Empty(t, byHour[hour.Add(2*time.Hour)])
}

func Test_WholeHours_AreTheHoursInsideTheRange(t *testing.T) {
	hour := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	first, end := wholeHours(hour.Add(time.Minute), hour.Add(3*time.Hour+time.Minute))
	assert.Equal(t, hour.Add(time.Hour), first)
	assert.Equal(t, hour.Add(3*time.Hour), end)

	first, end = wholeHours(hour, hour.Add(time.Hour))
	assert.Equal(t, hour, first)
	assert.Equal(t, hour.Add(time.Hour), end)
}
