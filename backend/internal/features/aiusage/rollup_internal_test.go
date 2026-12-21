package aiusage

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"sort"
	"testing"
	"time"

	"obzly/internal/storage/segments"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_DistQuantile_WhileExact_IsQuantileCont(t *testing.T) {
	a, b := &dist{Values: []float64{20, 60}}, &dist{Values: []float64{40, 80}}
	a.merge(b)

	assert.InDelta(t, 77, a.quantile(0.95), 1e-9, "DuckDB's quantile_cont([20,40,60,80], 0.95)")
	assert.Equal(t, []float64{20, 40, 60, 80}, a.Values)
	assert.InDelta(t, 50, a.quantile(0.5), 1e-9)
	assert.Zero(t, (*dist)(nil).quantile(0.5), "no values: 0, as coalesce(quantile_cont(...), 0)")
}

func Test_DistQuantile_OnceSketched_IsWithinTheRelativeError(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	var values []float64
	merged := &dist{}
	for hour := range 24 {
		part := &dist{}
		for range 2000 {
			v := math.Exp(random.Float64()*12) * float64(hour+1) / 10
			values = append(values, v)
			part.Values = append(part.Values, v)
		}
		sort.Float64s(part.Values)
		merged.merge(roundTrip(t, part.compact()))
	}
	sort.Float64s(values)
	exact := &dist{Values: values}

	require.True(t, merged.Sketched, "more than distExactMax values are stored as a sketch")
	for _, q := range []float64{0.5, 0.95, 0.99} {
		want := exact.quantile(q)
		assert.InEpsilon(t, want, merged.quantile(q), 2*distRelativeError, "q=%v", q)
	}
}

func Test_DistMerge_IntoAnEmptySketch_StaysExact(t *testing.T) {
	empty := distFromRow(nil, []any{}, []any{}, int64(0))
	empty.merge(&dist{Values: []float64{3, 1, 2}})

	assert.False(t, empty.Sketched)
	assert.InDelta(t, 2, empty.quantile(0.5), 1e-9)
}

func Test_DistMerge_OfExactAndSketched_IsSketched(t *testing.T) {
	sketched := &dist{Values: []float64{0, 5, 10}}
	sketched.sketch()
	exact := &dist{Values: []float64{1000}}

	exact.merge(sketched)

	assert.True(t, exact.Sketched)
	assert.Equal(t, int64(1), exact.Zero)
	assert.InEpsilon(t, 1000, exact.quantile(1), distRelativeError)
}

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

func roundTrip(t *testing.T, d *dist) *dist {
	t.Helper()
	data, err := json.Marshal(d)
	require.NoError(t, err)
	var decoded dist
	require.NoError(t, json.Unmarshal(data, &decoded))
	return &decoded
}
