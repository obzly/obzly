package logs_querier

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// patternHistoryTimeout bounds what telling regrouped patterns apart adds to
// a comparison; without an answer they are left out.
const patternHistoryTimeout = 15 * time.Second

// withPatternHistory settles changes against a baseline from before the
// current pattern version: the grown ones with settleGrown, and without the
// dropped ones that only have another hash now. Changes without a sample stay.
// The history is nil when it can't be told.
func (q *LogQuerier) withPatternHistory(
	ctx context.Context, projectID uuid.UUID, request *logs_core.PatternChangesRequestDTO,
	grown, falling []logs_core.PatternChangeDTO, compared logs_core.PatternComparison,
) ([]logs_core.PatternChangeDTO, []logs_core.PatternChangeDTO, *logs_core.PatternHistory) {
	baseFrom, _ := resolveTimeRange(request.Baseline)
	history := q.patternHistory(ctx, projectID, request, grown)
	if history == nil {
		grown, falling = withoutRegrouped(grown, falling, baseFrom)
		return grown, falling, nil
	}
	_, falling = withoutRegrouped(nil, falling, baseFrom)

	var unsampled []logs_core.PatternChangeDTO
	grown = slices.DeleteFunc(grown, func(change logs_core.PatternChangeDTO) bool {
		if change.Sample == "" {
			unsampled = append(unsampled, change)
		}
		return change.Sample == ""
	})
	return append(settleGrown(history, grown, compared), unsampled...), falling, history
}

// unsettledHashes is the PatternHashes of each of changes but those history
// knows enough earlier lines of: they didn't grow.
func (q *LogQuerier) unsettledHashes(
	ctx context.Context, projectID uuid.UUID, request *logs_core.PatternChangesRequestDTO,
	changes []logs_core.PatternChangeDTO, history *logs_core.PatternHistory, compared logs_core.PatternComparison,
) ([][]string, error) {
	var wanted []string
	for _, change := range changes {
		if history != nil {
			if before := history.Counts[change.Hash]; before > 0 &&
				!compared.Spiked(change.Current, change.Baseline+before) {
				continue
			}
		}
		wanted = append(wanted, change.Hash)
	}
	from, to := resolveTimeRange(request.Current)
	known, err := logs_core.PatternVersionHashes(ctx, q, projectID, request.Query, wanted,
		logs_core.CountWindowDTO{From: from, To: to})
	if err != nil {
		return nil, err
	}
	return slices.Collect(maps.Values(known)), nil
}

// without is changes but those of others' patterns.
func without(changes, others []logs_core.PatternChangeDTO) []logs_core.PatternChangeDTO {
	return slices.DeleteFunc(slices.Clone(changes), func(change logs_core.PatternChangeDTO) bool {
		return slices.ContainsFunc(others, func(other logs_core.PatternChangeDTO) bool {
			return other.Hash == change.Hash
		})
	})
}

// countWithPatternHistory is withPatternHistory for a CountOnly request, whose
// changes have no samples. Without an answer only the spikes count.
func (q *LogQuerier) countWithPatternHistory(
	ctx context.Context, projectID uuid.UUID, request *logs_core.PatternChangesRequestDTO,
	response *logs_core.PatternChangesResponseDTO, grown, falling []logs_core.PatternChangeDTO,
	compared logs_core.PatternComparison,
) {
	history := q.patternHistory(ctx, projectID, request, grown)
	if history == nil {
		response.NewCount, response.DropCount = 0, 0
		return
	}
	// One without any line left may only have another hash now.
	falling = slices.DeleteFunc(falling, func(change logs_core.PatternChangeDTO) bool { return change.Current == 0 })
	recountChanges(response, grown, settleGrown(history, grown, compared), falling)
}

// patternHistory is nil when it can't be told: the current range also has
// logs from before the version, or the lookup failed.
func (q *LogQuerier) patternHistory(
	ctx context.Context, projectID uuid.UUID, request *logs_core.PatternChangesRequestDTO,
	grown []logs_core.PatternChangeDTO,
) *logs_core.PatternHistory {
	curFrom, curTo := resolveTimeRange(request.Current)
	baseFrom, baseTo := resolveTimeRange(request.Baseline)
	if _, regrouped := logs_core.PatternBaselineRegrouped(curFrom); regrouped {
		return nil
	}
	var added []string
	for _, change := range grown {
		if change.Change == logs_core.PatternChangeNew {
			added = append(added, change.Hash)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, patternHistoryTimeout)
	defer cancel()
	history, err := logs_core.PatternHistoryOf(ctx, q, projectID, &logs_core.PatternHistoryRequest{
		Query: request.Query,
		Current: logs_core.CountWindowDTO{
			From: curFrom,
			To:   curTo,
		},
		Baseline:   logs_core.CountWindowDTO{From: baseFrom, To: baseTo},
		Added:      added,
		ScanBudget: request.ScanBudget,
	})
	if err != nil {
		logger.GetLogger().Debug("regrouped patterns left out of a comparison",
			slog.String("projectId", projectID.String()), slog.String("error", err.Error()))
		return nil
	}
	return history
}

// settleGrown compares new and rising patterns with the baseline's lines of
// the older patterns that became them: a new one is then a spike or no change
// at all. A new pattern that can't be told is left out.
func settleGrown(
	history *logs_core.PatternHistory, grown []logs_core.PatternChangeDTO, compared logs_core.PatternComparison,
) []logs_core.PatternChangeDTO {
	settled := make([]logs_core.PatternChangeDTO, 0, len(grown))
	for _, change := range grown {
		before := history.Counts[change.Hash]
		isNew := change.Change == logs_core.PatternChangeNew
		if before == 0 {
			if !isNew || history.New[change.Hash] {
				settled = append(settled, change)
			}
			continue
		}
		if isNew && !history.Complete {
			continue
		}
		change.Change = logs_core.PatternChangeSpike
		change.Baseline += before
		change.Ratio = float64(change.Current) / compared.Expected(change.Baseline)
		if compared.Spiked(change.Current, change.Baseline) {
			settled = append(settled, change)
		}
	}
	// New ones first, then the most extra lines.
	slices.SortStableFunc(settled, func(a, b logs_core.PatternChangeDTO) int {
		if (a.Baseline == 0) != (b.Baseline == 0) {
			return cmp.Compare(a.Baseline, b.Baseline)
		}
		return cmp.Compare(float64(b.Current)-compared.Expected(b.Baseline),
			float64(a.Current)-compared.Expected(a.Baseline))
	})
	return settled
}

// recountChanges updates the counts once the listed changes are settled.
func recountChanges(
	response *logs_core.PatternChangesResponseDTO, listed, settled, falling []logs_core.PatternChangeDTO,
) {
	count := func(changes []logs_core.PatternChangeDTO, kind string) int {
		total := 0
		for _, change := range changes {
			if change.Change == kind {
				total++
			}
		}
		return total
	}
	response.NewCount = count(settled, logs_core.PatternChangeNew)
	response.SpikeCount += count(settled, logs_core.PatternChangeSpike) - count(listed, logs_core.PatternChangeSpike)
	response.DropCount = len(falling)
}
