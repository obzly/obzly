package logs_core

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	usualDays = 7
	// usualDaysAlike: one other day like it could be the same incident; the
	// same weekday a week ago is enough, for weekly jobs.
	usualDaysAlike = 2
	// usualShifts: each day is looked at a little earlier and later too, as
	// jobs don't start to the minute. Odd, so that the middle one isn't shifted.
	usualShifts   = 5
	maxUsualShift = 30 * time.Minute
)

// UsualPattern is a pattern that rose or, when Dropped, fell to Current lines.
type UsualPattern struct {
	Hash, Sample string
	Current      int64
	Dropped      bool
	// Expected: the lines its baseline would give; for a dropped one.
	Expected float64
}

type UsualPatternsRequest struct {
	Query      *QueryNode
	Window     CountWindowDTO
	Patterns   []UsualPattern
	ScanBudget int64
}

// UsualPatternsOf tells which patterns do the same at this time of the day on
// other days, as a nightly job does: on 2 of the last 7 days, or a week ago,
// at least half of Current's lines (when Dropped, from over half of Expected
// just before to less).
func UsualPatternsOf(
	ctx context.Context, source PatternSource, projectID uuid.UUID, request *UsualPatternsRequest,
) (map[string]bool, error) {
	from := request.Window.From.Truncate(time.Minute)
	length := request.Window.To.Sub(request.Window.From).Round(time.Minute)
	length = max(length, time.Minute)
	step := max(min(length/2, maxUsualShift).Truncate(time.Minute), time.Minute)
	if len(request.Patterns) == 0 || length+usualShifts/2*step > 24*time.Hour {
		return map[string]bool{}, nil
	}
	var windows []CountWindowDTO
	for day := 1; day <= usualDays; day++ {
		for shift := range usualShifts {
			start := from.Add(-time.Duration(day)*24*time.Hour + time.Duration(shift-usualShifts/2)*step)
			windows = append(windows, CountWindowDTO{From: start, To: start.Add(length - time.Nanosecond)})
		}
	}
	// Logs of a week ago can have an older version's hash.
	hashesOf := map[string][]string{}
	var keys []string
	for _, pattern := range request.Patterns {
		hashes := []string{pattern.Hash}
		if _, regrouped := PatternBaselineRegrouped(windows[len(windows)-usualShifts].From); regrouped &&
			pattern.Sample != "" {
			hashes = append(hashes, PatternHashes(pattern.Sample)...)
			slices.Sort(hashes)
			hashes = slices.Compact(hashes)
		}
		hashesOf[pattern.Hash] = hashes
		keys = append(keys, hashes...)
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	counted, err := source.ExecuteGroupWindows(ctx, projectID, &GroupWindowsRequestDTO{
		Query: request.Query, GroupField: PatternHashField, Keys: keys, Windows: windows,
		Selections: []GroupSelectionDTO{{Limit: len(keys)}}, ScanBudget: request.ScanBudget,
	})
	if err != nil {
		return nil, err
	}
	counts := map[string][]int64{}
	for _, row := range counted.Selections[0].Rows {
		counts[row.Key] = row.Counts
	}

	usual := map[string]bool{}
	for _, pattern := range request.Patterns {
		lines := make([]int64, len(windows))
		for _, hash := range hashesOf[pattern.Hash] {
			for i, count := range counts[hash] {
				lines[i] += count
			}
		}
		alike := 0
		weekAgo := false
		for day := range usualDays {
			ofDay := lines[day*usualShifts : (day+1)*usualShifts]
			var same bool
			if pattern.Dropped {
				same = float64(ofDay[0]) > pattern.Expected/2 && float64(ofDay[usualShifts/2]) <= pattern.Expected/2
			} else {
				same = 2*slices.Max(ofDay) >= pattern.Current
			}
			if same {
				alike++
				weekAgo = day == usualDays-1
			}
		}
		if alike >= usualDaysAlike || weekAgo {
			usual[pattern.Hash] = true
		}
	}
	return usual, nil
}
