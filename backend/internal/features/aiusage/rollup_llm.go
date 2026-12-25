package aiusage

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"obzly/internal/util/sketch"
)

// The LLM overview's rollup: per hour, the total, per model (cost, and the
// model breakdown), per finish reason, 5-minute slots per model (chart),
// and per value of each other breakdown dimension (with per-model tokens
// for its cost). Duration and TTFT percentiles come from dists. Each
// dimension is stored as its own part, so a view loads only the one it
// groups by.

// llmDims are the breakdown columns besides model (llmGroupColumns).
var llmDims = []string{"service", "operation", "provider", "agent_name", "user_id", "customer", "feature"}

// llmCorePart is the part every LLM view reads; dimensions are "dim:"+column.
const llmCorePart = "core"

type llmAgg struct {
	Calls       int64        `json:"n,omitempty"`
	Input       float64      `json:"i,omitempty"`
	Output      float64      `json:"o,omitempty"`
	Cached      float64      `json:"c,omitempty"`
	CacheWrite  float64      `json:"w,omitempty"`
	Errors      int64        `json:"e,omitempty"`
	WithTokens  int64        `json:"t,omitempty"`
	RateLimited int64        `json:"r,omitempty"`
	Latest      int64        `json:"l,omitempty"`
	GenTokens   float64      `json:"gt,omitempty"`
	GenSeconds  float64      `json:"gs,omitempty"`
	Services    stringSet    `json:"s,omitempty"`
	Duration    *sketch.Dist `json:"d,omitempty"`
	TTFT        *sketch.Dist `json:"f,omitempty"`
}

func (a *llmAgg) merge(o *llmAgg) {
	a.Calls += o.Calls
	a.Input += o.Input
	a.Output += o.Output
	a.Cached += o.Cached
	a.CacheWrite += o.CacheWrite
	a.Errors += o.Errors
	a.WithTokens += o.WithTokens
	a.RateLimited += o.RateLimited
	a.Latest = max(a.Latest, o.Latest)
	a.GenTokens += o.GenTokens
	a.GenSeconds += o.GenSeconds
	a.Services = a.Services.union(o.Services)
	a.Duration = usageDist.Merge(a.Duration, o.Duration)
	a.TTFT = usageDist.Merge(a.TTFT, o.TTFT)
}

func (a *llmAgg) compact() {
	a.Duration, a.TTFT = usageDist.Compact(a.Duration), usageDist.Compact(a.TTFT)
}

// aggregates are llmAggregateColumns' values.
func (a *llmAgg) aggregates() []any {
	perSecond := 0.0
	if a.GenSeconds != 0 {
		perSecond = a.GenTokens / a.GenSeconds
	}
	return []any{
		a.Calls,
		a.Input,
		a.Output,
		a.Cached,
		a.Errors,
		usageDist.Quantile(a.Duration, 0.5),
		usageDist.Quantile(a.Duration, 0.95),
		a.Latest,
		int64(len(a.Services)),
		a.WithTokens,
		a.CacheWrite,
		usageDist.Quantile(a.TTFT, 0.5),
		usageDist.Quantile(a.TTFT, 0.95),
		perSecond,
		a.RateLimited,
	}
}

type llmCore struct {
	Total  *llmAgg                      `json:"total"`
	Models map[string]*llmAgg           `json:"models,omitempty"`
	Finish map[string]int64             `json:"finish,omitempty"`
	Slots  map[int64]map[string]*llmAgg `json:"slots,omitempty"`
}

// llmDim is one dimension's values, and their tokens per model.
type llmDim struct {
	Values map[string]*llmAgg            `json:"values,omitempty"`
	Models map[string]map[string]*llmAgg `json:"models,omitempty"`
}

type llmState struct {
	core llmCore
	dims map[string]*llmDim
}

func newLLMState() *llmState {
	return &llmState{
		core: llmCore{Total: &llmAgg{}, Models: map[string]*llmAgg{}, Finish: map[string]int64{},
			Slots: map[int64]map[string]*llmAgg{}},
		dims: map[string]*llmDim{},
	}
}

func (s *llmState) dim(name string) *llmDim {
	d := s.dims[name]
	if d == nil {
		d = &llmDim{Values: map[string]*llmAgg{}, Models: map[string]map[string]*llmAgg{}}
		s.dims[name] = d
	}
	return d
}

func (s *llmState) merge(o *llmState) {
	s.core.Total.merge(o.core.Total)
	mergeAggs(s.core.Models, o.core.Models)
	for reason, calls := range o.core.Finish {
		s.core.Finish[reason] += calls
	}
	for at, models := range o.core.Slots {
		if s.core.Slots[at] == nil {
			s.core.Slots[at] = map[string]*llmAgg{}
		}
		mergeAggs(s.core.Slots[at], models)
	}
	for name, d := range o.dims {
		into := s.dim(name)
		mergeAggs(into.Values, d.Values)
		for value, models := range d.Models {
			if into.Models[value] == nil {
				into.Models[value] = map[string]*llmAgg{}
			}
			mergeAggs(into.Models[value], models)
		}
	}
}

func mergeAggs(into, from map[string]*llmAgg) {
	for key, agg := range from {
		existing := into[key]
		if existing == nil {
			existing = &llmAgg{}
			into[key] = existing
		}
		existing.merge(agg)
	}
}

// llmPartialSQL is every aggregate the overview's rollup keeps, in one
// pass over "llm": a row per grouping set, flagged by grouping() of slot,
// model, finish reason and each of llmDims, then those keys, then the
// aggregates (llmAggregateColumns' measures in mergeable form).
func llmPartialSQL() string {
	keys := append([]string{"slot", "model", "finish"}, llmDims...)
	flags := make([]string, len(keys))
	values := make([]string, len(keys))
	for i, key := range keys {
		flags[i] = "grouping(" + key + ")::INTEGER"
		if key == "slot" {
			values[i] = "coalesce(epoch_ms(slot::TIMESTAMP), 0)::BIGINT"
		} else {
			values[i] = "coalesce(" + key + ", '')"
		}
	}
	sets := []string{"()", "(model)", "(finish)", "(slot, model)"}
	for _, dim := range llmDims {
		sets = append(sets, "("+dim+")", "("+dim+", model)")
	}
	generating := "output_tokens > 0 AND duration_ms - coalesce(ttft_ms, 0) > 0"
	return `SELECT
	` + strings.Join(flags, ", ") + `,
	` + strings.Join(values, ", ") + `,
	count(*)::BIGINT,
	coalesce(sum(input_tokens), 0)::DOUBLE,
	coalesce(sum(output_tokens), 0)::DOUBLE,
	coalesce(sum(cached_tokens), 0)::DOUBLE,
	coalesce(sum(cache_write_tokens), 0)::DOUBLE,
	(count(*) FILTER (WHERE is_error))::BIGINT,
	(count(*) FILTER (WHERE input_tokens IS NOT NULL OR output_tokens IS NOT NULL))::BIGINT,
	(count(*) FILTER (WHERE is_error AND ` + rateLimitedSQL + `))::BIGINT,
	coalesce(epoch_ms(max(ts)::TIMESTAMP), 0)::BIGINT,
	coalesce(sum(output_tokens) FILTER (WHERE ` + generating + `), 0)::DOUBLE,
	coalesce(sum((duration_ms - coalesce(ttft_ms, 0)) / 1000) FILTER (WHERE ` + generating + `), 0)::DOUBLE,
	list(DISTINCT service),
	` + usageDist.Columns("duration_ms", "true") + `,
	` + usageDist.Columns("ttft_ms", "true") + `
FROM (SELECT *, time_bucket(INTERVAL '` + fmt.Sprint(int(eventSlot/time.Second)) + ` seconds', ts::TIMESTAMP) AS slot,
	` + firstFinishReasonSQL + ` AS finish FROM llm) c
GROUP BY GROUPING SETS (` + strings.Join(sets, ", ") + `)`
}

// llmStateOf reads llmPartialSQL's rows.
func llmStateOf(rows [][]any) *llmState {
	keyCount := 3 + len(llmDims)
	state := newLLMState()
	for _, r := range rows {
		grouped := func(i int) bool { return toInt(r[i]) == 0 }
		key := func(i int) string { return toString(r[keyCount+i]) }
		a := r[2*keyCount:]
		agg := &llmAgg{
			Calls: toInt(a[0]), Input: toFloat(a[1]), Output: toFloat(a[2]), Cached: toFloat(a[3]),
			CacheWrite: toFloat(a[4]), Errors: toInt(a[5]), WithTokens: toInt(a[6]), RateLimited: toInt(a[7]),
			Latest: toInt(a[8]), GenTokens: toFloat(a[9]), GenSeconds: toFloat(a[10]),
		}
		duration, ttft := sketch.DistFromRow(a[12], a[13], a[14], a[15]), sketch.DistFromRow(a[16], a[17], a[18], a[19])
		dimIndex := -1
		for i := range llmDims {
			if grouped(3 + i) {
				dimIndex = i
			}
		}
		switch {
		case grouped(0):
			// Chart slots: calls and tokens only.
			slot := toInt(r[keyCount])
			if state.core.Slots[slot] == nil {
				state.core.Slots[slot] = map[string]*llmAgg{}
			}
			state.core.Slots[slot][key(1)] = &llmAgg{Calls: agg.Calls, Input: agg.Input, Output: agg.Output}
		case grouped(2):
			state.core.Finish[key(2)] += agg.Calls
		case dimIndex >= 0 && grouped(1):
			d := state.dim(llmDims[dimIndex])
			value := key(3 + dimIndex)
			if d.Models[value] == nil {
				d.Models[value] = map[string]*llmAgg{}
			}
			d.Models[value][key(1)] = tokensOnly(agg)
		case dimIndex >= 0:
			agg.Duration = duration
			state.dim(llmDims[dimIndex]).Values[key(3+dimIndex)] = groupOnly(agg)
		case grouped(1):
			agg.Duration = duration
			state.core.Models[key(1)] = agg
		default:
			agg.Duration, agg.TTFT = duration, ttft
			agg.Services = newStringSet(toStrings(a[11]))
			state.core.Total = agg
		}
	}
	return state
}

// tokensOnly keeps what a group's cost needs.
func tokensOnly(a *llmAgg) *llmAgg {
	return &llmAgg{WithTokens: a.WithTokens, Input: a.Input, Output: a.Output, Cached: a.Cached,
		CacheWrite: a.CacheWrite}
}

// groupOnly keeps what a breakdown row shows.
func groupOnly(a *llmAgg) *llmAgg {
	return &llmAgg{Calls: a.Calls, Input: a.Input, Output: a.Output, Errors: a.Errors, Duration: a.Duration}
}

// rows counts the calls a state holds (a build's rows read).
func (s *llmState) rows() int64 {
	return s.core.Total.Calls
}

// encode is the state's parts: the core and one per dimension.
func (s *llmState) encode() (map[string][]byte, error) {
	s.core.Total.compact()
	for _, agg := range s.core.Models {
		agg.compact()
	}
	parts := map[string][]byte{}
	core, err := json.Marshal(s.core)
	if err != nil {
		return nil, err
	}
	parts[llmCorePart] = core
	for _, name := range llmDims {
		d := s.dim(name)
		if len(d.Values) == 0 {
			continue // read as empty
		}
		for _, agg := range d.Values {
			agg.compact()
		}
		data, err := json.Marshal(d)
		if err != nil {
			return nil, err
		}
		parts["dim:"+name] = data
	}
	return parts, nil
}

// decodeLLMState reads a core part and optionally one dimension's.
func decodeLLMState(core []byte, dimName string, dim []byte) (*llmState, error) {
	state := newLLMState()
	if err := json.Unmarshal(core, &state.core); err != nil {
		return nil, err
	}
	if state.core.Total == nil {
		state.core.Total = &llmAgg{}
	}
	if state.core.Models == nil {
		state.core.Models = map[string]*llmAgg{}
	}
	if state.core.Finish == nil {
		state.core.Finish = map[string]int64{}
	}
	if state.core.Slots == nil {
		state.core.Slots = map[int64]map[string]*llmAgg{}
	}
	if dimName != "" && dim != nil {
		d := state.dim(dimName)
		if err := json.Unmarshal(dim, d); err != nil {
			return nil, err
		}
		if d.Values == nil {
			d.Values = map[string]*llmAgg{}
		}
		if d.Models == nil {
			d.Models = map[string]map[string]*llmAgg{}
		}
	}
	return state, nil
}

// overviewRows are the rows llmOverviewSQL returns for the state, grouped
// by groupColumn ("": the total and models only, as llmSummarySQL).
func (s *llmState) overviewRows(groupColumn string, bucketSeconds int64) [][]any {
	row := func(flags [4]int, bucket int64, group, model, finish string, agg *llmAgg) []any {
		r := []any{int64(flags[0]), int64(flags[1]), int64(flags[2]), int64(flags[3]), bucket, group, model, finish}
		return append(r, agg.aggregates()...)
	}
	rows := [][]any{row([4]int{1, 1, 1, 1}, 0, "", "", "", s.core.Total)}
	for model, agg := range s.core.Models {
		rows = append(rows, row([4]int{1, 1, 0, 1}, 0, "", model, "", agg))
	}
	if groupColumn == "" {
		return rows
	}
	for reason, calls := range s.core.Finish {
		rows = append(rows, row([4]int{1, 1, 1, 0}, 0, "", "", reason, &llmAgg{Calls: calls}))
	}
	buckets := map[int64]map[string]*llmAgg{}
	for at, models := range s.core.Slots {
		bucket := bucketStart(at, bucketSeconds)
		if buckets[bucket] == nil {
			buckets[bucket] = map[string]*llmAgg{}
		}
		mergeAggs(buckets[bucket], models)
	}
	for bucket, models := range buckets {
		for model, agg := range models {
			rows = append(rows, row([4]int{0, 1, 0, 1}, bucket, "", model, "", agg))
		}
	}
	if groupColumn == "model" {
		for model, agg := range s.core.Models {
			rows = append(rows, row([4]int{1, 0, 1, 1}, 0, model, "", "", agg),
				row([4]int{1, 0, 0, 1}, 0, model, model, "", agg))
		}
		return rows
	}
	d := s.dim(groupColumn)
	for value, agg := range d.Values {
		rows = append(rows, row([4]int{1, 0, 1, 1}, 0, value, "", "", agg))
	}
	for value, models := range d.Models {
		for model, agg := range models {
			rows = append(rows, row([4]int{1, 0, 0, 1}, 0, value, model, "", agg))
		}
	}
	return rows
}
