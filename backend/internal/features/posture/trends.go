package posture

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/storage"
)

// ScoreCount is a score as controls passed of those evaluated, so several Sites' scores add up.
type ScoreCount struct {
	Passed    int `json:"passed"`
	Evaluated int `json:"evaluated"`
}

// Trends: open findings at each period's end, opened and resolved within it, and scores.
func (s *Service) Trends(ctx context.Context, projects []uuid.UUID, request TrendsRequest) (*TrendsResponse, error) {
	from, to, err := rangeOf(request.From, request.To)
	if err != nil {
		return nil, err
	}
	if request.Granularity == "daily" && to.Sub(from) >= maxDailySpan*24*time.Hour {
		return nil, fmt.Errorf("daily periods are for ranges of up to %d days", maxDailySpan)
	}
	list, err := periods(from, to, request.Granularity)
	if err != nil {
		return nil, err
	}
	return s.trends(storage.GetDb().WithContext(ctx), projects, list, request.Filters)
}

func (s *Service) trends(
	db *gorm.DB, projects []uuid.UUID, list []period, filters Filters,
) (*TrendsResponse, error) {
	response := &TrendsResponse{Periods: make([]TrendPeriod, 0, len(list))}
	ends := make([]string, 0, len(list))
	for _, p := range list {
		response.Periods = append(response.Periods, TrendPeriod{Key: p.Key, From: p.From.Format(dayLayout),
			To: p.To.Format(dayLayout), Open: map[string]int{}, Scores: map[string]float64{},
			ScoreCounts: map[string]ScoreCount{}})
		ends = append(ends, p.To.AddDate(0, 0, 1).Format(dayLayout))
	}
	if err := countFindings(db, projects, list, ends, filters, response.Periods); err != nil {
		return nil, err
	}
	history, err := scoreHistory(db, projects, ends)
	if err != nil {
		return nil, err
	}
	today := s.now().Format(dayLayout)
	var current []StandardScore
	if ends[len(ends)-1] > today {
		if current, err = standardScores(db, projects, nil, s.now()); err != nil {
			return nil, err
		}
	}
	for i := range response.Periods {
		trend := &response.Periods[i]
		counts := history[i]
		if ends[i] > today {
			// Now, not at the last refresh: what the overview shows.
			counts = map[string]ScoreCount{}
			for _, score := range current {
				counts[score.Standard] = ScoreCount{Passed: score.Passed, Evaluated: score.Evaluated}
			}
		}
		for standard, count := range counts {
			if count.Evaluated > 0 {
				trend.Scores[standard], trend.ScoreCounts[standard] = percent(count.Passed, count.Evaluated), count
			}
		}
	}
	return response, nil
}

// countFindings fills in Open, Opened and Resolved. Every finding's history is read once: an event
// holds from its own period until the period of the next one, so counting the events by those two
// periods gives every period's numbers without asking for each.
func countFindings(
	db *gorm.DB, projects []uuid.UUID, list []period, ends []string, filters Filters, trends []TrendPeriod,
) error {
	filters.Status = "all"
	where, args := filterSQL(projects, filters, "")
	var rows []struct {
		Severity    string
		Closed      bool
		Within      bool
		Start, Stop int
		Count       int
	}
	// width_bucket(at, ends): how many periods had ended by then, which is the period's index.
	bounds := "{" + strings.Join(ends, ",") + "}"
	query := fmt.Sprintf(`SELECT severity, kind = 'resolved' AS closed, at >= ? AS within,
			width_bucket(at, ?::timestamp[]) AS start, width_bucket(until, ?::timestamp[]) AS stop, count(*) AS count
		FROM (SELECT f.severity, e.kind, e.at AT TIME ZONE 'UTC' AS at,
				lead(e.at, 1, 'infinity') OVER (PARTITION BY e.finding_id ORDER BY e.at, e.id)
					AT TIME ZONE 'UTC' AS until
			FROM posture_finding_events e
			JOIN (SELECT id, severity FROM posture_findings WHERE %s) f ON f.id = e.finding_id
			WHERE e.project_id IN ? AND e.kind IN ('opened', 'reopened', 'resolved') AND e.at < ?) history
		GROUP BY 1, 2, 3, 4, 5`, where)
	args = slices.Concat([]any{list[0].From.Format(dayLayout), bounds, bounds}, args,
		[]any{projects, list[len(list)-1].To.AddDate(0, 0, 1)})
	if err := db.Raw(query, args...).Scan(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if row.Closed {
			if row.Within {
				trends[row.Start].Resolved += row.Count
			}
			continue
		}
		if row.Within {
			trends[row.Start].Opened += row.Count
		}
		for i := row.Start; i < row.Stop; i++ {
			trends[i].Open[row.Severity] += row.Count
		}
	}
	return nil
}

// connectionScore is one connection's score under a standard on a day.
type connectionScore struct {
	Day                            time.Time
	Passed, Failed                 int
	PassedControls, FailedControls stringSlice
}

// scoreHistory is each standard's score at the ends (exclusive days, ascending): the latest of
// every connection in each project by then, put together as standardScores does. One not refreshed for
// notCountedAfter no longer counts.
func scoreHistory(db *gorm.DB, projects []uuid.UUID, ends []string) ([]map[string]ScoreCount, error) {
	first, err := time.Parse(dayLayout, ends[0])
	if err != nil {
		return nil, err
	}
	rows, err := db.Raw(`SELECT DISTINCT ON (slot, project_id, connection_id, standard)
			project_id::text || '|' || connection_id AS connection, standard,
			width_bucket(day::timestamp, ?::timestamp[]) AS slot, day, passed, failed, passed_controls, failed_controls
		FROM posture_scores_daily WHERE project_id IN ? AND day >= ? AND day < ?
		ORDER BY slot, project_id, connection_id, standard, day DESC`,
		"{"+strings.Join(ends, ",")+"}", projects, first.Add(-notCountedAfter).Format(dayLayout),
		ends[len(ends)-1]).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	type change struct {
		slot                 int
		connection, standard string
		score                connectionScore
	}
	// read returns the next row, or nil after the last: one at a time, as every row has its controls.
	read := func() (*change, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		c := &change{}
		return c, rows.Scan(&c.connection, &c.standard, &c.slot, &c.score.Day, &c.score.Passed, &c.score.Failed,
			&c.score.PassedControls, &c.score.FailedControls)
	}
	next, err := read()
	if err != nil {
		return nil, err
	}
	history := make([]map[string]ScoreCount, len(ends))
	latest := map[string]map[string]connectionScore{}
	for slot, end := range ends {
		last, err := time.Parse(dayLayout, end)
		if err != nil {
			return nil, err
		}
		history[slot] = map[string]ScoreCount{}
		if slot > 0 {
			for standard, count := range history[slot-1] {
				history[slot][standard] = count
			}
		}
		changed := map[string]bool{}
		for next != nil && next.slot == slot {
			if latest[next.standard] == nil {
				latest[next.standard] = map[string]connectionScore{}
			}
			latest[next.standard][next.connection] = next.score
			changed[next.standard] = true
			if next, err = read(); err != nil {
				return nil, err
			}
		}
		for standard, connections := range latest {
			for connection, score := range connections {
				if score.Day.Before(last.Add(-notCountedAfter)) {
					delete(connections, connection)
					changed[standard] = true
				}
			}
		}
		for standard := range changed {
			history[slot][standard] = combined(latest[standard])
		}
	}
	return history, nil
}

// combined counts a control once: failed when any connection fails it. Without every connection's
// controls (days before they were kept) the counts are added up.
func combined(connections map[string]connectionScore) ScoreCount {
	failed := map[string]bool{}
	sum := ScoreCount{}
	known := true
	for _, score := range connections {
		sum.Passed += score.Passed
		sum.Evaluated += score.Passed + score.Failed
		// A pod of the previous version updates the counts and leaves the lists.
		known = known && len(score.PassedControls) == score.Passed && len(score.FailedControls) == score.Failed
		for _, control := range score.PassedControls {
			failed[control] = failed[control] || false
		}
		for _, control := range score.FailedControls {
			failed[control] = true
		}
	}
	if !known {
		return sum
	}
	count := ScoreCount{Evaluated: len(failed)}
	for _, isFailed := range failed {
		if !isFailed {
			count.Passed++
		}
	}
	return count
}

// attachTrends adds the last trendDays' daily scores to each standard: a point per day with a
// refresh, and today's, which is the score itself.
func attachTrends(db *gorm.DB, projects []uuid.UUID, scores []StandardScore, now time.Time) error {
	ends := make([]string, 0, trendDays)
	for i := trendDays - 1; i >= 0; i-- {
		ends = append(ends, now.AddDate(0, 0, 1-i).Format(dayLayout))
	}
	var refreshed []struct {
		Standard string
		Day      time.Time
	}
	if err := db.Raw(`SELECT DISTINCT standard, day FROM posture_scores_daily WHERE project_id IN ? AND day > ?`,
		projects, now.AddDate(0, 0, -trendDays).Format(dayLayout)).Scan(&refreshed).Error; err != nil {
		return err
	}
	onDay := map[string]bool{}
	for _, row := range refreshed {
		onDay[row.Standard+"|"+row.Day.Format(dayLayout)] = true
	}
	history, err := scoreHistory(db, projects, ends)
	if err != nil {
		return err
	}
	for i := range scores {
		score := &scores[i]
		for slot, counts := range history {
			day := now.AddDate(0, 0, slot+1-trendDays).Format(dayLayout)
			count := counts[score.Standard]
			if slot == trendDays-1 {
				count = ScoreCount{Passed: score.Passed, Evaluated: score.Evaluated}
			} else if !onDay[score.Standard+"|"+day] {
				continue
			}
			if count.Evaluated > 0 {
				score.Trend = append(score.Trend, ScorePoint{Day: day,
					Percent: percent(count.Passed, count.Evaluated), Passed: count.Passed, Evaluated: count.Evaluated})
			}
		}
	}
	return nil
}
