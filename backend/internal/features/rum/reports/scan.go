package rum_reports

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	logs_core "obzly/internal/features/logs/core"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/query"
	"obzly/internal/util/sketch"

	"github.com/google/uuid"
)

const (
	// minScanSlice: a read that runs out of memory or time is split in halves
	// while they are at least this long.
	minScanSlice = 5 * time.Minute
	scanMaxRows  = 50_000
	// maxMessageListed: an error's message in a list and a summary. The views
	// of one error or session show all of it.
	maxMessageListed = 300
)

var errResultCut = errors.New("too many groups in one read")

// Event types as the scan's ev column.
const (
	evView = iota + 1
	evVitals
	evError
	evRequest
	evLeave
)

var eventCodes = []struct {
	name string
	code int
}{
	{rum_core.EventView, evView}, {rum_core.EventVitals, evVitals}, {rum_core.EventError, evError},
	{rum_core.EventRequest, evRequest}, {rum_core.EventLeave, evLeave},
}

// filterFields are the filters the API takes and the field each compares.
var filterFields = map[string]string{
	dimPage: rum_core.FieldPage, dimBrowser: rum_core.FieldBrowser, dimDevice: rum_core.FieldDevice,
	dimCountry: rum_core.FieldCountry, dimRelease: rum_core.FieldRelease,
}

// Filter narrows a read to one value of a dimension.
type Filter struct{ Type, Value string }

// scanFields are the stored fields the scan extracts, in f's order.
var scanFields = []string{
	rum_core.FieldApp, "event_name", rum_core.FieldSession, rum_core.FieldPage, rum_core.FieldBrowser,
	rum_core.FieldBrowserVersion, rum_core.FieldDevice, rum_core.FieldCountry, rum_core.FieldRelease,
	rum_core.FieldLCP, rum_core.FieldINP, rum_core.FieldCLS, rum_core.FieldFCP, rum_core.FieldTTFB,
	rum_core.FieldLCPTTFB, rum_core.FieldLCPDelay, rum_core.FieldLCPLoad, rum_core.FieldLCPRender,
	rum_core.FieldLCPElement, rum_core.FieldErrorGroup, rum_core.FieldErrorName, rum_core.FieldErrorStack,
	rum_core.FieldMethod, rum_core.FieldURL, rum_core.FieldStatus, rum_core.FieldDurationMs, rum_core.FieldTraceID,
}

var vitalColumns = [vitalCount]string{"lcp", "inp", "cls", "fcp", "ttfb"}

// vitalLimits: good is at most the first, poor above the second (web.dev's
// thresholds; CLS in clsScale units).
var vitalLimits = [vitalCount][2]int{
	{2500, 4000}, {200, 500}, {clsScale / 10, clsScale / 4}, {1800, 3000}, {800, 1800},
}

// scanRequest is one read of a project's raw events in [from, to).
type scanRequest struct {
	projectID uuid.UUID
	// apps are read together, each into its own state.
	apps     []uuid.UUID
	from, to time.Time
	// filters must all hold.
	filters []Filter
	// bucket is the chart's bucket (0: no chart).
	bucket time.Duration
	// dims are the dimensions to count by.
	dims []string
	// errorGroups is how many error groups to return per app (0: none).
	errorGroups int
	requests    bool
	// lcpDetail also reads the parts of LCP and its element.
	lcpDetail bool
	// contains and anyOf are texts all, or one, of which an event's fields must
	// hold: they only save parsing others, the statements decide.
	contains, anyOf []string
	// columns are more columns of the table, over f.
	columns      []string
	wholeMessage bool
	limits       scanLimits
}

// scanLimits bound a read: memory and threads size its DuckDB handle (0: the
// querier's search caps), budget is the stored bytes it may touch (0: any).
type scanLimits struct {
	memory   int64
	threads  int
	budget   int64
	timeout  time.Duration
	deadline time.Time
}

// readRaw is each app's state over the request's range. A range too large for
// the memory or time cap is read in halves and merged.
func readRaw(ctx context.Context, repository logs_core.LogRepository, request scanRequest,
) (map[uuid.UUID]*state, error) {
	states := make(map[uuid.UUID]*state, len(request.apps))
	for _, app := range request.apps {
		states[app] = newState()
	}
	type window struct{ from, to time.Time }
	pending := []window{{request.from, request.to}}
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		slice := request
		slice.from, slice.to = pending[0].from, pending[0].to
		pending = pending[1:]
		parts, err := readSlice(ctx, repository, slice)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			half := slice.to.Sub(slice.from) / 2
			pastDeadline := !slice.limits.deadline.IsZero() && !time.Now().Before(slice.limits.deadline)
			if !tooLarge(err) || half < minScanSlice || pastDeadline {
				return nil, err
			}
			middle := slice.from.Add(half).Truncate(time.Minute)
			pending = append([]window{{slice.from, middle}, {middle, slice.to}}, pending...)
			continue
		}
		for i, part := range parts {
			states[request.apps[i]].merge(part)
		}
	}
	return states, nil
}

// tooLarge: DuckDB ran out of its memory, spill or time, which half the range may not.
func tooLarge(err error) bool {
	text := err.Error()
	return strings.Contains(text, "Out of Memory") || strings.Contains(text, "max_temp_directory_size") ||
		query.IsTimeout(err)
}

// outOfTime: a read hit its deadline.
func outOfTime(err error) bool { return err != nil && query.IsTimeout(err) }

// scoped is the request's rows as the "logs" table every statement reads.
func (r *scanRequest) scoped(
	ctx context.Context, statements []logs_core.ScopedSQLStatement,
) *logs_core.ScopedSQLRequestDTO {
	table, args := r.tableSQL()
	keep := "a IS NOT NULL AND ev IS NOT NULL"
	if len(r.filters) > 0 {
		keep += " AND kept"
	}
	return &logs_core.ScopedSQLRequestDTO{
		Context: ctx, From: r.from, To: r.to.Add(-time.Nanosecond), Statements: statements,
		Table: table, TableArgs: args, TableFilter: keep,
		RawColumns: []string{"timestamp", "message", "trace_id", "fields"}, RawFilter: r.rawFilterSQL(),
		ScanBudget: r.limits.budget, MaxRows: scanMaxRows, Timeout: r.limits.timeout, Deadline: r.limits.deadline,
		MemoryLimit: r.limits.memory, Threads: r.limits.threads,
	}
}

// rawFilterSQL skips other apps' rows, and rows that can't match the filter,
// before their fields are parsed. The table's own filter decides.
func (r *scanRequest) rawFilterSQL() string {
	conditions := []string{"fields IS NOT NULL"}
	if len(r.apps) == 1 {
		conditions = append(conditions, containsText("fields", r.apps[0].String()))
	}
	for _, filter := range r.filters {
		conditions = append(conditions, containsJSON("fields", filter.Value))
	}
	for _, text := range r.contains {
		conditions = append(conditions, containsText("fields", text))
	}
	if len(r.anyOf) > 0 {
		found := make([]string, len(r.anyOf))
		for i, text := range r.anyOf {
			found[i] = containsText("fields", text)
		}
		conditions = append(conditions, "("+strings.Join(found, " OR ")+")")
	}
	return strings.Join(conditions, " AND ")
}

// eventColumns are the columns of single events, which the detail views add.
func eventColumns() []string {
	return []string{
		textSQL(rum_core.FieldSession) + " AS sid",
		textSQL(rum_core.FieldBrowserVersion) + " AS version",
		textSQL(rum_core.FieldErrorStack) + " AS stack",
	}
}

// fieldPosition is each scan field's position in f.
var fieldPosition = func() map[string]int {
	position := make(map[string]int, len(scanFields))
	for i, field := range scanFields {
		position[field] = i + 1
	}
	return position
}()

func textSQL(field string) string { return fmt.Sprintf("nullif(f[%d], '')", fieldPosition[field]) }

// tableSQL keeps one narrow row per event: a is the app's position in apps
// (from 1), h a session's hash, and numbers are clamped again, whatever wrote
// the row.
func (r *scanRequest) tableSQL() (string, []any) {
	paths := make([]string, len(scanFields))
	for i, field := range scanFields {
		paths[i] = "'$." + field + "'"
	}
	text := textSQL
	message := "message"
	if !r.wholeMessage {
		message = fmt.Sprintf("left(message, %d)", maxMessageListed)
	}
	number := func(field string, limit, scale int) string {
		value := "TRY_CAST(" + text(field) + " AS DOUBLE)"
		return fmt.Sprintf("CASE WHEN %s BETWEEN 0 AND %d THEN CAST(round(%s * %d) AS INTEGER) END",
			value, limit, value, scale)
	}
	ms := func(field string) string { return number(field, 600_000, 1) }

	apps := make([]string, len(r.apps))
	for i, app := range r.apps {
		apps[i] = fmt.Sprintf("WHEN '%s' THEN %d", app, i+1)
	}
	events := make([]string, len(eventCodes))
	for i, event := range eventCodes {
		events[i] = fmt.Sprintf("WHEN '%s%s' THEN %d", rum_core.EventNamePrefix, event.name, event.code)
	}
	columns := []string{
		"ts",
		"CAST(CASE " + text(rum_core.FieldApp) + " " + strings.Join(apps, " ") + " END AS UTINYINT) AS a",
		"CAST(CASE " + text("event_name") + " " + strings.Join(events, " ") + " END AS UTINYINT) AS ev",
		// hash(NULL) isn't NULL.
		"CASE WHEN " + text(
			rum_core.FieldSession,
		) + " IS NOT NULL THEN hash(" + text(
			rum_core.FieldSession,
		) + ") END AS h",
		"coalesce(" + text(rum_core.FieldPage) + ", '/') AS page",
		"coalesce(" + text(rum_core.FieldBrowser) + ", '') AS browser",
		"coalesce(" + text(rum_core.FieldDevice) + ", '') AS device",
		"coalesce(" + text(rum_core.FieldCountry) + ", '') AS country",
		"coalesce(" + text(rum_core.FieldRelease) + ", '') AS release",
		ms(rum_core.FieldLCP) + " AS lcp",
		ms(rum_core.FieldINP) + " AS inp",
		number(rum_core.FieldCLS, 100, clsScale) + " AS cls",
		ms(rum_core.FieldFCP) + " AS fcp",
		ms(rum_core.FieldTTFB) + " AS ttfb",
		"coalesce(" + text(rum_core.FieldErrorGroup) + ", '') AS grp",
		text(rum_core.FieldErrorName) + " AS ename",
		fmt.Sprintf("CASE WHEN %s = '%s%s' THEN %s END AS msg", text("event_name"),
			rum_core.EventNamePrefix, rum_core.EventError, message),
		text(rum_core.FieldMethod) + " AS method",
		text(rum_core.FieldURL) + " AS url",
		"TRY_CAST(" + text(rum_core.FieldStatus) + " AS SMALLINT) AS status",
		ms(rum_core.FieldDurationMs) + " AS dur",
		"coalesce(" + text(rum_core.FieldTraceID) + ", nullif(trace_id, '')) AS tid",
	}
	if r.lcpDetail {
		columns = append(columns, ms(rum_core.FieldLCPTTFB)+" AS part0", ms(rum_core.FieldLCPDelay)+" AS part1",
			ms(rum_core.FieldLCPLoad)+" AS part2", ms(rum_core.FieldLCPRender)+" AS part3",
			text(rum_core.FieldLCPElement)+" AS element")
	}
	columns = append(columns, r.columns...)
	var args []any
	if len(r.filters) > 0 {
		kept := make([]string, len(r.filters))
		for i, filter := range r.filters {
			kept[i] = "coalesce(" + text(filterFields[filter.Type]) + " = ?, false)"
			args = append(args, filter.Value)
		}
		columns = append(columns, strings.Join(kept, " AND ")+" AS kept")
	}
	return "SELECT " + strings.Join(columns, ", ") +
		" FROM (SELECT CAST(timestamp AS TIMESTAMP) AS ts, message, trace_id, " +
		"json_extract_string(TRY_CAST(fields AS JSON), [" + strings.Join(paths, ", ") + "]) AS f FROM raw) parsed", args
}

// failedSQL: a request that got no answer, or an error status.
const failedSQL = "(status = 0 OR status >= 400)"

// readSlice reads one range in one go: the states by the apps' positions.
func readSlice(ctx context.Context, repository logs_core.LogRepository, request scanRequest) ([]*state, error) {
	states := make([]*state, len(request.apps))
	for i := range states {
		states[i] = newState()
	}
	type reader struct {
		sql  string
		read func(s *state, row []any)
	}
	var readers []reader
	for _, dim := range request.dims {
		readers = append(readers,
			reader{cellsSQL(dim), func(s *state, row []any) { readCell(s.cellOf(dim, row[1]), row[2:]) }},
			reader{sessionsSQL(dim), func(s *state, row []any) {
				c := s.cellOf(dim, row[1])
				c.sessions.exact, c.errorSessions.exact = toInt(row[2]), toInt(row[3])
				c.sessions.hll.AddRegisters(toString(row[4]))
				c.errorSessions.hll.AddRegisters(toString(row[5]))
			}})
	}
	if request.errorGroups > 0 {
		readers = append(readers,
			reader{errorsSQL(request.errorGroups), func(s *state, row []any) {
				s.errors[toString(row[1])] = &errorGroup{Name: toString(row[2]), Message: toString(row[3]),
					Page: toString(row[4]), Count: toInt(row[5]), FirstMs: toInt(row[6]), LastMs: toInt(row[7]),
					peak: toInt(row[5]), sessions: newCounter(keyPrecision)}
			}},
			reader{errorSessionsSQL(), func(s *state, row []any) {
				if group := s.errors[toString(row[1])]; group != nil {
					group.sessions.exact = toInt(row[2])
					group.sessions.hll.AddRegisters(toString(row[3]))
				}
			}})
	}
	if request.requests {
		readers = append(readers, reader{requestsSQL(), func(s *state, row []any) {
			group := &requestGroup{Method: toString(row[1]), URL: toString(row[2]), Calls: toInt(row[3]),
				Failed: toInt(row[4]), duration: sketch.DistFromRow(row[5], row[6], row[7], row[8]),
				TraceID: toString(row[9]), TraceMs: toInt(row[10]) % failedTraceRank,
				TraceFailed: toInt(row[10]) >= failedTraceRank}
			s.requests[requestKey(group.Method, group.URL)] = group
		}})
	}
	if request.bucket > 0 {
		readers = append(readers, reader{seriesSQL(request.bucket), func(s *state, row []any) {
			point := &cell{}
			readCell(point, row[2:])
			s.series[toInt(row[1])] = point
		}})
	}
	if request.lcpDetail {
		readers = append(readers,
			reader{lcpPartsSQL(), func(s *state, row []any) {
				for i := range s.lcpParts {
					at := 1 + 4*i
					s.lcpParts[i] = sketch.DistFromRow(row[at], row[at+1], row[at+2], row[at+3])
				}
			}},
			reader{elementsSQL(), func(s *state, row []any) { s.elements[toString(row[1])] = toInt(row[2]) }})
	}

	statements := make([]logs_core.ScopedSQLStatement, len(readers))
	for i := range readers {
		statements[i].SQL = readers[i].sql
	}
	results, err := repository.ExecuteScopedSQL(request.projectID, request.scoped(ctx, statements))
	if err != nil {
		return nil, err
	}
	if len(results) != len(readers) {
		return nil, fmt.Errorf("RUM read returned %d results for %d statements", len(results), len(readers))
	}
	for i, result := range results {
		if result.Truncated {
			return nil, errResultCut
		}
		for _, row := range result.Rows {
			if app := toInt(row[0]); app >= 1 && app <= int64(len(states)) {
				readers[i].read(states[app-1], row)
			}
		}
	}
	return states, nil
}

// cellOf is the cell of a dimension's key as a statement returns it: NULL for
// the rows outside the top list.
func (s *state) cellOf(dim string, key any) *cell {
	d := s.dim(dim)
	if key == nil {
		if d.other == nil {
			d.other = newCell(dim)
		}
		return d.other
	}
	name := toString(key)
	if d.keys[name] == nil {
		d.keys[name] = newCell(dim)
	}
	return d.keys[name]
}

func keyOf(dim string) string {
	if dim == dimAll {
		return "''"
	}
	return dim
}

// topSQL is the dimension's keys that get their own cell, per app.
func topSQL(dim string) string {
	return fmt.Sprintf(`WITH top AS (SELECT a, k FROM (
	SELECT a, k, row_number() OVER (PARTITION BY a ORDER BY views DESC, events DESC, k) AS rn FROM (
		SELECT a, %s AS k, count(*) FILTER (WHERE ev = %d) AS views, count(*) AS events FROM logs GROUP BY 1, 2) counted
	) ranked WHERE rn <= %d),
e AS (SELECT logs.*, top.k AS k FROM logs LEFT JOIN top ON top.a = logs.a AND top.k = %s)
`, keyOf(dim), evView, dimLimits[dim], keyOf(dim))
}

// measuresSQL are the columns readCell reads.
func measuresSQL() string {
	columns := []string{
		fmt.Sprintf("count(*) FILTER (WHERE ev = %d)", evView),
		fmt.Sprintf("count(*) FILTER (WHERE ev = %d)", evError),
		fmt.Sprintf("count(*) FILTER (WHERE ev = %d)", evRequest),
		fmt.Sprintf("count(*) FILTER (WHERE ev = %d AND %s)", evRequest, failedSQL),
	}
	for i, column := range vitalColumns {
		filter := fmt.Sprintf("ev = %d", evVitals)
		columns = append(columns,
			fmt.Sprintf("count(*) FILTER (WHERE %s AND %s <= %d)", filter, column, vitalLimits[i][0]),
			fmt.Sprintf("count(*) FILTER (WHERE %s AND %s > %d)", filter, column, vitalLimits[i][1]),
			fmt.Sprintf("count(%s) FILTER (WHERE %s)", column, filter),
			vitalDist.Columns(column, filter))
	}
	return strings.Join(columns, ",\n\t")
}

func readCell(c *cell, row []any) {
	c.views, c.errors, c.requests, c.failed = toInt(row[0]), toInt(row[1]), toInt(row[2]), toInt(row[3])
	for i := range c.vitals {
		at := 4 + 7*i
		good, poor, all := toInt(row[at]), toInt(row[at+1]), toInt(row[at+2])
		if all > 0 {
			c.vitals[i] = vital{good: good, needs: all - good - poor, poor: poor,
				dist: sketch.DistFromRow(row[at+3], row[at+4], row[at+5], row[at+6])}
		}
	}
}

func cellsSQL(dim string) string {
	return topSQL(dim) + "SELECT a, k,\n\t" + measuresSQL() + "\nFROM e GROUP BY a, k"
}

// sessionsSQL counts distinct sessions, and those with an error, exactly and
// as HyperLogLog registers (sketch.RegisterSQL's form), which can be merged.
func sessionsSQL(dim string) string {
	return topSQL(dim) + fmt.Sprintf(`, s AS (
	SELECT a, k, h, bool_or(ev = %d) AS failed FROM e WHERE h IS NOT NULL GROUP BY a, k, h),
%s
SELECT a, k, CAST(sum(n) AS BIGINT), CAST(sum(nf) AS BIGINT),
	string_agg(r || ':' || w, ','), string_agg(r || ':' || wf, ',')
FROM r GROUP BY a, k`, evError, registersSQL("k", precisionOf(dim)))
}

// registersSQL is the CTE r over s, one row per session of key.
func registersSQL(key string, precision uint8) string {
	return fmt.Sprintf(
		`r AS (SELECT a, %[1]s, (h & %[2]d) AS r, min(h >> %[3]d) AS w, min(h >> %[3]d) FILTER (WHERE failed) AS wf,
	count(*) AS n, count(*) FILTER (WHERE failed) AS nf FROM s GROUP BY a, %[1]s, (h & %[2]d))`,
		key,
		(1<<precision)-1,
		precision,
	)
}

func errorsSQL(limit int) string {
	return fmt.Sprintf(`SELECT a, grp, name, msg, page, n, first_ms, last_ms FROM (
	SELECT a, grp, arg_max(ename, ts) AS name, arg_max(msg, ts) AS msg, mode(page) AS page, count(*) AS n,
		epoch_ms(min(ts)) AS first_ms, epoch_ms(max(ts)) AS last_ms,
		row_number() OVER (PARTITION BY a ORDER BY count(*) DESC, grp) AS rn
	FROM logs WHERE ev = %d GROUP BY a, grp) ranked WHERE rn <= %d`, evError, limit)
}

func seriesSQL(bucket time.Duration) string {
	return fmt.Sprintf(
		"SELECT a, epoch_ms(time_bucket(INTERVAL '%d seconds', ts)) AS b,\n\t%s\nFROM logs GROUP BY a, b",
		int64(bucket/time.Second),
		measuresSQL(),
	)
}

func errorSessionsSQL() string {
	return fmt.Sprintf(`WITH top AS (SELECT a, grp FROM (
	SELECT a, grp, row_number() OVER (PARTITION BY a ORDER BY count(*) DESC, grp) AS rn
	FROM logs WHERE ev = %[1]d GROUP BY a, grp) ranked WHERE rn <= %[2]d),
s AS (SELECT DISTINCT logs.a, logs.grp, h, true AS failed FROM logs
	JOIN top ON top.a = logs.a AND top.grp = logs.grp WHERE ev = %[1]d AND h IS NOT NULL),
%[3]s
SELECT a, grp, CAST(sum(n) AS BIGINT), string_agg(r || ':' || w, ',') FROM r GROUP BY a, grp`,
		evError, maxErrors, registersSQL("grp", keyPrecision))
}

// failedTraceRank lifts failed calls above every time in epoch ms.
const failedTraceRank = 100_000_000_000_000

// requestsSQL returns the calls made most, each with a trace to open: the
// newest of a failed call, else the newest.
func requestsSQL() string {
	rank := fmt.Sprintf("epoch_ms(ts) + CASE WHEN %s THEN %d ELSE 0 END", failedSQL, failedTraceRank)
	return fmt.Sprintf(`SELECT * FROM (SELECT a, coalesce(method, '') AS m, url, count(*) AS calls,
	count(*) FILTER (WHERE %s),
	%s,
	arg_max(tid, %s) FILTER (WHERE tid IS NOT NULL),
	max(%s) FILTER (WHERE tid IS NOT NULL),
	row_number() OVER (PARTITION BY a ORDER BY count(*) DESC, m, url) AS rn
FROM logs WHERE ev = %d AND url IS NOT NULL GROUP BY a, m, url) ranked WHERE rn <= %d`,
		failedSQL, vitalDist.Columns("dur", "true"), rank, rank, evRequest, maxRequests)
}

func lcpPartsSQL() string {
	columns := make([]string, 4)
	for i := range columns {
		columns[i] = vitalDist.Columns(fmt.Sprintf("part%d", i), "true")
	}
	return fmt.Sprintf("SELECT a, %s FROM logs WHERE ev = %d GROUP BY a", strings.Join(columns, ", "), evVitals)
}

func elementsSQL() string {
	return fmt.Sprintf(`SELECT a, element, count(*) AS n FROM logs WHERE ev = %d AND element IS NOT NULL
GROUP BY a, element ORDER BY n DESC, element LIMIT %d`, evVitals, maxElements)
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int32:
		return int64(n)
	case int16:
		return int64(n)
	case uint8:
		return int64(n)
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	}
	return 0
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}

// containsText is a predicate for column holding value. The value goes in as
// hex: a raw filter takes no arguments, and values come from strangers.
func containsText(column, value string) string {
	return "contains(" + column + ", decode(unhex('" + hex.EncodeToString([]byte(value)) + "')))"
}

// containsJSON is containsText for value as the writer stored it, a JSON string.
func containsJSON(column, value string) string {
	encoded, _ := json.Marshal(value)
	return containsText(column, string(encoded))
}
