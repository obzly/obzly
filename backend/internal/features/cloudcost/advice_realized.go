package cloudcost

import (
	"context"
	"math"
	"time"

	"gorm.io/gorm"

	"obzly/internal/storage"
)

const (
	// realizeAfter: realized savings compare the 14 days before a change with the 14 after, once
	// the data for those days has arrived.
	realizeWindowDays = 14
	realizeAfter      = 16 * 24 * time.Hour
	// minRealizeDays: a window with fewer days of cost can't say what changed.
	minRealizeDays = 7
	// Cost can come late: without enough of it, measuring is tried again every realizeRetryEvery
	// until realizeUntil after the change.
	realizeRetryEvery = 24 * time.Hour
	realizeUntil      = 45 * 24 * time.Hour
)

// realizeSavings measures done recommendations once the 14 days after the change have cost: the
// median daily cost before minus after, per month. Without enough cost data it stays n/a.
func (s *Service) realizeSavings(ctx context.Context, now time.Time) error {
	db := storage.GetDb().WithContext(ctx)
	var states []recommendationState
	// n/a without a next try is from before v1.3.11, which measured only once.
	if err := db.Where(`status = ? AND done_at <= ? AND (measured_at IS NULL OR
			(realized_monthly IS NULL AND measure_after IS NULL AND done_at > ?))
			AND (measure_after IS NULL OR measure_after <= ?)`,
		statusDone, now.Add(-realizeAfter), now.Add(-realizeUntil), now).
		Order("done_at DESC").Limit(500).Find(&states).Error; err != nil {
		return err
	}
	for _, state := range states {
		realized, err := realizedMonthly(db, state)
		if err != nil {
			return err
		}
		next := now.Add(realizeRetryEvery)
		values := map[string]any{"realized_monthly": realized, "measured_at": nil, "measure_after": next}
		if realized != nil || state.DoneAt.Before(now.Add(-realizeUntil)) {
			values["measured_at"] = now
		}
		// Reopened meanwhile: nothing to measure.
		if err := db.Model(&recommendationState{}).
			Where("project_id = ? AND key = ? AND status = ?", state.ProjectID, state.Key, statusDone).
			Updates(values).Error; err != nil {
			return err
		}
	}
	return nil
}

// realizedMonthly is nil while there are too few days of cost on either side of the change.
func realizedMonthly(db *gorm.DB, state recommendationState) (*float64, error) {
	done := utcDay(*state.DoneAt)
	// Someone who marks it done did it that day, which therefore has some of both.
	lastBefore, firstAfter := done.AddDate(0, 0, -1), done.AddDate(0, 0, 1)
	if state.DoneBy == doneByDetected {
		firstAfter = done
		if state.LastSeenAt != nil && state.LastSeenAt.Before(done) {
			lastBefore = utcDay(*state.LastSeenAt).AddDate(0, 0, -1)
		}
	}
	firstBefore, lastAfter := lastBefore.AddDate(
		0,
		0,
		1-realizeWindowDays,
	), firstAfter.AddDate(
		0,
		0,
		realizeWindowDays-1,
	)

	keys := resourceKeys(state.ResourceKey)
	var rows []struct {
		Day    time.Time
		Amount float64
	}
	if err := db.Raw(`SELECT day, SUM(effective)::float8 AS amount FROM cloud_cost_daily
		WHERE project_id = ? AND source = 'export' AND resource IN ? AND currency = ? AND day BETWEEN ? AND ?
		GROUP BY day ORDER BY day`, state.ProjectID, keys, state.Currency, firstBefore.Format(dayLayout),
		lastAfter.Format(dayLayout)).Scan(&rows).Error; err != nil || len(rows) == 0 {
		return nil, err
	}
	// The days the export has cost for, up to a day after the window: its last day is still being
	// added to.
	var delivered []time.Time
	if err := db.Raw(`SELECT DISTINCT day FROM cloud_cost_daily WHERE source = 'export' AND project_id = ?
		AND connection_id IN (SELECT connection_id FROM cloud_cost_daily WHERE project_id = ? AND source = 'export'
			AND resource IN ? AND day BETWEEN ? AND ?) AND day BETWEEN ? AND ? ORDER BY day`,
		state.ProjectID, state.ProjectID, keys, firstBefore.Format(dayLayout), lastAfter.Format(dayLayout),
		firstBefore.Format(dayLayout), lastAfter.AddDate(0, 0, 1).Format(dayLayout)).Scan(&delivered).
		Error; err != nil || len(delivered) == 0 {
		return nil, err
	}
	complete := delivered[:len(delivered)-1]
	costs := map[string]float64{}
	for _, row := range rows {
		costs[utcDay(row.Day).Format(dayLayout)] = row.Amount
	}
	// A day the export has without the resource cost nothing: it was off, or gone. A day the export
	// doesn't have says nothing.
	window := func(from, to time.Time) []float64 {
		var days []float64
		for _, day := range complete {
			if day = utcDay(day); !day.Before(from) && !day.After(to) {
				days = append(days, costs[day.Format(dayLayout)])
			}
		}
		return days
	}
	if first := utcDay(rows[0].Day); first.After(firstBefore) {
		firstBefore = first
	}
	before, after := window(firstBefore, lastBefore), window(firstAfter, lastAfter)
	if len(before) < minRealizeDays || len(after) < minRealizeDays {
		return nil, nil
	}
	value := math.Round((medianOf(before)-medianOf(after))*daysPerMonth*100) / 100
	return &value, nil
}
