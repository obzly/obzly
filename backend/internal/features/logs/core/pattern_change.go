package logs_core

import (
	"math"
	"slices"
	"time"
)

const (
	// patternSpikeFactor / patternDropFactor: a pattern's lines against the
	// lines expected from its baseline to be a spike / drop.
	patternSpikeFactor = 2.0
	patternDropFactor  = 0.5
	// patternChangeSigmas: how far apart the two counts must be, in standard
	// deviations: 3 lines and then 6 is what a steady pattern does by chance.
	patternChangeSigmas = 3.0
	// minHistoryShare: the least part of a baseline (of its last day, for a
	// longer one with a short window) that must hold logs to compare with it.
	minHistoryShare = 0.2
	// lowerFactor: all lines together against the expected ones to call a
	// window's volume lower, which half (a drop) is too strict for.
	lowerFactor = 0.8
	// anscombe makes the square root of a count vary by the same amount
	// however large the count is.
	anscombe = 0.375
)

// PatternComparison tells which patterns rose or fell between a window (w0,
// current) and its baseline (w1).
type PatternComparison struct {
	// Scale is the window's length against its baseline's.
	Scale    float64
	MinCount int64
	// SpikeFactor above 2 asks for bigger spikes.
	SpikeFactor float64
}

// Expected is the lines a pattern would have in the window at its baseline's rate.
func (c PatternComparison) Expected(baseline int64) float64 { return float64(baseline) * c.Scale }

func (c PatternComparison) Spiked(current, baseline int64) bool {
	return baseline > 0 && current >= c.MinCount && float64(current) >= c.spikeFactor()*c.Expected(baseline) &&
		c.rootGap(current, baseline) >= c.margin()
}

func (c PatternComparison) Dropped(current, baseline int64) bool {
	return c.Expected(baseline) >= float64(c.MinCount) &&
		float64(current) <= patternDropFactor*c.Expected(baseline) && c.rootGap(current, baseline) <= -c.margin()
}

// ClearlyLower tells it of all lines together.
func (c PatternComparison) ClearlyLower(current, baseline int64) bool {
	return float64(current) <= lowerFactor*c.Expected(baseline) && c.rootGap(current, baseline) <= -c.margin()
}

// Spikes is Spiked as a selection, the most extra lines first.
func (c PatternComparison) Spikes(limit int) GroupSelectionDTO {
	where, args := c.spikedSQL("w1")
	return GroupSelectionDTO{
		Where: where, WhereArgs: args,
		OrderBy: "w0 - w1 * ?::DOUBLE DESC", OrderArgs: []any{c.Scale}, Limit: limit,
	}
}

// SpikesAcross is Spikes when PatternVersion started within the baseline,
// whose part since then is w2 and compared by since (nil: too short to tell).
// A pattern without any earlier line may only have had another hash there, so
// it must have spiked against that part too. unsettled are those that didn't.
func (c PatternComparison) SpikesAcross(since *PatternComparison, limit int) (spikes, unsettled GroupSelectionDTO) {
	spikes = c.Spikes(limit)
	unsettled = spikes
	if since == nil {
		spikes.Where += " AND w1 > w2"
		unsettled.Where += " AND w1 = w2"
		return spikes, unsettled
	}
	where, args := since.spikedSQL("w2")
	args = append(slices.Clone(spikes.WhereArgs), args...)
	spikes.Where, spikes.WhereArgs = spikes.Where+" AND (w1 > w2 OR ("+where+"))", args
	unsettled.Where, unsettled.WhereArgs = unsettled.Where+" AND w1 = w2 AND NOT ("+where+")", args
	return spikes, unsettled
}

// spikedSQL is Spiked with the baseline's lines in column.
func (c PatternComparison) spikedSQL(column string) (string, []any) {
	return column + " > 0 AND w0 >= ? AND w0 >= ?::DOUBLE * " + column + " AND " +
			"sqrt(w0::DOUBLE + 0.375) - sqrt((" + column + "::DOUBLE + 0.375) * ?::DOUBLE) >= ?::DOUBLE",
		[]any{c.MinCount, c.spikeFactor() * c.Scale, c.Scale, c.margin()}
}

// Drops is Dropped as a selection, the most missing lines first.
func (c PatternComparison) Drops(limit int) GroupSelectionDTO {
	return GroupSelectionDTO{
		Where: "w1 * ?::DOUBLE >= ? AND w0 <= ?::DOUBLE * w1 AND " +
			"sqrt((w1::DOUBLE + 0.375) * ?::DOUBLE) - sqrt(w0::DOUBLE + 0.375) >= ?::DOUBLE",
		WhereArgs: []any{c.Scale, c.MinCount, patternDropFactor * c.Scale, c.Scale, c.margin()},
		OrderBy:   "w1 * ?::DOUBLE - w0 DESC", OrderArgs: []any{c.Scale}, Limit: limit,
	}
}

func (c PatternComparison) spikeFactor() float64 { return max(c.SpikeFactor, patternSpikeFactor) }

// rootGap is the square roots' difference, whose deviation is
// sqrt(1 + Scale) / 2 when nothing changed.
func (c PatternComparison) rootGap(current, baseline int64) float64 {
	return math.Sqrt(float64(current)+anscombe) - math.Sqrt((float64(baseline)+anscombe)*c.Scale)
}

func (c PatternComparison) margin() float64 { return patternChangeSigmas * math.Sqrt(1+c.Scale) / 2 }

// BaselineScale is current's length against the part of baseline since first,
// the project's first log (zero for none): the time before it says nothing
// about a pattern. ok is false when that part is too short to compare with.
func BaselineScale(current, baseline CountWindowDTO, first time.Time) (scale float64, ok bool) {
	length := func(window CountWindowDTO) time.Duration { return window.To.Sub(window.From) }
	if length(baseline) <= 0 {
		return 1, false
	}
	covered := baseline
	if first.After(baseline.From) {
		covered.From = first
	}
	needed := min(length(baseline), max(length(current), 24*time.Hour))
	if first.IsZero() || float64(length(covered)) < minHistoryShare*float64(needed) {
		return float64(length(current)) / float64(length(baseline)), false
	}
	return float64(length(current)) / float64(length(covered)), true
}
