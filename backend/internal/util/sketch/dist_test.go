package sketch

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var spec = NewDistSpec(1024, 0.005)

func Test_DistQuantile_WhileExact_IsQuantileCont(t *testing.T) {
	a, b := &Dist{Values: []float64{20, 60}}, &Dist{Values: []float64{40, 80}}
	spec.Merge(a, b)

	assert.InDelta(t, 77, spec.Quantile(a, 0.95), 1e-9, "DuckDB's quantile_cont([20,40,60,80], 0.95)")
	assert.Equal(t, []float64{20, 40, 60, 80}, a.Values)
	assert.InDelta(t, 50, spec.Quantile(a, 0.5), 1e-9)
	assert.Zero(t, spec.Quantile(nil, 0.5), "no values: 0, as coalesce(quantile_cont(...), 0)")
}

func Test_DistQuantile_OnceSketched_IsWithinTheRelativeError(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	var values []float64
	merged := &Dist{}
	for hour := range 24 {
		part := &Dist{}
		for range 2000 {
			v := math.Exp(random.Float64()*12) * float64(hour+1) / 10
			values = append(values, v)
			part.Values = append(part.Values, v)
		}
		sort.Float64s(part.Values)
		spec.Merge(merged, roundTrip(t, spec.Compact(part)))
	}
	sort.Float64s(values)
	exact := &Dist{Values: values}

	require.True(t, merged.Sketched, "more than the spec's maximum values are stored as a sketch")
	for _, q := range []float64{0.5, 0.95, 0.99} {
		want := spec.Quantile(exact, q)
		assert.InEpsilon(t, want, spec.Quantile(merged, q), 2*spec.relativeError, "q=%v", q)
	}
}

func Test_DistMerge_IntoAnEmptySketch_StaysExact(t *testing.T) {
	empty := DistFromRow(nil, []any{}, []any{}, int64(0))
	spec.Merge(empty, &Dist{Values: []float64{3, 1, 2}})

	assert.False(t, empty.Sketched)
	assert.InDelta(t, 2, spec.Quantile(empty, 0.5), 1e-9)
}

func Test_DistMerge_OfExactAndSketched_IsSketched(t *testing.T) {
	sketched := &Dist{Values: []float64{0, 5, 10}}
	spec.sketch(sketched)
	exact := &Dist{Values: []float64{1000}}

	spec.Merge(exact, sketched)

	assert.True(t, exact.Sketched)
	assert.Equal(t, int64(1), exact.Zero)
	assert.InEpsilon(t, 1000, spec.Quantile(exact, 1), spec.relativeError)
}

func roundTrip(t *testing.T, d *Dist) *Dist {
	t.Helper()
	data, err := json.Marshal(d)
	require.NoError(t, err)
	var decoded Dist
	require.NoError(t, json.Unmarshal(data, &decoded))
	return &decoded
}

func Test_DistBinary_ExactAndSketched_RoundTrips(t *testing.T) {
	coarse := NewDistSpec(3, 0.02)
	for _, values := range [][]float64{{1}, {0, 250, 600000}, {0, 0, 1, 7, 7, 2500, 600000, 0.25}} {
		d := coarse.Compact(&Dist{Values: append([]float64{}, values...), unsorted: true})
		data := d.AppendBinary(nil)
		parsed, err := ParseDist(data)
		require.NoError(t, err)
		assert.Equal(t, len(values) > 3, parsed.Sketched)
		for _, q := range []float64{0, 0.5, 0.75, 1} {
			assert.InDelta(t, coarse.Quantile(d, q), coarse.Quantile(parsed, q), 1e-9)
		}
	}

	empty, err := ParseDist((*Dist)(nil).AppendBinary(nil))
	require.NoError(t, err)
	assert.True(t, empty.Empty())
}

func Test_ParseDist_OfDamagedBytes_IsAnError(t *testing.T) {
	for _, data := range [][]byte{{'x'}, {'e', 1, 2}, {'s'}, {'s', 0, 2}, {'s', 0xff}} {
		_, err := ParseDist(data)
		assert.ErrorIs(t, err, ErrMalformed, "%v", data)
	}
}
