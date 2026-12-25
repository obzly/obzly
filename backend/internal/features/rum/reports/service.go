package rum_reports

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
)

const (
	// rawTail: hours up to this old without a summary yet are read raw; older
	// ones are reported missing.
	rawTail = 24 * time.Hour
	// scanTimeout is one report's time for all of its raw reads.
	scanTimeout = 30 * time.Second
	// overviewRows are listed per breakdown on the overview.
	overviewRows = 10
	// newErrorAge: an error first seen within it is new.
	newErrorAge = 24 * time.Hour
	// maxFilterLength: no stored page, browser or release has more characters.
	maxFilterLength = rum_core.MaxPathLength
)

var (
	ErrInvalidRequest = errors.New("invalid request")
	ErrNotFound       = errors.New("not found in this time range")
	// ErrFilterRange: summaries hold each page, browser and so on by itself.
	ErrFilterRange = errors.New("this view can combine a filter only with the last 24 hours or less")
)

// Service answers the reports from the summaries, and from raw events for the
// newest hours and for what summaries don't hold.
type Service struct {
	store store
	logs  func() logs_core.LogRepository
	app   func(projectID, appID uuid.UUID) (*rum_core.App, error)
	// limits bounds one user's reports at a time.
	limits *querylimit.Limiter
	cache  *answerCache
	now    func() time.Time
}

// window is a range's reports: [from, to) in buckets.
type window struct {
	now, from, to time.Time
	bucket        time.Duration
}

// long windows are answered from summaries.
func (w window) long() bool { return w.to.Sub(w.from) > 24*time.Hour }

// Overview is the app's numbers for the range, with its top tens.
func (s *Service) Overview(ctx context.Context, projectID, userID uuid.UUID, query Query) (*Overview, error) {
	return answer(ctx, s, projectID, userID, query, "overview", nil,
		func(app *rum_core.App, w window) (*Overview, error) {
			overview, _, err := s.overview(ctx, app, w, filtersOf(query.Filter), false)
			return overview, err
		})
}

// Page is the overview of one page, and what its LCP is made of.
func (s *Service) Page(
	ctx context.Context, projectID, userID uuid.UUID, query Query, page string,
) (*PageDetail, error) {
	if !validValue(page) {
		return nil, ErrInvalidRequest
	}
	return answer(ctx, s, projectID, userID, query, "page", page,
		func(app *rum_core.App, w window) (*PageDetail, error) {
			filters := []Filter{{dimPage, page}}
			if query.Filter != nil && query.Filter.Type != dimPage {
				if w.long() {
					return nil, ErrFilterRange
				}
				filters = append(filters, *query.Filter)
			}
			overview, st, err := s.overview(ctx, app, w, filters, true)
			if err != nil {
				return nil, err
			}
			detail := &PageDetail{Overview: overview, Requests: overview.Requests}
			parts := LCPParts{p75Of(st.lcpParts[0], 1), p75Of(st.lcpParts[1], 1), p75Of(st.lcpParts[2], 1),
				p75Of(st.lcpParts[3], 1)}
			if parts != (LCPParts{}) {
				detail.LCPParts = &parts
			}
			if element := mostCounted(st.elements); element != "" {
				detail.LCPElement = &element
			}
			return detail, nil
		})
}

// Pages are the most viewed pages, and all others together.
func (s *Service) Pages(ctx context.Context, projectID, userID uuid.UUID, query Query) (*PagesResponse, error) {
	return answer(ctx, s, projectID, userID, query, "pages", nil,
		func(app *rum_core.App, w window) (*PagesResponse, error) {
			filters := filtersOf(query.Filter)
			if w.long() && len(filters) > 0 {
				return &PagesResponse{}, nil
			}
			st, complete, err := s.load(ctx, app, w, filters, want{parts: []string{partPages}, dims: []string{dimPage}})
			if err != nil {
				return nil, err
			}
			pages := st.dim(dimPage)
			pages.truncate(dimPage, maxPages)
			response := &PagesResponse{Pages: []PageRow{}, Partial: !complete || pages.other != nil}
			for _, page := range pages.ranked() {
				// Without views in the range there is only the end of an earlier one.
				if c := pages.keys[page]; c.views > 0 {
					response.Pages = append(response.Pages, pageRow(page, c))
				}
			}
			if pages.other != nil {
				other := pageRow("", pages.other)
				response.Other = &other
			}
			return response, nil
		})
}

// Errors are the most frequent error groups.
func (s *Service) Errors(ctx context.Context, projectID, userID uuid.UUID, query Query) (*ErrorsResponse, error) {
	return answer(ctx, s, projectID, userID, query, "errors", nil,
		func(app *rum_core.App, w window) (*ErrorsResponse, error) {
			filters := filtersOf(query.Filter)
			if w.long() && len(filters) > 0 {
				return &ErrorsResponse{}, nil
			}
			st, complete, err := s.load(ctx, app, w, filters, want{parts: []string{partErrors}, errors: true})
			if err != nil {
				return nil, err
			}
			rows, err := s.errorRows(ctx, app.ID, st, w.now, maxErrors)
			partial := !complete || st.errorsCut || len(st.errors) > maxErrors
			return &ErrorsResponse{Errors: rows, Partial: partial}, err
		})
}

// want is what a report needs of a range.
type want struct {
	// parts are read of a stored bucket, dims, errors, requests and lcpDetail
	// of a raw one.
	parts     []string
	dims      []string
	errors    bool
	requests  bool
	lcpDetail bool
	series    bool
}

func (s *Service) overview(
	ctx context.Context, app *rum_core.App, w window, filters []Filter, lcpDetail bool,
) (*Overview, *state, error) {
	filtered := len(filters) > 0
	need := want{series: true, lcpDetail: lcpDetail}
	switch {
	case filtered && w.long():
		need.parts, need.dims, need.lcpDetail = []string{partOf(filters[0].Type)}, []string{filters[0].Type}, false
	default:
		need.parts, need.dims, need.errors, need.requests = allParts, allDims, true, true
	}
	st, complete, err := s.load(ctx, app, w, filters, need)
	if err != nil {
		return nil, nil, err
	}
	total := st.total()
	if filtered && w.long() {
		total, _ = st.cellFor(filters[0])
	}
	overview := &Overview{From: w.from, To: w.to, BucketSeconds: int64(w.bucket / time.Second), Partial: !complete,
		Totals: totalsOf(total), Vitals: vitalsOf(total), Series: st.points(w)}
	if overview.Previous, overview.PreviousVitals, err = s.previous(ctx, app, w, filters); err != nil {
		return nil, nil, err
	}
	if filtered && w.long() {
		return overview, st, nil
	}
	overview.Pages = slowestPages(st.dim(dimPage), total.views)
	overview.Requests = slowestRequests(st.requests, total.requests)
	overview.Browsers = shares(st.dim(dimBrowser))
	overview.Devices = shares(st.dim(dimDevice))
	overview.Countries = shares(st.dim(dimCountry))
	overview.Releases = releases(st.dim(dimRelease))
	overview.Errors, err = s.errorRows(ctx, app.ID, st, w.now, overviewRows)
	return overview, st, err
}

// previous is the same time just before the range, to compare with; nil
// unless all of it is known.
func (s *Service) previous(
	ctx context.Context, app *rum_core.App, w window, filters []Filter,
) (*Totals, *Vitals, error) {
	span := w.to.Sub(w.from)
	before := window{now: w.now, from: w.from.Add(-span), to: w.now.Add(-span), bucket: w.bucket}
	if app.CreatedAt.After(before.from) {
		return nil, nil, nil
	}
	need := want{parts: []string{partCore}, dims: []string{dimAll}}
	if w.bucket < time.Hour {
		st, complete, err := s.load(ctx, app, before, filters, need)
		if err != nil || !complete {
			return nil, nil, err
		}
		totals, vitals := totalsOf(st.total()), vitalsOf(st.total())
		return &totals, &vitals, nil
	}
	if len(filters) > 1 {
		return nil, nil, nil
	}
	// Summaries have whole hours, or days: end at the nearest.
	before.to = before.to.Add(w.bucket / 2).Truncate(w.bucket)
	if !before.to.After(before.from) {
		return nil, nil, nil
	}
	filter := Filter{Type: dimAll}
	if len(filters) == 1 {
		filter = filters[0]
		need.parts = []string{partOf(filter.Type)}
	}
	total, allKnown := newCell(filter.Type), true
	missing, incomplete, err := s.readStored(ctx, app, before, need.parts, func(_ time.Time, stored *state) {
		c, known := stored.cellFor(filter)
		total.merge(c)
		allKnown = allKnown && known
	})
	if err != nil || len(missing) > 0 || len(incomplete) > 0 || !allKnown {
		return nil, nil, err
	}
	totals, vitals := totalsOf(total), vitalsOf(total)
	return &totals, &vitals, nil
}

// load is the app's state over the window, and whether all of it was there.
// Filtered windows up to 24 hours are read raw, as is the 1-hour one.
func (s *Service) load(
	ctx context.Context, app *rum_core.App, w window, filters []Filter, need want,
) (*state, bool, error) {
	request := scanRequest{
		projectID: app.ProjectID, apps: []uuid.UUID{app.ID}, from: w.from, to: w.to, filters: filters,
		dims: need.dims, requests: need.requests, lcpDetail: need.lcpDetail,
		limits: scanLimits{budget: config.GetEnv().QueryMaxScanBytes, deadline: time.Now().Add(scanTimeout)},
	}
	if need.errors {
		request.errorGroups = maxErrors
	}
	if need.series {
		request.bucket = min(w.bucket, time.Hour)
	}
	if w.bucket < time.Hour || (len(filters) > 0 && !w.long()) {
		states, err := readRaw(ctx, s.logs(), request)
		if err != nil {
			return nil, false, err
		}
		complete, err := s.noteLost(ctx, app, states[app.ID], w, w.from, w.to)
		return states[app.ID], complete, err
	}

	merged, complete := newState(), true
	filter := Filter{Type: dimAll}
	if len(filters) > 0 {
		filter = filters[0]
	}
	missing, incomplete, err := s.readStored(ctx, app, w, need.parts, func(bucket time.Time, stored *state) {
		merged.merge(stored)
		if !need.series {
			return
		}
		if c, known := stored.cellFor(filter); known {
			merged.addSeries(bucket.UnixMilli(), c)
		} else {
			merged.unknown[bucket], complete = true, false
		}
	})
	if err != nil {
		return nil, false, err
	}
	for _, at := range incomplete {
		merged.leaveOut(at, w.bucket)
		complete = false
	}
	var runs []window
	for _, hour := range missing {
		switch {
		case hour.Before(w.now.Add(-rawTail).Truncate(time.Hour)):
			merged.unknown[hour.Truncate(w.bucket)], complete = true, false
		case len(runs) > 0 && runs[len(runs)-1].to.Equal(hour):
			runs[len(runs)-1].to = hour.Add(time.Hour)
		default:
			runs = append(runs, window{from: hour, to: hour.Add(time.Hour)})
		}
	}
	for _, run := range runs {
		request.from, request.to = run.from, run.to
		states, err := readRaw(ctx, s.logs(), request)
		if err != nil {
			return nil, false, err
		}
		merged.merge(states[app.ID])
		whole, err := s.noteLost(ctx, app, merged, w, run.from, run.to)
		if err != nil {
			return nil, false, err
		}
		complete = complete && whole
	}
	return merged, complete, nil
}

// noteLost marks st's buckets in [from, to), just read raw, that lost events
// to a quota (NoteLost), and reports whether none did.
func (s *Service) noteLost(
	ctx context.Context, app *rum_core.App, st *state, w window, from, to time.Time,
) (bool, error) {
	if start := startOf([]rum_core.App{*app}); from.Before(start) {
		from = start
	}
	hours, err := s.store.buckets(ctx, app.ProjectID, granularityLost, from.Truncate(time.Hour), to)
	if err != nil {
		return false, err
	}
	for hour := range hours {
		for at := hour; at.Before(hour.Add(time.Hour)); at = at.Add(min(w.bucket, time.Hour)) {
			st.leaveOut(at, w.bucket)
		}
	}
	return len(hours) == 0, nil
}

// readStored hands the window's summaries to each, days where the window's
// buckets are days. It returns the hours that have none, and the hours or
// days whose summary lacks events: those are not to be read raw as well.
func (s *Service) readStored(
	ctx context.Context, app *rum_core.App, w window, parts []string, each func(bucket time.Time, st *state),
) (missing, incomplete []time.Time, err error) {
	days := map[time.Time]bool{}
	if w.bucket >= 24*time.Hour {
		if days, err = s.store.buckets(ctx, app.ProjectID, granularityDay, w.from, w.to); err != nil {
			return nil, nil, err
		}
		// Only days marked built are taken, so none counts twice when it is
		// built between the two reads.
		if err := s.store.read(ctx, app.ID, granularityDay, parts, w.from, w.to, func(day time.Time, st *state) {
			if _, ok := days[day]; ok {
				each(day, st)
			}
		}); err != nil {
			return nil, nil, err
		}
	}
	start := startOf([]rum_core.App{*app})
	var open []time.Time
	for hour := w.from; hour.Before(w.to); hour = hour.Add(time.Hour) {
		complete, built := days[hour.Truncate(24*time.Hour)]
		switch {
		case hour.Before(start):
		case !built:
			open = append(open, hour)
		case !complete && hour.Equal(hour.Truncate(24*time.Hour)):
			incomplete = append(incomplete, hour)
		}
	}
	if len(open) == 0 {
		return missing, incomplete, nil
	}
	from, to := open[0], open[len(open)-1].Add(time.Hour)
	hours, err := s.store.buckets(ctx, app.ProjectID, granularityHour, from, to)
	if err != nil {
		return nil, nil, err
	}
	taken := make(map[time.Time]bool, len(open))
	for _, hour := range open {
		if complete, ok := hours[hour]; ok {
			taken[hour] = true
			if !complete {
				incomplete = append(incomplete, hour)
			}
		} else if hour.Before(w.now) {
			missing = append(missing, hour)
		}
	}
	if len(taken) == 0 {
		return missing, incomplete, nil
	}
	err = s.store.read(ctx, app.ID, granularityHour, parts, from, to, func(hour time.Time, st *state) {
		if taken[hour] {
			each(hour, st)
		}
	})
	return missing, incomplete, err
}

// errorRows are the state's most frequent groups with when each was first seen.
func (s *Service) errorRows(
	ctx context.Context, appID uuid.UUID, st *state, now time.Time, limit int,
) ([]ErrorRow, error) {
	ids := st.topErrors()
	ids = ids[:min(limit, len(ids))]
	seen, err := s.store.firstSeen(ctx, appID, ids)
	if err != nil {
		return nil, err
	}
	rows := make([]ErrorRow, len(ids))
	for i, id := range ids {
		rows[i] = errorRow(id, st.errors[id], seen, now)
	}
	return rows, nil
}

func errorRow(id string, group *errorGroup, seen map[string]time.Time, now time.Time) ErrorRow {
	first := timeOf(group.FirstMs)
	if earlier, ok := seen[id]; ok && earlier.Before(first) {
		first = earlier
	}
	return ErrorRow{Group: id, Name: group.Name, Message: group.Message, Page: group.Page, Count: group.Count,
		Sessions: group.sessions.count(), FirstSeen: &first, IsNew: now.Sub(first) < newErrorAge}
}

// cellFor is one value's cell in a stored bucket. Without one it is known to
// be empty only if the bucket left nothing out: it may be in "other".
func (s *state) cellFor(filter Filter) (*cell, bool) {
	d := s.dim(filter.Type)
	key := filter.Value
	if filter.Type == dimAll {
		key = ""
	}
	if c := d.keys[key]; c != nil {
		return c, true
	}
	return newCell(filter.Type), d.other == nil
}

// leaveOut keeps the chart from showing the bucket at at as empty: it may have
// lost all of its events. What is left of them is still shown.
func (s *state) leaveOut(at time.Time, bucket time.Duration) {
	if c := s.series[at.UnixMilli()]; c != nil && c.views == 0 && c.errors == 0 {
		delete(s.series, at.UnixMilli())
	}
	s.unknown[at.Truncate(bucket)] = true
}

// points are the series' buckets that have begun; one without events reads 0,
// one that isn't known is left out.
func (s *state) points(w window) []SeriesPoint {
	buckets := map[int64]*cell{}
	merged := &state{series: buckets}
	for at, c := range s.series {
		merged.addSeries(timeOf(at).Truncate(w.bucket).UnixMilli(), c)
	}
	points := []SeriesPoint{}
	for at := w.from; at.Before(w.to) && !at.After(w.now); at = at.Add(w.bucket) {
		c := buckets[at.UnixMilli()]
		switch {
		case c != nil:
			points = append(points, SeriesPoint{Time: at, Views: c.views, Errors: c.errors,
				LCP: c.vitals[vitalLCP].p75(1), INP: c.vitals[vitalINP].p75(1), CLS: c.vitals[vitalCLS].p75(clsScale)})
		case !s.unknown[at]:
			points = append(points, SeriesPoint{Time: at})
		}
	}
	return points
}

// windowOf is a range ending now, on whole buckets. 30 days are UTC days, as
// the daily summaries are.
func windowOf(name string, now time.Time) (window, bool) {
	switch name {
	case "1h":
		to := now.Truncate(time.Minute).Add(time.Minute)
		return window{now, to.Add(-time.Hour), to, time.Minute}, true
	case "24h", "7d":
		to, span := now.Truncate(time.Hour).Add(time.Hour), 24*time.Hour
		if name == "7d" {
			span *= 7
		}
		return window{now, to.Add(-span), to, time.Hour}, true
	case "30d":
		to := now.Truncate(24 * time.Hour).Add(24 * time.Hour)
		return window{now, to.AddDate(0, 0, -30), to, 24 * time.Hour}, true
	}
	return window{}, false
}

// answer checks the query, then runs compute under the user's share of
// queries; the same question within half a minute is answered from memory.
// Answers are shared: nobody may change one.
func answer[T any](
	ctx context.Context, s *Service, projectID, userID uuid.UUID, query Query, kind string, extra any,
	compute func(app *rum_core.App, w window) (*T, error),
) (*T, error) {
	w, ok := windowOf(query.Range, s.now())
	if !ok || (query.Filter != nil && (filterFields[query.Filter.Type] == "" || !validValue(query.Filter.Value))) {
		return nil, ErrInvalidRequest
	}
	// Before the cache: the app must be of this project, now.
	app, err := s.app(projectID, query.AppID)
	if err != nil {
		return nil, err
	}
	key, err := json.Marshal([]any{kind, projectID, query, extra})
	if err != nil {
		return nil, err
	}
	value, err := s.cache.do(ctx, string(key), func() (any, error) {
		release, err := s.limits.Acquire(ctx, userID)
		if err != nil {
			return nil, err
		}
		defer release()
		return compute(app, w)
	})
	if err != nil {
		return nil, err
	}
	result, _ := value.(*T)
	return result, nil
}

// validValue: what a stored page, browser and so on can look like.
func validValue(value string) bool {
	if value == "" || utf8.RuneCountInString(value) > maxFilterLength || !utf8.ValidString(value) {
		return false
	}
	return !slices.ContainsFunc([]rune(value), unicode.IsControl)
}

func filtersOf(filter *Filter) []Filter {
	if filter == nil {
		return nil
	}
	return []Filter{*filter}
}

func partOf(dim string) string {
	if dim == dimPage {
		return partPages
	}
	return partCore
}

func totalsOf(c *cell) Totals {
	return Totals{Views: c.views, Sessions: c.sessions.count(), ErrorSessions: c.errorSessions.count(),
		Requests: c.requests, FailedRequests: c.failed}
}

func vitalsOf(c *cell) Vitals {
	dist := func(i int, scale float64) Dist {
		v := &c.vitals[i]
		return Dist{P75: v.p75(scale), Count: v.count(), Good: v.good, NeedsImprovement: v.needs, Poor: v.poor}
	}
	return Vitals{LCP: dist(vitalLCP, 1), INP: dist(vitalINP, 1), CLS: dist(vitalCLS, clsScale),
		FCP: dist(vitalFCP, 1), TTFB: dist(vitalTTFB, 1)}
}

func pageRow(page string, c *cell) PageRow {
	return PageRow{Page: page, Views: c.views, LCP: c.vitals[vitalLCP].p75(1), INP: c.vitals[vitalINP].p75(1),
		CLS: c.vitals[vitalCLS].p75(clsScale), TTFB: c.vitals[vitalTTFB].p75(1), ErrorSessions: c.errorSessions.count()}
}

// slowestPages are the pages with the highest LCP, without those too rarely
// viewed (under 1%) to matter.
func slowestPages(pages *dimension, views int64) []PageRow {
	rows := []PageRow{}
	for _, page := range pages.ranked() {
		if c := pages.keys[page]; c.views > 0 && c.views*100 >= views {
			rows = append(rows, pageRow(page, c))
		}
	}
	slices.SortStableFunc(rows, func(a, b PageRow) int { return cmp.Compare(orZero(b.LCP), orZero(a.LCP)) })
	return rows[:min(overviewRows, len(rows))]
}

// slowestRequests are the calls with the highest p75, without those made too
// rarely (under 1%) to matter.
func slowestRequests(requests map[string]*requestGroup, calls int64) []RequestRow {
	rows := []RequestRow{}
	for _, group := range requests {
		if group.Calls*100 < calls {
			continue
		}
		row := RequestRow{Method: group.Method, URL: group.URL, Calls: group.Calls, Failed: group.Failed,
			P75: p75Of(group.duration, 1)}
		if group.TraceID != "" {
			id, at := group.TraceID, timeOf(group.TraceMs)
			row.TraceID, row.TraceAt = &id, &at
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b RequestRow) int {
		return cmp.Or(cmp.Compare(orZero(b.P75), orZero(a.P75)), cmp.Compare(b.Calls, a.Calls),
			cmp.Compare(a.Method+a.URL, b.Method+b.URL))
	})
	return rows[:min(overviewRows, len(rows))]
}

// shares are the most viewed keys; views without a known one are left out.
func shares(d *dimension) []Share {
	rows := []Share{}
	for _, key := range d.ranked() {
		if views := d.keys[key].views; key != "" && views > 0 && len(rows) < overviewRows {
			rows = append(rows, Share{key, views})
		}
	}
	return rows
}

func releases(d *dimension) []ReleaseRow {
	rows := []ReleaseRow{}
	for _, key := range d.ranked() {
		if c := d.keys[key]; key != "" && len(rows) < overviewRows {
			rows = append(rows, ReleaseRow{key, c.views, c.vitals[vitalLCP].p75(1), c.errorSessions.count()})
		}
	}
	return rows
}

func mostCounted(counts map[string]int64) string {
	best := ""
	for key, count := range counts {
		if best == "" || count > counts[best] || (count == counts[best] && key < best) {
			best = key
		}
	}
	return best
}

func orZero(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}
