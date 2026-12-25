// Package sketch holds the mergeable summaries rollups store: Dist for
// percentiles and HLL for distinct counts.
package sketch

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
)

const (
	distExact    = 'e'
	distSketched = 's'
)

// ErrMalformed: stored bytes aren't a sketch (of the wanted precision).
var ErrMalformed = errors.New("malformed sketch")

// Dist holds the values a percentile is read from, so hours can be merged:
// the values themselves while there are few (percentiles then match
// quantile_cont exactly), else a log-bucketed sketch (DDSketch). A DistSpec
// says how many are few and how exact the sketch is; Dists only merge under
// the spec they were built with.
type Dist struct {
	// Values while exact; sorted unless unsorted.
	Values   []float64 `json:"v,omitempty"`
	unsorted bool
	// Sketched: Buckets (sketch index to count) and Zero (values <= 0) hold the values instead.
	Sketched bool            `json:"s,omitempty"`
	Buckets  map[int32]int64 `json:"b,omitempty"`
	Zero     int64           `json:"z,omitempty"`
}

// DistSpec is one use's trade of size against precision.
type DistSpec struct {
	exactMax      int
	relativeError float64
	gamma         float64
	logGamma      float64
}

// NewDistSpec stores at most exactMax values exactly; percentiles of more
// are within relativeError of the exact ones.
func NewDistSpec(exactMax int, relativeError float64) *DistSpec {
	gamma := (1 + relativeError) / (1 - relativeError)
	return &DistSpec{exactMax: exactMax, relativeError: relativeError, gamma: gamma, logGamma: math.Log(gamma)}
}

// Columns are the four SQL aggregates DistFromRow reads: x's sorted values
// while there are at most the spec's exact maximum, its sketch buckets and
// counts, and how many are <= 0. filter is a predicate ("true" for all).
func (s *DistSpec) Columns(x, filter string) string {
	index := fmt.Sprintf("CASE WHEN %s > 0 THEN ceil(ln(%s) / %.17g)::INTEGER END", x, x, s.logGamma)
	return fmt.Sprintf(`CASE WHEN count(%[1]s) FILTER (WHERE %[2]s) <= %[3]d
		THEN list(%[1]s ORDER BY %[1]s) FILTER (WHERE %[2]s AND %[1]s IS NOT NULL) END,
	map_keys(histogram(%[4]s) FILTER (WHERE %[2]s)),
	map_values(histogram(%[4]s) FILTER (WHERE %[2]s)),
	count(*) FILTER (WHERE %[2]s AND %[1]s <= 0)`, x, filter, s.exactMax, index)
}

// DistFromRow reads DistSpec.Columns' four values.
func DistFromRow(values, keys, counts, zero any) *Dist {
	if list, ok := values.([]any); ok {
		d := &Dist{Values: make([]float64, 0, len(list))}
		for _, v := range list {
			d.Values = append(d.Values, toFloat(v))
		}
		return d
	}
	d := &Dist{Sketched: true, Buckets: map[int32]int64{}, Zero: toInt(zero)}
	keyList, _ := keys.([]any)
	countList, _ := counts.([]any)
	for i := range min(len(keyList), len(countList)) {
		d.Buckets[int32(toInt(keyList[i]))] += toInt(countList[i])
	}
	return d
}

func (d *Dist) Empty() bool {
	return d == nil || (len(d.Values) == 0 && len(d.Buckets) == 0 && d.Zero == 0)
}

// Merge adds other's values to into (nil: a new Dist) and returns it; the
// result stays exact only when both are.
func (s *DistSpec) Merge(into, other *Dist) *Dist {
	if other.Empty() {
		return into
	}
	if into == nil {
		into = &Dist{}
	}
	if into.Empty() {
		// No values yet: take other's form, so an empty sketch doesn't make exact values approximate.
		into.Sketched, into.Buckets, into.Zero = false, nil, 0
	}
	if !into.Sketched && !other.Sketched {
		// Sorted once, when read.
		into.Values = append(into.Values, other.Values...)
		into.unsorted = true
		return into
	}
	s.sketch(into)
	if !other.Sketched {
		for _, v := range other.Values {
			s.add(into, v)
		}
		return into
	}
	for index, count := range other.Buckets {
		into.Buckets[index] += count
	}
	into.Zero += other.Zero
	return into
}

// Compact is d as stored: a sketch once it holds more values than the spec
// keeps exactly, nil when it holds none.
func (s *DistSpec) Compact(d *Dist) *Dist {
	if d.Empty() {
		return nil
	}
	if !d.Sketched && len(d.Values) > s.exactMax {
		s.sketch(d)
	}
	d.sort()
	return d
}

// Quantile is quantile_cont(x, q): 0 when there are no values.
func (s *DistSpec) Quantile(d *Dist, q float64) float64 {
	if d.Empty() {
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
	for _, index := range d.indexes() {
		count := d.Buckets[index]
		total += count
		buckets = append(buckets, bucket{2 * math.Pow(s.gamma, float64(index)) / (s.gamma + 1), count})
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

// AppendBinary writes d after data in a compact form: about two bytes per
// bucket, four per exact value (stored as float32).
func (d *Dist) AppendBinary(data []byte) []byte {
	if d.Empty() {
		return data
	}
	if !d.Sketched {
		data = append(data, distExact)
		for _, v := range d.Values {
			data = binary.LittleEndian.AppendUint32(data, math.Float32bits(float32(v)))
		}
		return data
	}
	data = append(data, distSketched)
	data = binary.AppendUvarint(data, uint64(d.Zero))
	previous := int64(0)
	for _, index := range d.indexes() {
		data = binary.AppendVarint(data, int64(index)-previous)
		data = binary.AppendUvarint(data, uint64(d.Buckets[index]))
		previous = int64(index)
	}
	return data
}

// ParseDist reads all of data, written by AppendBinary (nil when empty).
func ParseDist(data []byte) (*Dist, error) {
	if len(data) == 0 {
		return nil, nil
	}
	body := data[1:]
	switch data[0] {
	case distExact:
		if len(body)%4 != 0 {
			return nil, ErrMalformed
		}
		d := &Dist{Values: make([]float64, 0, len(body)/4), unsorted: true}
		for ; len(body) > 0; body = body[4:] {
			d.Values = append(d.Values, float64(math.Float32frombits(binary.LittleEndian.Uint32(body))))
		}
		return d, nil
	case distSketched:
		zero, n := binary.Uvarint(body)
		if n <= 0 || zero > math.MaxInt64 {
			return nil, ErrMalformed
		}
		body = body[n:]
		d := &Dist{Sketched: true, Buckets: make(map[int32]int64, len(body)/2), Zero: int64(zero)}
		index := int64(0)
		for len(body) > 0 {
			step, n := binary.Varint(body)
			if n <= 0 {
				return nil, ErrMalformed
			}
			body = body[n:]
			count, n := binary.Uvarint(body)
			if n <= 0 || count > math.MaxInt64 {
				return nil, ErrMalformed
			}
			body = body[n:]
			index += step
			if index < math.MinInt32 || index > math.MaxInt32 {
				return nil, ErrMalformed
			}
			d.Buckets[int32(index)] += int64(count)
		}
		return d, nil
	}
	return nil, ErrMalformed
}

// sketch turns exact values into buckets.
func (s *DistSpec) sketch(d *Dist) {
	if d.Sketched {
		return
	}
	values := d.Values
	d.Values, d.Sketched, d.Buckets = nil, true, map[int32]int64{}
	for _, v := range values {
		s.add(d, v)
	}
}

func (s *DistSpec) add(d *Dist, v float64) {
	if v <= 0 {
		d.Zero++
		return
	}
	d.Buckets[int32(math.Ceil(math.Log(v)/s.logGamma))]++
}

// indexes are the buckets that hold values, in order.
func (d *Dist) indexes() []int32 {
	indexes := make([]int32, 0, len(d.Buckets))
	for index, count := range d.Buckets {
		if count > 0 {
			indexes = append(indexes, index)
		}
	}
	slices.Sort(indexes)
	return indexes
}

func (d *Dist) sort() {
	if d.unsorted {
		sort.Float64s(d.Values)
		d.unsorted = false
	}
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

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	}
	return float64(toInt(v))
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int32:
		return int64(n)
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}
