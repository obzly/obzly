package rum_reports

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	rum_core "obzly/internal/features/rum/core"

	"github.com/google/uuid"
)

const (
	defaultSessions = 50
	maxSessions     = 100
	// maxSampleSessions are listed for an error.
	maxSampleSessions = 20
	maxSessionEvents  = 500
	// maxSessionSpan is the longest a session lasts.
	maxSessionSpan = 4 * time.Hour
	// detailWindow: single events are read a day at a time.
	detailWindow = 24 * time.Hour
	// sessionSearchTime is how long a session is looked for.
	sessionSearchTime = 10 * time.Second
	maxIDLength       = 64
)

// searchCutError: a session wasn't found from since on, and there was no time
// for the days before.
type searchCutError struct{ since time.Time }

func (e *searchCutError) Error() string {
	return "Not found since " + e.since.Format("2006-01-02 15:04") +
		" UTC. The search stopped there because it took too long, so the session may be older."
}

// sessionColumns make one SessionRow of a session's events, from "logs"
// grouped by sid.
var sessionColumns = fmt.Sprintf(`sid, epoch_ms(min(ts)) AS started, epoch_ms(max(ts)) AS ended,
	count(*) FILTER (WHERE ev = %d) AS views, count(*) FILTER (WHERE ev = %d) AS errors,
	arg_max(trim(browser || ' ' || split_part(coalesce(version, ''), '.', 1)), ts),
	arg_max(device, ts), arg_max(nullif(country, ''), ts), arg_max(nullif(release, ''), ts)`, evView, evError)

// Error is one error group: its count in the range, and samples from the
// newest day of it whose events are still kept.
func (s *Service) Error(
	ctx context.Context, projectID, userID uuid.UUID, query Query, group string,
) (*ErrorDetail, error) {
	if !validValue(group) || len(group) > maxIDLength {
		return nil, ErrInvalidRequest
	}
	return answer(ctx, s, projectID, userID, query, "error", group,
		func(app *rum_core.App, w window) (*ErrorDetail, error) {
			filters := filtersOf(query.Filter)
			from, to := w.from, w.to
			var counted *errorGroup
			if w.long() {
				if len(filters) > 0 {
					return nil, ErrFilterRange
				}
				last, found, err := s.lastSeen(ctx, app, w, group)
				if err != nil {
					return nil, err
				}
				if last.IsZero() {
					return nil, ErrNotFound
				}
				counted, to = found, last.Add(time.Millisecond)
				from = to.Add(-detailWindow)
			}
			sample, detail, err := s.sampleError(ctx, app, from, to, filters, group)
			if err != nil {
				return nil, err
			}
			switch {
			case counted == nil && sample == nil:
				return nil, ErrNotFound
			case counted == nil:
				counted = sample
			case sample != nil:
				counted.Message = sample.Message
			}
			seen, err := s.store.firstSeen(ctx, app.ID, []string{group})
			if err != nil {
				return nil, err
			}
			detail.Error = errorRow(group, counted, seen, w.now)
			return detail, nil
		})
}

// lastSeen is the newest time of a group in a long range (zero: not in it),
// with its numbers when it is among the most frequent.
func (s *Service) lastSeen(
	ctx context.Context, app *rum_core.App, w window, group string,
) (time.Time, *errorGroup, error) {
	st, _, err := s.load(ctx, app, w, nil, want{parts: []string{partErrors}, errors: true})
	if err != nil {
		return time.Time{}, nil, err
	}
	if found := st.errors[group]; found != nil {
		return timeOf(found.LastMs), found, nil
	}
	last, err := s.store.lastSeen(ctx, app.ID, group)
	if err != nil || last.Before(w.from) {
		return time.Time{}, nil, err
	}
	return last, nil, nil
}

// sampleError reads the group's events in [from, to): nil without any.
func (s *Service) sampleError(
	ctx context.Context, app *rum_core.App, from, to time.Time, filters []Filter, group string,
) (*errorGroup, *ErrorDetail, error) {
	detail := &ErrorDetail{Browsers: []Count{}, Devices: []Count{}, Releases: []Count{}, Sessions: []SessionRow{}}
	request := s.detailRequest(app, from, to)
	request.filters = filters
	request.contains = []string{group}
	where := fmt.Sprintf(" FROM logs WHERE ev = %d AND grp = ?", evError)
	counts := func(column string) logs_core.ScopedSQLStatement {
		return logs_core.ScopedSQLStatement{Args: []any{group}, SQL: "SELECT " + column + ", count(*) AS n" + where +
			" AND " + column + " <> '' GROUP BY 1 ORDER BY n DESC, 1 LIMIT " + strconv.Itoa(overviewRows)}
	}
	results, err := s.rows(ctx, request, []logs_core.ScopedSQLStatement{
		{Args: []any{group}, SQL: `SELECT arg_max(ename, ts), arg_max(msg, ts), mode(page), count(*),
			epoch_ms(min(ts)), epoch_ms(max(ts)), count(DISTINCT h), arg_max(stack, ts)` + where + " HAVING count(*) > 0"},
		counts("browser"),
		counts("device"),
		counts("release"),
		{
			Args: []any{group},
			SQL: "SELECT sid" + where + " AND sid IS NOT NULL GROUP BY sid ORDER BY max(ts) DESC, sid LIMIT " +
				strconv.Itoa(maxSampleSessions),
		},
	})
	if err != nil || len(results[0]) == 0 {
		return nil, detail, err
	}
	row := results[0][0]
	found := &errorGroup{Name: toString(row[0]), Message: toString(row[1]), Page: toString(row[2]),
		Count: toInt(row[3]), FirstMs: toInt(row[4]), LastMs: toInt(row[5]), sessions: counter{exact: toInt(row[6])}}
	detail.Stack = textOrNil(row[7])
	for i, list := range []*[]Count{&detail.Browsers, &detail.Devices, &detail.Releases} {
		for _, row := range results[1+i] {
			*list = append(*list, Count{toString(row[0]), toInt(row[1])})
		}
	}
	if len(results[4]) == 0 {
		return found, detail, nil
	}

	// The sessions' other events, for how long each lasted.
	ids := make([]string, len(results[4]))
	args := make([]any, len(ids))
	for i, row := range results[4] {
		ids[i] = toString(row[0])
		args[i] = ids[i]
	}
	request = s.detailRequest(app, from, to)
	request.anyOf = ids
	sessions, err := s.rows(ctx, request, []logs_core.ScopedSQLStatement{{Args: args, SQL: "SELECT " + sessionColumns +
		" FROM logs WHERE sid IN (?" + strings.Repeat(", ?", len(ids)-1) + ") GROUP BY sid ORDER BY started DESC, sid DESC"}})
	if err != nil {
		return nil, nil, err
	}
	for _, row := range sessions[0] {
		detail.Sessions = append(detail.Sessions, sessionRow(row))
	}
	return found, detail, nil
}

// Sessions lists sessions, newest first, from raw events. A filter keeps the
// sessions with a matching event, whole.
func (s *Service) Sessions(
	ctx context.Context, projectID, userID uuid.UUID, query Query, cursor string, limit int,
) (*SessionsResponse, error) {
	var before []any
	if cursor != "" {
		started, sid, ok := parseCursor(cursor)
		if !ok {
			return nil, ErrInvalidRequest
		}
		before = []any{started, started, sid}
	}
	if limit <= 0 {
		limit = defaultSessions
	}
	limit = min(limit, maxSessions)
	return answer(ctx, s, projectID, userID, query, "sessions", []any{cursor, limit},
		func(app *rum_core.App, w window) (*SessionsResponse, error) {
			from := w.from
			if w.long() {
				from = w.now.Add(-detailWindow)
			}
			request := s.detailRequest(app, from, w.to)
			var having []string
			var args []any
			if query.Filter != nil {
				having = append(having, "bool_or("+filterColumn(query.Filter.Type)+" = ?)")
				args = append(args, query.Filter.Value)
			}
			if before != nil {
				having = append(having, "(started < ? OR (started = ? AND sid < ?))")
				args = append(args, before...)
			}
			sql := "SELECT " + sessionColumns + " FROM logs WHERE sid IS NOT NULL GROUP BY sid"
			if len(having) > 0 {
				sql += " HAVING " + strings.Join(having, " AND ")
			}
			results, err := s.rows(ctx, request, []logs_core.ScopedSQLStatement{
				{SQL: sql + " ORDER BY started DESC, sid DESC LIMIT " + strconv.Itoa(limit+1), Args: args}})
			if err != nil {
				return nil, err
			}
			response := &SessionsResponse{Sessions: []SessionRow{}, From: from}
			for _, row := range results[0][:min(limit, len(results[0]))] {
				response.Sessions = append(response.Sessions, sessionRow(row))
			}
			if len(results[0]) > limit {
				last := response.Sessions[limit-1]
				next := formatCursor(last.StartedAt.UnixMilli(), last.ID)
				response.NextCursor = &next
			}
			return response, nil
		})
}

// Session is one session's events in order. It is looked for a day at a time,
// newest first, through the range as far as raw events and time allow.
func (s *Service) Session(
	ctx context.Context, projectID, userID uuid.UUID, query Query, sid string,
) (*SessionDetail, error) {
	if !isSessionID(sid) {
		return nil, ErrInvalidRequest
	}
	// The whole session, whatever the filter.
	query.Filter = nil
	return answer(ctx, s, projectID, userID, query, "session", sid,
		func(app *rum_core.App, w window) (*SessionDetail, error) {
			oldest := w.from
			for _, start := range []time.Time{rawHorizon(w.now), startOf([]rum_core.App{*app})} {
				if oldest.Before(start) {
					oldest = start
				}
			}
			searchBy := time.Now().Add(sessionSearchTime)
			read := func(deadline, from, to time.Time, statements ...string) ([][][]any, error) {
				request := s.detailRequest(app, from, to)
				request.contains = []string{sid}
				request.limits.deadline = deadline
				queries := make([]logs_core.ScopedSQLStatement, len(statements))
				for i, sql := range statements {
					queries[i] = logs_core.ScopedSQLStatement{SQL: sql, Args: []any{sid}}
				}
				return s.rows(ctx, request, queries)
			}
			for to := w.to; to.After(oldest); to = to.Add(-detailWindow) {
				from := to.Add(-detailWindow)
				if from.Before(oldest) {
					from = oldest
				}
				found, err := read(searchBy, from, to,
					"SELECT epoch_ms(min(ts)), epoch_ms(max(ts)) FROM logs WHERE sid = ? HAVING count(*) > 0")
				if outOfTime(err) && to.Before(w.to) {
					return nil, &searchCutError{to}
				}
				if err != nil {
					return nil, err
				}
				if len(found[0]) == 0 {
					continue
				}
				// It may cross the edge of the day.
				first, last := timeOf(toInt(found[0][0][0])), timeOf(toInt(found[0][0][1]))
				results, err := read(
					time.Now().Add(scanTimeout),
					last.Add(-maxSessionSpan),
					first.Add(maxSessionSpan),
					"SELECT "+sessionColumns+" FROM logs WHERE sid = ? GROUP BY sid",
					fmt.Sprintf(
						`SELECT epoch_ms(ts), ev, page, msg, ename, nullif(grp, ''), method, url, status, dur, lcp, tid
						FROM logs WHERE sid = ? ORDER BY ts, ev LIMIT %d`,
						maxSessionEvents+1,
					),
				)
				if err != nil {
					return nil, err
				}
				if len(results[0]) == 0 {
					return nil, ErrNotFound
				}
				detail := &SessionDetail{Session: sessionRow(results[0][0]), Events: []SessionEvent{},
					Truncated: len(results[1]) > maxSessionEvents}
				for _, row := range results[1][:min(maxSessionEvents, len(results[1]))] {
					detail.Events = append(detail.Events, sessionEvent(row))
				}
				return detail, nil
			}
			return nil, ErrNotFound
		})
}

func (s *Service) detailRequest(app *rum_core.App, from, to time.Time) scanRequest {
	return scanRequest{
		projectID:    app.ProjectID,
		apps:         []uuid.UUID{app.ID},
		from:         from,
		to:           to,
		columns:      eventColumns(),
		wholeMessage: true,
		limits:       scanLimits{budget: config.GetEnv().QueryMaxScanBytes, deadline: time.Now().Add(scanTimeout)},
	}
}

// rows runs statements over the request's events in one read.
func (s *Service) rows(
	ctx context.Context, request scanRequest, statements []logs_core.ScopedSQLStatement,
) ([][][]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results, err := s.logs().ExecuteScopedSQL(request.projectID, request.scoped(ctx, statements))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if len(results) != len(statements) {
		return nil, fmt.Errorf("RUM read returned %d results for %d statements", len(results), len(statements))
	}
	rows := make([][][]any, len(results))
	for i, result := range results {
		rows[i] = result.Rows
	}
	return rows, nil
}

func sessionRow(row []any) SessionRow {
	started, ended := toInt(row[1]), toInt(row[2])
	return SessionRow{ID: toString(row[0]), StartedAt: timeOf(started), DurationMs: ended - started,
		Views: toInt(row[3]), Errors: toInt(row[4]), Browser: toString(row[5]), Device: toString(row[6]),
		Country: textOrNil(row[7]), Release: textOrNil(row[8])}
}

func sessionEvent(row []any) SessionEvent {
	event := SessionEvent{At: timeOf(toInt(row[0])), Page: toString(row[2]), Message: textOrNil(row[3]),
		Name: textOrNil(row[4]), Group: textOrNil(row[5]), Method: textOrNil(row[6]), URL: textOrNil(row[7]),
		Status: intOrNil(row[8]), DurationMs: intOrNil(row[9]), LCP: intOrNil(row[10]), TraceID: textOrNil(row[11])}
	for _, known := range eventCodes {
		if int64(known.code) == toInt(row[1]) {
			event.Type = known.name
		}
	}
	return event
}

// filterColumn is the scan table's column a filter compares.
func filterColumn(filterType string) string { return filterFields[filterType] }

func formatCursor(started int64, sid string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(started, 10) + ":" + sid))
}

func parseCursor(cursor string) (started int64, sid string, ok bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, "", false
	}
	at, sid, _ := strings.Cut(string(decoded), ":")
	started, err = strconv.ParseInt(at, 10, 64)
	return started, sid, err == nil && isSessionID(sid)
}

func isSessionID(sid string) bool {
	return len(sid) == 32 && strings.Trim(sid, "0123456789abcdef") == ""
}

func textOrNil(v any) *string {
	if s, ok := v.(string); ok && s != "" {
		return &s
	}
	return nil
}

func intOrNil(v any) *int64 {
	if v == nil {
		return nil
	}
	n := toInt(v)
	return &n
}
