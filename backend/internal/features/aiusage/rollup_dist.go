package aiusage

import (
	"fmt"
	"math"
	"slices"
	"sort"
)

// A dist holds the values a percentile is read from, so hours can be
// merged: the values themselves while a stored row has at most
// distExactMax of them (percentiles then match quantile_cont exactly), else
// a log-bucketed sketch (DDSketch) whose percentiles are within
// distRelativeError of the exact ones.
const (
	distExactMax      = 1024
	distRelativeError = 0.005
)

var (
	distGamma    = (1 + distRelativeError) / (1 - distRelativeError)
	distLogGamma = math.Log(distGamma)
)

type dist struct {
	// Values while exact; sorted unless unsorted.
	Values   []float64 `json:"v,omitempty"`
	unsorted bool
	// Sketched: Buckets (sketch index to count) and Zero (values <= 0) hold the values instead.
	Sketched bool            `json:"s,omitempty"`
	Buckets  map[int32]int64 `json:"b,omitempty"`
	Zero     int64           `json:"z,omitempty"`
}

// distColumns are the four SQL aggregates distFromRow reads: x's sorted
// values while there are at most distExactMax, its sketch buckets and
// counts, and how many are <= 0. filter is a predicate ("true" for all).
func distColumns(x, filter string) string {
	index := fmt.Sprintf("CASE WHEN %s > 0 THEN ceil(ln(%s) / %.17g)::INTEGER END", x, x, distLogGamma)
	return fmt.Sprintf(`CASE WHEN count(%[1]s) FILTER (WHERE %[2]s) <= %[3]d
		THEN list(%[1]s ORDER BY %[1]s) FILTER (WHERE %[2]s AND %[1]s IS NOT NULL) END,
	map_keys(histogram(%[4]s) FILTER (WHERE %[2]s)),
	map_values(histogram(%[4]s) FILTER (WHERE %[2]s)),
	count(*) FILTER (WHERE %[2]s AND %[1]s <= 0)`, x, filter, distExactMax, index)
}

// distFromRow reads distColumns' four values.
func distFromRow(values, keys, counts, zero any) *dist {
	if list, ok := values.([]any); ok {
		d := &dist{Values: make([]float64, 0, len(list))}
		for _, v := range list {
			d.Values = append(d.Values, toFloat(v))
		}
		return d
	}
	d := &dist{Sketched: true, Buckets: map[int32]int64{}, Zero: toInt(zero)}
	keyList, _ := keys.([]any)
	countList, _ := counts.([]any)
	for i := range min(len(keyList), len(countList)) {
		d.Buckets[int32(toInt(keyList[i]))] += toInt(countList[i])
	}
	return d
}

func (d *dist) empty() bool {
	return d == nil || (len(d.Values) == 0 && len(d.Buckets) == 0 && d.Zero == 0)
}

// merge adds other's values; the result stays exact only when both are.
func (d *dist) merge(other *dist) {
	if other.empty() {
		return
	}
	if d.empty() {
		// No values yet: take other's form, so an empty sketch doesn't make exact values approximate.
		d.Sketched, d.Buckets, d.Zero = false, nil, 0
	}
	if !d.Sketched && !other.Sketched {
		// Sorted once, when read.
		d.Values = append(d.Values, other.Values...)
		d.unsorted = true
		return
	}
	d.sketch()
	if !other.Sketched {
		for _, v := range other.Values {
			d.add(v, 1)
		}
		return
	}
	for index, count := range other.Buckets {
		d.Buckets[index] += count
	}
	d.Zero += other.Zero
}

// sketch turns exact values into buckets.
func (d *dist) sketch() {
	if d.Sketched {
		return
	}
	values := d.Values
	d.Values, d.Sketched, d.Buckets = nil, true, map[int32]int64{}
	for _, v := range values {
		d.add(v, 1)
	}
}

func (d *dist) add(v float64, count int64) {
	if v <= 0 {
		d.Zero += count
		return
	}
	d.Buckets[int32(math.Ceil(math.Log(v)/distLogGamma))] += count
}

// compact is d as stored: a sketch once it holds more than distExactMax values.
func (d *dist) compact() *dist {
	if d.empty() {
		return nil
	}
	if !d.Sketched && len(d.Values) > distExactMax {
		d.sketch()
	}
	d.sort()
	return d
}

// quantile is quantile_cont(x, q): 0 when there are no values.
func (d *dist) quantile(q float64) float64 {
	if d.empty() {
		return 0
	}
	if !d.Sketched {
		d.sort()
		return interpolate(len(d.Values), q, func(i int) float64 { return d.Values[i] })
	}
	type bucket struct {
		value float64
		count int64
	}
	buckets := make([]bucket, 0, len(d.Buckets)+1)
	total := d.Zero
	if d.Zero > 0 {
		buckets = append(buckets, bucket{0, d.Zero})
	}
	indexes := make([]int32, 0, len(d.Buckets))
	for index, count := range d.Buckets {
		if count > 0 {
			indexes = append(indexes, index)
			total += count
		}
	}
	slices.Sort(indexes)
	for _, index := range indexes {
		buckets = append(buckets, bucket{2 * math.Pow(distGamma, float64(index)) / (distGamma + 1), d.Buckets[index]})
	}
	if total == 0 {
		return 0
	}
	at := func(rank int) float64 {
		var seen int64
		for _, b := range buckets {
			seen += b.count
			if int64(rank) < seen {
				return b.value
			}
		}
		return buckets[len(buckets)-1].value
	}
	return interpolate(int(total), q, at)
}

// interpolate is DuckDB's quantile_cont over n sorted values read by at.
func interpolate(n int, q float64, at func(int) float64) float64 {
	rank := float64(n-1) * q
	lo, hi := math.Floor(rank), math.Ceil(rank)
	if lo == hi {
		return at(int(lo))
	}
	low, high := at(int(lo)), at(int(hi))
	return low + (high-low)*(rank-lo)
}

func (d *dist) sort() {
	if d.unsorted {
		sort.Float64s(d.Values)
		d.unsorted = false
	}
}
