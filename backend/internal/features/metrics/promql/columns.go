package metrics_promql

import (
	"sort"

	metrics_core "obzly/internal/features/metrics/core"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

// columnSeries is one series' float samples as a value column and either a
// timestamp column or a fixed step from startMs (pushed-down results). The
// engine iterates them in place: storage.NewListSeries holds every sample
// boxed in a chunks.Sample interface, an allocation per sample.
type columnSeries struct {
	labels          labels.Labels
	ts              []int64
	fs              []float64
	startMs, stepMs int64
}

// columnIterator walks a columnSeries; i is -1 before the first Next.
type columnIterator struct {
	series *columnSeries
	i      int
}

// newSampleSeries is series as columns, its samples ascending by time.
func newSampleSeries(lset labels.Labels, samples []metrics_core.SampleDTO) *columnSeries {
	ts := make([]int64, len(samples))
	fs := make([]float64, len(samples))
	for i, sample := range samples {
		ts[i], fs[i] = sample.Timestamp.UnixMilli(), sample.Value
	}
	return &columnSeries{labels: lset, ts: ts, fs: fs}
}

// newStepSeries is fs at startMs, startMs + stepMs, ...
func newStepSeries(lset labels.Labels, startMs, stepMs int64, fs []float64) *columnSeries {
	return &columnSeries{labels: lset, fs: fs, startMs: startMs, stepMs: stepMs}
}

func (s *columnSeries) Labels() labels.Labels { return s.labels }

func (s *columnSeries) Iterator(reuse chunkenc.Iterator) chunkenc.Iterator {
	if it, ok := reuse.(*columnIterator); ok {
		it.series, it.i = s, -1
		return it
	}
	return &columnIterator{series: s, i: -1}
}

func (s *columnSeries) timeAt(i int) int64 {
	if s.ts != nil {
		return s.ts[i]
	}
	return s.startMs + int64(i)*s.stepMs
}

func (it *columnIterator) Next() chunkenc.ValueType {
	if it.i+1 >= len(it.series.fs) {
		it.i = len(it.series.fs)
		return chunkenc.ValNone
	}
	it.i++
	return chunkenc.ValFloat
}

// Seek is chunkenc.Iterator's, not io.Seeker's.
//
//nolint:govet // stdmethods expects io.Seeker's signature.
func (it *columnIterator) Seek(t int64) chunkenc.ValueType {
	n := len(it.series.fs)
	if it.i < 0 {
		it.i = 0
	}
	if it.i >= n {
		return chunkenc.ValNone
	}
	if it.series.timeAt(it.i) >= t {
		return chunkenc.ValFloat
	}
	from := it.i
	it.i = from + sort.Search(n-from, func(k int) bool { return it.series.timeAt(from+k) >= t })
	if it.i >= n {
		return chunkenc.ValNone
	}
	return chunkenc.ValFloat
}

func (it *columnIterator) At() (int64, float64) {
	return it.series.timeAt(it.i), it.series.fs[it.i]
}

func (it *columnIterator) AtHistogram(*histogram.Histogram) (int64, *histogram.Histogram) {
	return it.series.timeAt(it.i), nil
}

func (it *columnIterator) AtFloatHistogram(*histogram.FloatHistogram) (int64, *histogram.FloatHistogram) {
	return it.series.timeAt(it.i), nil
}

func (it *columnIterator) AtT() int64 { return it.series.timeAt(it.i) }

// AtST is 0 ("not set"): start timestamps aren't stored.
func (it *columnIterator) AtST() int64 { return 0 }

func (it *columnIterator) Err() error { return nil }
