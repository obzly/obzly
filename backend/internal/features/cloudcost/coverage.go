package cloudcost

import (
	"context"
	"database/sql/driver"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// dayRange is a first and last day, both included.
type dayRange [2]string

// dayRanges are the days a source delivered, sorted and apart from each other.
type dayRanges []dayRange

func (r dayRanges) Value() (driver.Value, error) {
	if r == nil {
		return "[]", nil
	}
	return jsonValue(r)
}
func (r *dayRanges) Scan(value any) error { return scanJSON(value, r) }

// with adds from..to; ranges that touch or overlap become one.
func (r dayRanges) with(from, to string) dayRanges {
	all := append(slices.Clone(r), dayRange{from, to})
	slices.SortFunc(all, func(a, b dayRange) int {
		if a[0] < b[0] {
			return -1
		}
		return 1
	})
	merged := all[:1]
	for _, next := range all[1:] {
		last := &merged[len(merged)-1]
		if next[0] > dayAfter(last[1]) {
			merged = append(merged, next)
			continue
		}
		last[1] = max(last[1], next[1])
	}
	return merged
}

func (r dayRanges) has(day string) bool {
	return slices.ContainsFunc(r, func(each dayRange) bool { return day >= each[0] && day <= each[1] })
}

// gaps are the days between the ranges.
func (r dayRanges) gaps() []dayRange {
	var gaps []dayRange
	for i := 1; i < len(r); i++ {
		gaps = append(gaps, dayRange{dayPlus(r[i-1][1], 1), dayPlus(r[i][0], -1)})
	}
	return gaps
}

func dayAfter(day string) string { return dayPlus(day, 1) }

func dayPlus(day string, days int) string {
	parsed, err := parseDay(day)
	if err != nil {
		return day
	}
	return parsed.AddDate(0, 0, days).Format(dayLayout)
}

// CoveredDays is what a source row says about its days.
type CoveredDays struct {
	CoveredFrom *time.Time
	CoveredTo   *time.Time
	Covered     dayRanges
}

// ranges: a version before v1.3.11 keeps only the first and last day up to date, so what lies
// outside the ranges was delivered by one.
func (c CoveredDays) ranges() dayRanges {
	if c.CoveredFrom == nil || c.CoveredTo == nil {
		return nil
	}
	from, to := utcDay(*c.CoveredFrom).Format(dayLayout), utcDay(*c.CoveredTo).Format(dayLayout)
	if len(c.Covered) == 0 {
		return dayRanges{{from, to}}
	}
	ranges := c.Covered
	if first := ranges[0]; from < first[0] {
		ranges = ranges.with(from, first[0])
	}
	if last := ranges[len(ranges)-1]; to > last[1] {
		ranges = ranges.with(last[1], to)
	}
	return ranges
}

func (r dayRanges) until(day string) dayRanges {
	var kept dayRanges
	for _, each := range r {
		if each[0] <= day {
			kept = append(kept, dayRange{each[0], min(each[1], day)})
		}
	}
	return kept
}

const (
	// estimatedDays: the days before a read that a probe marks as estimated.
	estimatedDays = 2
	// silentDays without a row, on days that were read, are days without cost rather than late ones.
	silentDays = 7
)

// connectionDays is what a connection has delivered.
type connectionDays struct {
	// retired: it no longer reads cost, so days after it stopped aren't missing.
	retired bool
	ranges  []dayRanges
	// complete is the last day whose cost is in and no longer estimated; "" without one.
	complete string
}

func (c *connectionDays) has(day string) bool {
	return slices.ContainsFunc(c.ranges, func(ranges dayRanges) bool { return ranges.has(day) })
}

// needsExport: only exports have tags and single resources; the billing APIs' rows don't say, so they
// can't be read as untagged or as zero.
func needsExport(groupBy string, f Filters) bool {
	if groupBy == DimResource || strings.HasPrefix(groupBy, tagPrefix) || len(f.Resource) > 0 {
		return true
	}
	for _, values := range f.Tags {
		if len(values) > 0 {
			return true
		}
	}
	return false
}

// deliveredDays is what each connection in scope has delivered of what filters ask for. from..to are
// the days looked at.
func (s *Service) deliveredDays(
	ctx context.Context, projects []uuid.UUID, filters Filters, exportOnly bool, from, to time.Time,
) (map[uuid.UUID]*connectionDays, error) {
	today := utcDay(s.now())
	db := storage.GetDb().WithContext(ctx)
	var sources []struct {
		ConnectionID uuid.UUID
		Source       string
		DeliveredAt  time.Time
		Retired      bool
		LastDay      *time.Time
		LastFinal    *time.Time
		CoveredDays  `gorm:"embedded"`
	}
	query := db.Table("cloud_cost_sources s").Select(`connection_id, source, covered_from, covered_to, covered,
			delivered_at, EXISTS (SELECT 1 FROM cloud_cost_retired r WHERE r.project_id = s.project_id
				AND r.connection_id = s.connection_id) AS retired,
			(SELECT max(d.day) FROM cloud_cost_daily d WHERE d.connection_id = s.connection_id
				AND d.source = s.source AND d.project_id = s.project_id) AS last_day,
			(SELECT max(d.day) FROM cloud_cost_daily d WHERE d.connection_id = s.connection_id
				AND d.source = s.source AND d.project_id = s.project_id AND d.day < ? AND NOT d.estimated) AS last_final`,
		today.Format(dayLayout)).Where("project_id IN ?", projects)
	if len(filters.Provider) > 0 {
		query = query.Where("provider IN ?", filters.Provider)
	}
	if err := query.Scan(&sources).Error; err != nil {
		return nil, err
	}
	regionless, err := connectionsWithoutRegions(ctx, projects, filters, from, to)
	if err != nil {
		return nil, err
	}
	holders, err := connectionsOfAccounts(ctx, projects, filters.Account, from, to)
	if err != nil {
		return nil, err
	}
	delivered := map[uuid.UUID]*connectionDays{}
	for _, source := range sources {
		if len(holders) > 0 && !holders[source.ConnectionID] {
			continue
		}
		connection := delivered[source.ConnectionID]
		if connection == nil {
			connection = &connectionDays{retired: true}
			delivered[source.ConnectionID] = connection
		}
		connection.retired = connection.retired && source.Retired
		onlyExport := exportOnly || regionless[source.ConnectionID]
		if onlyExport && source.Source != spec.CostSourceExport {
			continue
		}
		ranges := source.ranges()
		if onlyExport {
			// An export's delivery covers its month up to today, also the last days it has nothing for yet.
			if source.LastDay == nil {
				continue
			}
			ranges = ranges.until(utcDay(*source.LastDay).Format(dayLayout))
		}
		connection.ranges = append(connection.ranges, ranges)
		connection.complete = max(connection.complete,
			completeThrough(source.CoveredDays, source.LastFinal, source.DeliveredAt, today))
	}
	return delivered, nil
}

// completeThrough is a source's last day with final cost. A connection that costs nothing for a while
// has no rows to say so: then it is the last day that was final when the source last delivered.
func completeThrough(covered CoveredDays, lastFinal *time.Time, deliveredAt, today time.Time) string {
	last := ""
	if lastFinal != nil {
		last = utcDay(*lastFinal).Format(dayLayout)
	}
	if covered.CoveredFrom == nil || covered.CoveredTo == nil {
		return last
	}
	readOn := utcDay(deliveredAt)
	if readOn.After(today) {
		readOn = today
	}
	final := readOn.AddDate(0, 0, -estimatedDays-1)
	if end := utcDay(*covered.CoveredTo); end.Before(final) {
		final = end
	}
	since := utcDay(*covered.CoveredFrom)
	if lastFinal != nil {
		since = utcDay(*lastFinal)
	}
	if final.After(since.AddDate(0, 0, silentDays)) {
		return final.Format(dayLayout)
	}
	return last
}

// connectionsWithoutRegions, looked up only for a filter on regions: the Azure billing API gives
// none for a management group.
func connectionsWithoutRegions(
	ctx context.Context, projects []uuid.UUID, filters Filters, from, to time.Time,
) (map[uuid.UUID]bool, error) {
	if !slices.ContainsFunc(filters.Region, func(region string) bool { return region != "" }) {
		return nil, nil
	}
	var ids []uuid.UUID
	err := storage.GetDb().WithContext(ctx).Raw(`SELECT connection_id FROM cloud_cost_daily
		WHERE project_id IN ? AND day BETWEEN ? AND ? AND source = 'api' AND provider = 'azure'
		GROUP BY 1 HAVING bool_and(region = '')`, projects, from.Format(dayLayout), to.Format(dayLayout)).
		Scan(&ids).Error
	regionless := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		regionless[id] = true
	}
	return regionless, err
}

// connectionsOfAccounts are the connections with cost of a filter's accounts: what another connection
// delivered says nothing about them. Empty when none has any lately.
func connectionsOfAccounts(
	ctx context.Context, projects []uuid.UUID, accounts []string, from, to time.Time,
) (map[uuid.UUID]bool, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	var ids []uuid.UUID
	err := storage.GetDb().WithContext(ctx).Raw(`SELECT DISTINCT connection_id FROM cloud_cost_daily
		WHERE project_id IN ? AND day BETWEEN ? AND ? AND sub_account IN ?`, projects,
		from.AddDate(0, -3, 0).Format(dayLayout), to.Format(dayLayout), accounts).Scan(&ids).Error
	holders := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		holders[id] = true
	}
	return holders, err
}

// coverageOf marks from..to full, partial or none: the share of (connection, day) pairs that were
// delivered; empty without a connection in scope.
func coverageOf(delivered map[uuid.UUID]*connectionDays, from, to time.Time) string {
	total, covered := 0, 0
	for _, connection := range delivered {
		for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
			has := connection.has(day.Format(dayLayout))
			if has {
				covered++
			}
			if has || !connection.retired {
				total++
			}
		}
	}
	switch {
	case total == 0:
		// No connection in scope here: another Site may have them, so this one says nothing.
		return ""
	case covered == 0:
		return CoverageNone
	case covered < total:
		return CoveragePartial
	}
	return CoverageFull
}
