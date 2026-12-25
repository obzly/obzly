package aiusage

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/util/sketch"
)

// The Claude Code overview's rollup: per hour, one cell per user, model and
// terminal (the overview's filters) holding every measure the overview
// shows in a mergeable form - sums, counts, distinct session sets, the
// newest event, 5-minute slots for the chart, per-tool and per-error
// aggregates, and TTFT / tool duration dists for its percentiles. Answers
// merge cells over hours and the raw edges, then build the rows the
// overview's statements would have returned.

// eventSlot is the chart's unit: buckets that are whole multiples of it
// (and so start on its boundaries, as time_bucket's do) are exact.
const eventSlot = 5 * time.Minute

// maxPartialRows bounds a partial statement's rows; more fails the rollup
// (the view then reads raw) rather than dropping rows.
const maxPartialRows = 500_000

// usageDist keeps stored percentiles exact up to 1024 values, then within 0.5%.
var usageDist = sketch.NewDistSpec(1024, 0.005)

type cellKey struct {
	User, Model, Terminal          string
	HasUser, HasModel, HasTerminal bool
}

type eventCell struct {
	User            *string             `json:"u,omitempty"`
	Model           *string             `json:"m,omitempty"`
	Terminal        *string             `json:"t,omitempty"`
	Requests        int64               `json:"rq,omitempty"`
	Cost            float64             `json:"c,omitempty"`
	Input           float64             `json:"i,omitempty"`
	Output          float64             `json:"o,omitempty"`
	CacheRead       float64             `json:"cr,omitempty"`
	CacheCreation   float64             `json:"cc,omitempty"`
	Prompts         int64               `json:"p,omitempty"`
	APIErrors       int64               `json:"e,omitempty"`
	ToolResults     int64               `json:"tr,omitempty"`
	DurationSum     float64             `json:"ds,omitempty"`
	DurationCount   int64               `json:"dc,omitempty"`
	TTFT            *sketch.Dist        `json:"ttft,omitempty"`
	Sessions        stringSet           `json:"s,omitempty"`
	RequestSessions stringSet           `json:"rs,omitempty"`
	Latest          int64               `json:"l,omitempty"`
	RequestLatest   int64               `json:"rl,omitempty"`
	Slots           map[int64]*slotAgg  `json:"sl,omitempty"`
	Tools           map[string]*toolAgg `json:"tl,omitempty"`
	Errors          map[string]*errAgg  `json:"er,omitempty"`
}

type slotAgg struct {
	Cost     float64 `json:"c,omitempty"`
	Tokens   float64 `json:"t,omitempty"`
	Requests int64   `json:"r,omitempty"`
}

type toolAgg struct {
	Results       int64        `json:"r,omitempty"`
	Failures      int64        `json:"f,omitempty"`
	Rejections    int64        `json:"j,omitempty"`
	DurationSum   float64      `json:"ds,omitempty"`
	DurationCount int64        `json:"dc,omitempty"`
	Duration      *sketch.Dist `json:"d,omitempty"`
}

type errAgg struct {
	Status string `json:"s"`
	Error  string `json:"e"`
	Count  int64  `json:"c"`
	Latest int64  `json:"l"`
}

// eventsState is a range's cells.
type eventsState struct {
	cells map[cellKey]*eventCell
}

func newEventsState() *eventsState {
	return &eventsState{cells: map[cellKey]*eventCell{}}
}

func (c *eventCell) key() cellKey {
	key := cellKey{}
	if c.User != nil {
		key.User, key.HasUser = *c.User, true
	}
	if c.Model != nil {
		key.Model, key.HasModel = *c.Model, true
	}
	if c.Terminal != nil {
		key.Terminal, key.HasTerminal = *c.Terminal, true
	}
	return key
}

// cell is the state's cell for the given (nullable) keys, created empty.
func (s *eventsState) cell(user, model, terminal any) *eventCell {
	probe := &eventCell{User: nullableString(user), Model: nullableString(model), Terminal: nullableString(terminal)}
	key := probe.key()
	if existing := s.cells[key]; existing != nil {
		return existing
	}
	s.cells[key] = probe
	return probe
}

func (s *eventsState) merge(other *eventsState) {
	for key, cell := range other.cells {
		existing := s.cells[key]
		if existing == nil {
			existing = &eventCell{User: cell.User, Model: cell.Model, Terminal: cell.Terminal}
			s.cells[key] = existing
		}
		existing.merge(cell)
	}
}

func (c *eventCell) merge(o *eventCell) {
	c.Requests += o.Requests
	c.Cost += o.Cost
	c.Input += o.Input
	c.Output += o.Output
	c.CacheRead += o.CacheRead
	c.CacheCreation += o.CacheCreation
	c.Prompts += o.Prompts
	c.APIErrors += o.APIErrors
	c.ToolResults += o.ToolResults
	c.DurationSum += o.DurationSum
	c.DurationCount += o.DurationCount
	c.TTFT = usageDist.Merge(c.TTFT, o.TTFT)
	c.Sessions = c.Sessions.union(o.Sessions)
	c.RequestSessions = c.RequestSessions.union(o.RequestSessions)
	c.Latest = max(c.Latest, o.Latest)
	c.RequestLatest = max(c.RequestLatest, o.RequestLatest)
	for at, slot := range o.Slots {
		if c.Slots == nil {
			c.Slots = map[int64]*slotAgg{}
		}
		existing := c.Slots[at]
		if existing == nil {
			existing = &slotAgg{}
			c.Slots[at] = existing
		}
		existing.Cost += slot.Cost
		existing.Tokens += slot.Tokens
		existing.Requests += slot.Requests
	}
	for name, tool := range o.Tools {
		if c.Tools == nil {
			c.Tools = map[string]*toolAgg{}
		}
		existing := c.Tools[name]
		if existing == nil {
			existing = &toolAgg{}
			c.Tools[name] = existing
		}
		existing.merge(tool)
	}
	for key, e := range o.Errors {
		if c.Errors == nil {
			c.Errors = map[string]*errAgg{}
		}
		existing := c.Errors[key]
		if existing == nil {
			existing = &errAgg{Status: e.Status, Error: e.Error}
			c.Errors[key] = existing
		}
		existing.Count += e.Count
		existing.Latest = max(existing.Latest, e.Latest)
	}
}

func (t *toolAgg) merge(o *toolAgg) {
	t.Results += o.Results
	t.Failures += o.Failures
	t.Rejections += o.Rejections
	t.DurationSum += o.DurationSum
	t.DurationCount += o.DurationCount
	t.Duration = usageDist.Merge(t.Duration, o.Duration)
}

// eventsPartialStatements read a range's cells: totals, chart slots, tools
// and errors. Their measures are the overview statements' (queries.go), per
// cell and unfiltered.
func eventsPartialStatements() []logs_core.ScopedSQLStatement {
	req, result, decision := quote(eventAPIRequest), quote(eventToolResult), quote(eventToolDecision)
	base := `WITH e AS (SELECT timestamp AS ts, message AS ev, fields::JSON AS f FROM logs),
c AS (SELECT ts, ev, ` + str("user_email") + ` AS u, ` + str("model") + ` AS m, ` + str("terminal_type") + ` AS t,
	` + str("session_id") + ` AS s, ` + num("cost_usd_micros") + ` AS cost, ` + num("input_tokens") + ` AS input,
	` + num("output_tokens") + ` AS output, ` + num("cache_read_tokens") + ` AS cache_read,
	` + num("cache_creation_tokens") + ` AS cache_creation, ` + num("duration_ms") + ` AS duration,
	` + num("ttft_ms") + ` AS ttft, ` + str("tool_name") + ` AS tool, ` + str("success") + ` AS success,
	` + str("decision") + ` AS decision, ` + str("status_code") + ` AS status, ` + str("error") + ` AS error FROM e)
`
	cells := base + `SELECT u, m, t,
	count(*) FILTER (WHERE ev = ` + req + `),
	coalesce(sum(cost) FILTER (WHERE ev = ` + req + `), 0),
	coalesce(sum(input) FILTER (WHERE ev = ` + req + `), 0),
	coalesce(sum(output) FILTER (WHERE ev = ` + req + `), 0),
	coalesce(sum(cache_read) FILTER (WHERE ev = ` + req + `), 0),
	coalesce(sum(cache_creation) FILTER (WHERE ev = ` + req + `), 0),
	count(*) FILTER (WHERE ev = ` + quote(eventUserPrompt) + `),
	count(*) FILTER (WHERE ev = ` + quote(eventAPIError) + `),
	count(*) FILTER (WHERE ev = ` + result + `),
	coalesce(sum(duration) FILTER (WHERE ev = ` + req + `), 0),
	count(duration) FILTER (WHERE ev = ` + req + `),
	list(DISTINCT s) FILTER (WHERE s IS NOT NULL),
	list(DISTINCT s) FILTER (WHERE s IS NOT NULL AND ev = ` + req + `),
	coalesce(epoch_ms(max(ts)::TIMESTAMP), 0),
	coalesce(epoch_ms((max(ts) FILTER (WHERE ev = ` + req + `))::TIMESTAMP), 0),
	` + usageDist.Columns("ttft", "ev = "+req) + `
FROM c GROUP BY u, m, t`

	slots := base + fmt.Sprintf(`SELECT u, m, t,
	epoch_ms(time_bucket(INTERVAL '%d seconds', ts::TIMESTAMP)),
	coalesce(sum(cost), 0),
	coalesce(sum(coalesce(input, 0) + coalesce(output, 0) + coalesce(cache_read, 0) + coalesce(cache_creation, 0)), 0),
	count(*)
FROM c WHERE ev = `+req+`
GROUP BY 1, 2, 3, 4`, int(eventSlot/time.Second))

	tools := base + `SELECT u, m, t, tool,
	count(*) FILTER (WHERE ev = ` + result + `),
	count(*) FILTER (WHERE ev = ` + result + ` AND success = 'false'),
	count(*) FILTER (WHERE ev = ` + decision + ` AND decision = 'reject'),
	coalesce(sum(duration) FILTER (WHERE ev = ` + result + `), 0),
	count(duration) FILTER (WHERE ev = ` + result + `),
	` + usageDist.Columns("duration", "ev = "+result) + `
FROM c WHERE ev IN (` + result + `, ` + decision + `) AND tool IS NOT NULL
GROUP BY 1, 2, 3, 4`

	errors := base + `SELECT u, m, t, coalesce(status, ''), left(coalesce(error, ''), 500), count(*),
	epoch_ms(max(ts)::TIMESTAMP)
FROM c WHERE ev = ` + quote(eventAPIError) + `
GROUP BY 1, 2, 3, 4, 5`

	return []logs_core.ScopedSQLStatement{{SQL: cells}, {SQL: slots}, {SQL: tools}, {SQL: errors}}
}

// eventsStateOf reads eventsPartialStatements' results.
func eventsStateOf(results []*logs_core.SQLQueryResponseDTO) (*eventsState, error) {
	if len(results) != 4 {
		return nil, fmt.Errorf("expected 4 partial results, got %d", len(results))
	}
	for _, result := range results {
		if result.Truncated {
			return nil, errPartialTooLarge
		}
	}
	state := newEventsState()
	for _, r := range results[0].Rows {
		cell := state.cell(r[0], r[1], r[2])
		cell.Requests, cell.Cost, cell.Input, cell.Output = toInt(r[3]), toFloat(r[4]), toFloat(r[5]), toFloat(r[6])
		cell.CacheRead, cell.CacheCreation = toFloat(r[7]), toFloat(r[8])
		cell.Prompts, cell.APIErrors, cell.ToolResults = toInt(r[9]), toInt(r[10]), toInt(r[11])
		cell.DurationSum, cell.DurationCount = toFloat(r[12]), toInt(r[13])
		cell.Sessions, cell.RequestSessions = newStringSet(toStrings(r[14])), newStringSet(toStrings(r[15]))
		cell.Latest, cell.RequestLatest = toInt(r[16]), toInt(r[17])
		if d := sketch.DistFromRow(r[18], r[19], r[20], r[21]); !d.Empty() {
			cell.TTFT = d
		}
	}
	for _, r := range results[1].Rows {
		cell := state.cell(r[0], r[1], r[2])
		if cell.Slots == nil {
			cell.Slots = map[int64]*slotAgg{}
		}
		cell.Slots[toInt(r[3])] = &slotAgg{Cost: toFloat(r[4]), Tokens: toFloat(r[5]), Requests: toInt(r[6])}
	}
	for _, r := range results[2].Rows {
		cell := state.cell(r[0], r[1], r[2])
		if cell.Tools == nil {
			cell.Tools = map[string]*toolAgg{}
		}
		tool := &toolAgg{Results: toInt(r[4]), Failures: toInt(r[5]), Rejections: toInt(r[6]),
			DurationSum: toFloat(r[7]), DurationCount: toInt(r[8])}
		if d := sketch.DistFromRow(r[9], r[10], r[11], r[12]); !d.Empty() {
			tool.Duration = d
		}
		cell.Tools[toString(r[3])] = tool
	}
	for _, r := range results[3].Rows {
		cell := state.cell(r[0], r[1], r[2])
		if cell.Errors == nil {
			cell.Errors = map[string]*errAgg{}
		}
		e := &errAgg{Status: toString(r[3]), Error: toString(r[4]), Count: toInt(r[5]), Latest: toInt(r[6])}
		cell.Errors[e.Status+"\x00"+e.Error] = e
	}
	return state, nil
}

// rows counts the events a state holds (a build's rows read).
func (s *eventsState) rows() int64 {
	var rows int64
	for _, cell := range s.cells {
		rows += cell.Requests + cell.Prompts + cell.APIErrors + cell.ToolResults
	}
	return rows
}

func (s *eventsState) encode() ([]byte, error) {
	cells := make([]*eventCell, 0, len(s.cells))
	for _, cell := range s.cells {
		cell.TTFT = usageDist.Compact(cell.TTFT)
		for _, tool := range cell.Tools {
			tool.Duration = usageDist.Compact(tool.Duration)
		}
		cells = append(cells, cell)
	}
	return json.Marshal(cells)
}

func decodeEventsState(data []byte) (*eventsState, error) {
	var cells []*eventCell
	if err := json.Unmarshal(data, &cells); err != nil {
		return nil, err
	}
	state := newEventsState()
	for _, cell := range cells {
		state.cells[cell.key()] = cell
	}
	return state, nil
}

// matches is the overview's filter on a cell (eventsCTE's conditions).
func (c *eventCell) matches(filter *UsageFilter) bool {
	for _, f := range []struct {
		value  *string
		wanted string
	}{{c.User, filter.User}, {c.Model, filter.Model}, {c.Terminal, filter.Terminal}} {
		if f.wanted != "" && (f.value == nil || *f.value != f.wanted) {
			return false
		}
	}
	return true
}

// overviewResults are the rows overviewStatements return for the state,
// in their order and shapes.
func (s *eventsState) overviewResults(request *OverviewRequest) []*logs_core.SQLQueryResponseDTO {
	filtered := s.filtered(&request.UsageFilter)
	groupField := timeseriesGroupFields[request.GroupBy]
	if groupField == "" {
		groupField = "model"
	}
	return []*logs_core.SQLQueryResponseDTO{
		rowsResult(summaryRow(filtered)),
		rowsResult(timeseriesRows(filtered, groupField, request.BucketSeconds)...),
		rowsResult(breakdownRowsOf(filtered, func(c *eventCell) *string { return c.User })...),
		rowsResult(breakdownRowsOf(filtered, func(c *eventCell) *string { return c.Model })...),
		rowsResult(toolRows(filtered)...),
		rowsResult(errorRows(filtered)...),
		rowsResult(s.optionsRow()),
	}
}

func (s *eventsState) filtered(filter *UsageFilter) []*eventCell {
	cells := []*eventCell{}
	for _, cell := range s.cells {
		if cell.matches(filter) {
			cells = append(cells, cell)
		}
	}
	return cells
}

// summaryRow is summaryStatement's row.
func summaryRow(cells []*eventCell) []any {
	total := &eventCell{}
	users := stringSet{}
	for _, cell := range cells {
		total.merge(cell)
		if cell.User != nil {
			users = users.union(stringSet{*cell.User: {}})
		}
	}
	avg := 0.0
	if total.DurationCount > 0 {
		avg = total.DurationSum / float64(total.DurationCount)
	}
	return []any{
		total.Requests, total.Cost / 1e6, total.Input, total.Output, total.CacheRead, total.CacheCreation,
		int64(len(total.Sessions)), int64(len(users)), total.Prompts, total.APIErrors, total.ToolResults, avg,
		usageDist.Quantile(total.TTFT, 0.5), total.Latest,
	}
}

func timeseriesRows(cells []*eventCell, groupField string, bucketSeconds int64) [][]any {
	type point struct {
		bucket int64
		key    string
	}
	points := map[point]*slotAgg{}
	for _, cell := range cells {
		key := cell.Model
		if groupField == "user_email" {
			key = cell.User
		}
		for at, slot := range cell.Slots {
			p := point{bucketStart(at, bucketSeconds), deref(key)}
			existing := points[p]
			if existing == nil {
				existing = &slotAgg{}
				points[p] = existing
			}
			existing.Cost += slot.Cost
			existing.Tokens += slot.Tokens
			existing.Requests += slot.Requests
		}
	}
	keys := make([]point, 0, len(points))
	for p := range points {
		keys = append(keys, p)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].bucket != keys[j].bucket {
			return keys[i].bucket < keys[j].bucket
		}
		return keys[i].key < keys[j].key
	})
	rows := make([][]any, 0, len(keys))
	for _, p := range keys {
		agg := points[p]
		rows = append(rows, []any{p.bucket, p.key, agg.Cost / 1e6, agg.Tokens, agg.Requests})
	}
	return rows
}

// breakdownRowsOf is breakdownSQL's rows: API requests by a non-null key,
// costliest first.
func breakdownRowsOf(cells []*eventCell, keyOf func(*eventCell) *string) [][]any {
	groups := map[string]*eventCell{}
	for _, cell := range cells {
		key := keyOf(cell)
		if key == nil || cell.Requests == 0 {
			continue
		}
		group := groups[*key]
		if group == nil {
			group = &eventCell{}
			groups[*key] = group
		}
		group.merge(cell)
	}
	keys := keysBy(groups, func(a, b *eventCell) int {
		if a.Cost != b.Cost {
			if a.Cost > b.Cost {
				return -1
			}
			return 1
		}
		return 0
	})
	rows := [][]any{}
	for _, key := range keys {
		if len(rows) >= maxBreakdownRows {
			break
		}
		g := groups[key]
		rows = append(rows, []any{key, g.Requests, g.Cost / 1e6, g.Input, g.Output, g.CacheRead, g.CacheCreation,
			int64(len(g.RequestSessions)), g.RequestLatest})
	}
	return rows
}

func toolRows(cells []*eventCell) [][]any {
	tools := map[string]*toolAgg{}
	for _, cell := range cells {
		for name, tool := range cell.Tools {
			existing := tools[name]
			if existing == nil {
				existing = &toolAgg{}
				tools[name] = existing
			}
			existing.merge(tool)
		}
	}
	names := keysBy(tools, func(a, b *toolAgg) int { return int(b.Results - a.Results) })
	rows := [][]any{}
	for _, name := range names {
		if len(rows) >= maxBreakdownRows {
			break
		}
		t := tools[name]
		avg := 0.0
		if t.DurationCount > 0 {
			avg = t.DurationSum / float64(t.DurationCount)
		}
		rows = append(rows, []any{name, t.Results, t.Failures, t.Rejections, avg, usageDist.Quantile(t.Duration, 0.95)})
	}
	return rows
}

func errorRows(cells []*eventCell) [][]any {
	type errorKey struct{ status, err, model string }
	errs := map[errorKey]*errAgg{}
	for _, cell := range cells {
		for _, e := range cell.Errors {
			key := errorKey{e.Status, e.Error, deref(cell.Model)}
			existing := errs[key]
			if existing == nil {
				existing = &errAgg{Status: e.Status, Error: e.Error}
				errs[key] = existing
			}
			existing.Count += e.Count
			existing.Latest = max(existing.Latest, e.Latest)
		}
	}
	keys := make([]errorKey, 0, len(errs))
	for key := range errs {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := errs[keys[i]], errs[keys[j]]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return fmt.Sprint(keys[i]) < fmt.Sprint(keys[j])
	})
	rows := [][]any{}
	for _, key := range keys {
		if len(rows) >= maxErrorRows {
			break
		}
		e := errs[key]
		rows = append(rows, []any{key.status, key.err, key.model, e.Count, e.Latest})
	}
	return rows
}

// optionsRow is the filter options over every cell (the overview's
// options are unfiltered).
func (s *eventsState) optionsRow() []any {
	users, models, terminals := stringSet{}, stringSet{}, stringSet{}
	for _, cell := range s.cells {
		for _, pair := range []struct {
			value *string
			into  stringSet
		}{{cell.User, users}, {cell.Model, models}, {cell.Terminal, terminals}} {
			if pair.value != nil {
				pair.into[*pair.value] = struct{}{}
			}
		}
	}
	return []any{users.anyList(), models.anyList(), terminals.anyList()}
}

// bucketStart is time_bucket(bucketSeconds)'s bucket of the Unix ms at:
// buckets count from DuckDB's default origin, Monday 2000-01-03 UTC.
func bucketStart(at, bucketSeconds int64) int64 {
	origin := time.Date(2000, 1, 3, 0, 0, 0, 0, time.UTC).UnixMilli()
	size := bucketSeconds * 1000
	offset := at - origin
	floor := offset / size
	if offset%size < 0 {
		floor--
	}
	return origin + floor*size
}

func rowsResult(rows ...[]any) *logs_core.SQLQueryResponseDTO {
	if rows == nil {
		rows = [][]any{}
	}
	return &logs_core.SQLQueryResponseDTO{Rows: rows, RowCount: len(rows)}
}

// keysBy is m's keys ordered by cmp, then by key.
func keysBy[V any](m map[string]V, cmp func(a, b V) int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp(m[a], m[b]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return keys
}

func nullableString(v any) *string {
	s, ok := v.(string)
	if !ok {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// stringSet is a set stored as a sorted JSON array.
type stringSet map[string]struct{}

func newStringSet(values []string) stringSet {
	set := make(stringSet, len(values))
	for _, v := range values {
		set[v] = struct{}{}
	}
	return set
}

// union adds other to s (s may be nil) and returns it.
func (s stringSet) union(other stringSet) stringSet {
	if len(other) == 0 {
		return s
	}
	if s == nil {
		s = make(stringSet, len(other))
	}
	for v := range other {
		s[v] = struct{}{}
	}
	return s
}

func (s stringSet) sorted() []string {
	values := make([]string, 0, len(s))
	for v := range s {
		values = append(values, v)
	}
	sort.Strings(values)
	return values
}

func (s stringSet) anyList() []any {
	values := []any{}
	for _, v := range s.sorted() {
		values = append(values, v)
	}
	return values
}

func (s stringSet) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.sorted())
}

func (s *stringSet) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	*s = newStringSet(values)
	return nil
}
