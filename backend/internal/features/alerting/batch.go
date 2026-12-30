package alerting

import (
	"context"
	"sort"
	"time"

	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// maxBatchedWindow: log count rules with a window up to this are read
// together. A longer window holds whole hourly partitions the partition
// cache answers, so it stays one aggregation per rule.
const maxBatchedWindow = time.Hour

// maxBatchSize bounds the counts one scan computes.
const maxBatchSize = 50

// stateWrites collects one evaluation's state changes, written in two
// statements instead of one per series.
type stateWrites struct {
	saved   map[string]*AlertState
	removed []string
}

// batchKey groups the rules one scan can answer.
type batchKey struct {
	projectID uuid.UUID
	window    int
}

// evaluateBatch evaluates rules, reading the counts of a batch of log
// count rules in one scan at one time. If that scan fails each rule is
// evaluated on its own, so one bad rule's error stays its own. It returns the
// rules not judged, as some of their rows couldn't be read.
func (e *Evaluator) evaluateBatch(ctx context.Context, rules []*AlertRule, plan readPlan) (missed []*AlertRule) {
	if len(rules) > 1 {
		at, wall := plan.times(e.now())
		readCtx, read := plan.context(ctx)
		counts, err := e.batchCounts(readCtx, rules, at)
		if ctx.Err() != nil || read.Missed() {
			return rules
		}
		if err == nil {
			for i, rule := range rules {
				samples := []sample{{labels: Labels{}, value: float64(counts[i])}}
				if err := e.record(rule, samples, nil, plan, wall); err != nil {
					e.log.Error("alert rule evaluation failed", "ruleId", rule.ID, "error", err)
				}
			}
			return nil
		}
		e.log.Warn("batched alert rule query failed; evaluating the rules one by one",
			"projectId", rules[0].ProjectID, "rules", len(rules), "error", err)
	}
	for _, rule := range rules {
		judged, err := e.evaluate(ctx, rule, plan)
		if err != nil {
			e.log.Error("alert rule evaluation failed", "ruleId", rule.ID, "error", err)
		}
		if !judged {
			missed = append(missed, rule)
		}
	}
	return missed
}

func (e *Evaluator) batchCounts(ctx context.Context, rules []*AlertRule, now time.Time) ([]int64, error) {
	from := now.Add(-time.Duration(rules[0].WindowSeconds) * time.Second)
	queries := make([]*logs_core.QueryNode, len(rules))
	for i, rule := range rules {
		queries[i] = rule.Query.Logs
	}
	queryCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	return logs_core.GetLogCoreRepository().ExecuteCounts(queryCtx, rules[0].ProjectID, &logs_core.CountsRequestDTO{
		Queries: queries, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &now},
		ScanBudget: config.GetEnv().QueryMaxScanBytes,
	})
}

// evalBatches splits rules into the work of one evaluation each: log count
// rules (no group by) of a project with the same short window together,
// every other rule alone.
func evalBatches(rules []*AlertRule) [][]*AlertRule {
	var batches [][]*AlertRule
	grouped := map[batchKey][]*AlertRule{}
	var keys []batchKey
	for _, rule := range rules {
		if !batchable(rule) {
			batches = append(batches, []*AlertRule{rule})
			continue
		}
		key := batchKey{rule.ProjectID, rule.WindowSeconds}
		if _, ok := grouped[key]; !ok {
			keys = append(keys, key)
		}
		grouped[key] = append(grouped[key], rule)
	}
	for _, key := range keys {
		group := grouped[key]
		for len(group) > maxBatchSize {
			batches = append(batches, group[:maxBatchSize])
			group = group[maxBatchSize:]
		}
		batches = append(batches, group)
	}
	return batches
}

func batchable(rule *AlertRule) bool {
	return rule.Source == SourceLogs && rule.Query.GroupBy == "" &&
		time.Duration(rule.WindowSeconds)*time.Second <= maxBatchedWindow
}

func (w *stateWrites) save(state *AlertState) {
	w.saved[state.Fingerprint] = state
}

func (w *stateWrites) remove(state *AlertState) {
	delete(w.saved, state.Fingerprint)
	w.removed = append(w.removed, state.Fingerprint)
}

// flush upserts the saved states and deletes the removed ones.
func (w *stateWrites) flush(tx *gorm.DB, ruleID uuid.UUID) error {
	if len(w.removed) > 0 {
		if err := tx.Where("rule_id = ? AND fingerprint IN ?", ruleID, w.removed).
			Delete(&AlertState{}).Error; err != nil {
			return err
		}
	}
	if len(w.saved) == 0 {
		return nil
	}
	states := make([]*AlertState, 0, len(w.saved))
	for _, state := range w.saved {
		states = append(states, state)
	}
	// A fixed order, so two writers of one rule lock rows in the same order.
	sort.Slice(states, func(i, j int) bool { return states[i].Fingerprint < states[j].Fingerprint })
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "rule_id"}, {Name: "fingerprint"}},
		UpdateAll: true,
	}).CreateInBatches(states, 500).Error
}
