package metrics_promql

import (
	"math"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/tsdb/chunks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Selected samples reach the engine as columns: a few allocations per
// series, where a list of chunks.Sample boxed every sample (one allocation
// each).
func Test_SampleSeries_IteratesWithoutAnAllocationPerSample(t *testing.T) {
	const n = 10_000
	start := time.UnixMilli(1_800_000_000_000).UTC()
	samples := make([]metrics_core.SampleDTO, n)
	for i := range samples {
		samples[i] = metrics_core.SampleDTO{Timestamp: start.Add(time.Duration(i) * 15 * time.Second), Value: float64(i)}
	}
	lset := labels.FromStrings("__name__", "up", "job", "api")
	walk := func(series storage.Series) float64 {
		var sum float64
		it := series.Iterator(nil)
		for it.Next() == chunkenc.ValFloat {
			_, f := it.At()
			sum += f
		}
		return sum
	}

	columns := testing.AllocsPerRun(5, func() { walk(newSampleSeries(lset, samples)) })
	boxed := testing.AllocsPerRun(5, func() {
		list := make([]chunks.Sample, len(samples))
		for i, sample := range samples {
			list[i] = boxedSample{t: sample.Timestamp.UnixMilli(), f: sample.Value}
		}
		walk(storage.NewListSeries(lset, list))
	})
	t.Logf("allocations for %d samples: columns %.0f, boxed list %.0f", n, columns, boxed)

	assert.LessOrEqual(t, columns, 4.0)
	assert.Greater(t, boxed, float64(n))
	assert.Equal(t, float64(n*(n-1)/2), walk(newSampleSeries(lset, samples)))
}

// Seek follows chunkenc.Iterator: no-op when the current sample qualifies,
// else the first sample at or after t, exhausted past the end; step series
// place their values at start + i*step.
func Test_ColumnIterator_SeekAndNext_FollowTheIteratorContract(t *testing.T) {
	series := newStepSeries(labels.EmptyLabels(), 1000, 100, []float64{1, 2, 3, 4, math.Inf(1)})
	it := series.Iterator(nil)

	require.Equal(t, chunkenc.ValFloat, it.Seek(1150))
	tm, f := it.At()
	assert.Equal(t, int64(1200), tm)
	assert.Equal(t, 3.0, f)
	require.Equal(t, chunkenc.ValFloat, it.Seek(900), "already past t: stays")
	assert.Equal(t, int64(1200), it.AtT())
	require.Equal(t, chunkenc.ValFloat, it.Next())
	assert.Equal(t, int64(1300), it.AtT())
	require.Equal(t, chunkenc.ValNone, it.Seek(5000))
	require.Equal(t, chunkenc.ValNone, it.Next())

	reused := newSampleSeries(labels.EmptyLabels(), []metrics_core.SampleDTO{
		{Timestamp: time.UnixMilli(10), Value: 7},
	}).Iterator(it)
	require.Same(t, it, reused)
	require.Equal(t, chunkenc.ValFloat, reused.Next())
	tm, f = reused.At()
	assert.Equal(t, int64(10), tm)
	assert.Equal(t, 7.0, f)
	require.Equal(t, chunkenc.ValNone, reused.Next())

	empty := newSampleSeries(labels.EmptyLabels(), nil).Iterator(nil)
	require.Equal(t, chunkenc.ValNone, empty.Seek(0))
	require.Equal(t, chunkenc.ValNone, empty.Next())
}

// boxedSample is how samples reached the engine before: a chunks.Sample
// per sample.
type boxedSample struct {
	t int64
	f float64
}

func (s boxedSample) T() int64                      { return s.t }
func (s boxedSample) ST() int64                     { return 0 }
func (s boxedSample) F() float64                    { return s.f }
func (s boxedSample) H() *histogram.Histogram       { return nil }
func (s boxedSample) FH() *histogram.FloatHistogram { return nil }
func (s boxedSample) Type() chunkenc.ValueType      { return chunkenc.ValFloat }
func (s boxedSample) Copy() chunks.Sample           { return s }
