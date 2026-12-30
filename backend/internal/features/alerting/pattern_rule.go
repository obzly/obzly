package alerting

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
)

// errNotEnoughLogHistory: shown on the rule until its baseline holds enough
// logs; as with any failed evaluation, its alerts stay as they are.
var errNotEnoughLogHistory = errors.New(
	"waiting for more log history: there are not enough earlier logs yet to tell which patterns are new or spiking")

// patternSamples is one series per new or spiking pattern of rule's window.
func (e *Evaluator) patternSamples(ctx context.Context, rule *AlertRule, from, now time.Time) ([]sample, error) {
	baselineFrom := from.Add(-time.Duration(rule.Query.BaselineSeconds) * time.Second)
	baselineTo := from.Add(-time.Nanosecond)
	request := &logs_core.PatternChangesRequestDTO{
		Query:    rule.Query.Logs,
		Current:  &logs_core.TimeRangeDTO{From: &from, To: &now},
		Baseline: &logs_core.TimeRangeDTO{From: &baselineFrom, To: &baselineTo},
		MinCount: rule.Query.MinCount, Limit: maxPatternSeries, ScanBudget: config.GetEnv().QueryMaxScanBytes,
	}
	if rule.Comparison == ">" || rule.Comparison == ">=" {
		request.SpikeRatio = rule.Threshold
	}
	states, err := e.repo.activeStates(rule.ID)
	if err != nil {
		return nil, err
	}
	request.WithUnsettled = len(states) > 0
	response, err := logs_core.GetLogCoreRepository().ExecutePatternChanges(ctx, rule.ProjectID, request)
	if err != nil {
		return nil, err
	}
	if response.NotEnoughHistory {
		return nil, errNotEnoughLogHistory
	}

	var samples []sample
	var hashes []string
	var starting []logs_core.UsualPattern
	for _, change := range response.Changes {
		if change.Change == logs_core.PatternChangeDrop {
			continue
		}
		labels := Labels{
			"pattern_hash": change.Hash, "change": change.Change,
			"pattern": truncate(change.Pattern, maxPatternLabelLength),
		}
		seenAs := []string{change.Hash}
		if change.Sample != "" {
			seenAs = append(seenAs, logs_core.PatternHashes(change.Sample)...)
		}
		if i := activePattern(states, seenAs); i >= 0 {
			// A new pattern is a spike once the window has moved past its first
			// lines: still the same alert, under the labels it started with.
			labels = patternLabels(states[i].Labels)
			states = slices.Delete(states, i, i+1)
		} else if compare(rule.Comparison, change.Ratio, rule.Threshold) {
			starting = append(starting, logs_core.UsualPattern{
				Hash: change.Hash, Sample: change.Sample, Current: change.Current,
			})
		}
		samples, hashes = append(samples, sample{labels: labels, value: change.Ratio}), append(hashes, change.Hash)
	}
	// Right after an upgrade that regroups patterns nobody can tell whether one
	// is still unusual: that starts no alert, and ends none.
	for _, seenAs := range response.Unsettled {
		if i := activePattern(states, seenAs); i >= 0 {
			samples = append(samples, sample{labels: patternLabels(states[i].Labels), value: states[i].Value})
			hashes = append(hashes, "")
			states = slices.Delete(states, i, i+1)
		}
	}
	usual, err := logs_core.UsualPatternsOf(ctx, logs_core.GetLogCoreRepository(), rule.ProjectID,
		&logs_core.UsualPatternsRequest{
			Query: rule.Query.Logs, Window: logs_core.CountWindowDTO{From: from, To: now}, Patterns: starting,
			ScanBudget: request.ScanBudget,
		})
	if err != nil {
		// Better an alert about a regular job than none.
		e.log.Warn("failed to check a log patterns rule's patterns on other days",
			slog.String("ruleId", rule.ID.String()), slog.String("error", err.Error()))
		return samples, nil
	}
	var kept []sample
	for i, s := range samples {
		if !usual[hashes[i]] {
			kept = append(kept, s)
		}
	}
	return kept, nil
}

// patternLabels is what patternSamples gave an alert, without the rule's labels.
func patternLabels(labels Labels) Labels {
	return Labels{
		"pattern_hash": labels["pattern_hash"], "change": labels["change"], "pattern": labels["pattern"],
	}
}

// activePattern is the index of the pending or firing alert on a pattern, given
// its hash in each pattern version, or -1.
func activePattern(states []*AlertState, hashes []string) int {
	for _, hash := range hashes {
		for _, wanted := range []string{StateFiring, StatePending} {
			i := slices.IndexFunc(states, func(state *AlertState) bool {
				return state.State == wanted && state.Labels["pattern_hash"] == hash
			})
			if i >= 0 {
				return i
			}
		}
	}
	return -1
}
