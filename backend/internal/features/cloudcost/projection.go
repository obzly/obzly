package cloudcost

import (
	"context"
	"time"

	"github.com/google/uuid"

	"obzly/internal/storage"
)

const (
	MethodForecast = "forecast"
	MethodRunRate  = "run-rate"
	MethodMixed    = "mixed"

	// runRateDays: without a provider's forecast a connection's month is projected from the average of
	// its last days.
	runRateDays = 7
	// forecastFreshFor: an older forecast isn't used.
	forecastFreshFor = 72 * time.Hour
)

// connectionCosts is one currency's cost per connection and day.
type connectionCosts map[uuid.UUID]map[string]float64

func (c connectionCosts) add(connectionID uuid.UUID, day time.Time, amount float64) {
	if c[connectionID] == nil {
		c[connectionID] = map[string]float64{}
	}
	c[connectionID][day.Format(dayLayout)] += amount
}

// monthForecast is what a provider expects from the day it was asked to the end of the month, that
// day included.
type monthForecast struct {
	from      time.Time
	remaining float64
}

type monthProjection struct {
	amount float64
	method string
	// known: every connection with cost this month has a forecast or complete days to go by.
	known bool
}

// monthForecasts are the fresh forecasts for this month, per currency and connection.
func (s *Service) monthForecasts(
	ctx context.Context, projects []uuid.UUID, now time.Time,
) (map[string]map[uuid.UUID]monthForecast, error) {
	today := utcDay(now)
	var rows []struct {
		ConnectionID uuid.UUID
		Currency     string
		Remaining    float64
		UpdatedAt    time.Time
	}
	if err := storage.GetDb().WithContext(ctx).Raw(`SELECT connection_id, currency, remaining::float8 AS remaining,
			updated_at FROM cloud_cost_forecasts WHERE project_id IN ? AND month = ? AND updated_at > ?
		ORDER BY updated_at`, projects, monthOf(today).Format(dayLayout), now.Add(-forecastFreshFor)).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	forecasts := map[string]map[uuid.UUID]monthForecast{}
	for _, row := range rows {
		if forecasts[row.Currency] == nil {
			forecasts[row.Currency] = map[uuid.UUID]monthForecast{}
		}
		from := utcDay(row.UpdatedAt)
		if from.After(today) {
			from = today
		}
		forecasts[row.Currency][row.ConnectionID] = monthForecast{from, row.Remaining}
	}
	return forecasts, nil
}

// projectMonth is where this month's cost is heading, each connection by its own means: what it
// spent before its provider's forecast starts plus that forecast, else its complete days plus their
// recent average for every day after them.
func projectMonth(
	delivered map[uuid.UUID]*connectionDays, costs connectionCosts, forecasts map[uuid.UUID]monthForecast,
	today time.Time,
) monthProjection {
	first, last := monthOf(today), monthOf(today).AddDate(0, 1, -1)
	ids := map[uuid.UUID]bool{}
	for id := range costs {
		ids[id] = true
	}
	for id := range forecasts {
		ids[id] = true
	}
	total, unknown := 0.0, false
	methods := map[string]bool{}
	for id := range ids {
		amounts, connection := costs[id], delivered[id]
		spent := sumDays(amounts, first, today)
		if connection == nil || connection.retired {
			// What it spent this month stays; nothing more comes.
			total += spent
			continue
		}
		if forecast, ok := forecasts[id]; ok {
			methods[MethodForecast] = true
			// More than expected may be spent already.
			total += max(sumDays(amounts, first, forecast.from.AddDate(0, 0, -1))+forecast.remaining, spent)
			continue
		}
		rate, ok := connection.runRate(amounts, first)
		if !ok {
			unknown = unknown || spent != 0
			total += spent
			continue
		}
		if rate == 0 && spent == 0 {
			continue
		}
		methods[MethodRunRate] = true
		for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
			text := day.Format(dayLayout)
			if text <= connection.complete {
				total += amounts[text]
			} else {
				total += max(amounts[text], rate)
			}
		}
	}
	projection := monthProjection{amount: total, method: MethodRunRate, known: !unknown && len(methods) > 0}
	if methods[MethodForecast] {
		projection.method = MethodForecast
		if methods[MethodRunRate] || unknown {
			projection.method = MethodMixed
		}
	}
	return projection
}

// runRate is the average of the connection's last runRateDays complete days, those it never
// delivered left out; false when it has none near the month that starts at first.
func (c *connectionDays) runRate(amounts map[string]float64, first time.Time) (float64, bool) {
	complete, err := parseDay(c.complete)
	if err != nil || complete.Before(first.AddDate(0, 0, -runRateDays)) {
		return 0, false
	}
	sum, days := 0.0, 0
	for back := range runRateDays {
		if day := complete.AddDate(0, 0, -back).Format(dayLayout); c.has(day) {
			sum += amounts[day]
			days++
		}
	}
	if days == 0 {
		return 0, false
	}
	return sum / float64(days), true
}

// compareMonths sets this month's days against the same ones of last month, up to the last day that
// is complete for every connection; nil when there is none, or when a connection didn't deliver
// some of them.
func compareMonths(
	delivered map[uuid.UUID]*connectionDays, costs connectionCosts, today time.Time,
) *MonthComparison {
	first := monthOf(today)
	lastFirst, lastEnd := first.AddDate(0, -1, 0), first.AddDate(0, 0, -1)
	through := today.AddDate(0, 0, -1)
	var live []*connectionDays
	for id, amounts := range costs {
		connection := delivered[id]
		if connection == nil {
			return nil
		}
		if connection.retired || !hasDaySince(amounts, lastFirst) {
			continue
		}
		live = append(live, connection)
		complete, err := parseDay(connection.complete)
		if err != nil {
			return nil
		}
		if complete.Before(through) {
			through = complete
		}
	}
	lastThrough := lastFirst.AddDate(0, 0, through.Day()-1)
	if lastThrough.After(lastEnd) {
		lastThrough = lastEnd
	}
	if len(live) == 0 || through.Before(first) {
		return nil
	}
	compared := &MonthComparison{Through: through.Format(dayLayout)}
	for _, connection := range live {
		if !connection.hasAll(first, through) || !connection.hasAll(lastFirst, lastThrough) {
			return nil
		}
	}
	for _, amounts := range costs {
		compared.MonthToDate += sumDays(amounts, first, through)
		compared.LastMonth += sumDays(amounts, lastFirst, lastThrough)
	}
	return compared
}

func (c *connectionDays) hasAll(from, to time.Time) bool {
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		if !c.has(day.Format(dayLayout)) {
			return false
		}
	}
	return true
}

func hasDaySince(amounts map[string]float64, from time.Time) bool {
	for day := range amounts {
		if day >= from.Format(dayLayout) {
			return true
		}
	}
	return false
}

func sumDays(amounts map[string]float64, from, to time.Time) float64 {
	total := 0.0
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		total += amounts[day.Format(dayLayout)]
	}
	return total
}

func monthOf(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, time.UTC)
}
