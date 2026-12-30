package alerting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"obzly/internal/cache"
	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	metrics_promql "obzly/internal/features/metrics/promql"
	spans_core "obzly/internal/features/spans/core"
	"obzly/internal/storage"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	prom_labels "github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"gorm.io/gorm"
)

const (
	// evalTick: how often each shard looks for due rules; a rule runs
	// within this of its interval.
	evalTick = 10 * time.Second
	// evalTimeout bounds one rule's query.
	evalTimeout = 30 * time.Second
	// resolvedKeep: how long a resolved alert stays listed.
	resolvedKeep = 24 * time.Hour
	// maxSeriesPerRule caps the alerts one evaluation can produce.
	maxSeriesPerRule = 500
	// maxPatternSeries: new or spiking patterns a log patterns rule checks,
	// most logs / most extra logs first.
	maxPatternSeries = 100
	// maxPatternLabelLength bounds the pattern label (a template).
	maxPatternLabelLength = 200
	// evalParallelism: rules of one shard evaluated at once, so a few slow
	// queries don't hold up the rest.
	evalParallelism = 8
	// leaseTTL: a worker keeps its shard between ticks, and with it the tails it
	// read, until it stops; if it dies another one starts after this.
	leaseTTL = 30 * time.Second
	// silentTicks: a worker whose brokers don't answer gives its shard up and
	// leaves it to the others for this many ticks.
	silentTicks = 2
	// stopTimeout bounds the wait for a pass to end at shutdown.
	stopTimeout = 5 * time.Second
)

// sample is one series' value from a rule's query. Its notes are labels that describe
// the alert without identifying it, so a changed note keeps the same alert.
type sample struct {
	labels Labels
	value  float64
	notes  Labels
}

// Evaluator runs alert rules on worker replicas, each of
// ALERT_EVAL_SHARDS shards under its own leader lock.
type Evaluator struct {
	repo *repository
	log  *slog.Logger
	now  func() time.Time
	// pending and maxShift: see UsePendingRows.
	pending  map[string]PendingRows
	maxShift time.Duration
	stop     func()
}

// Start runs every shard's loop until ctx ends or Stop.
func (e *Evaluator) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	shards := max(config.GetEnv().AlertEvalShards, 1)
	var loops sync.WaitGroup
	for shard := range shards {
		// Versions before 1.3.11 take the same lock, so while workers are upgraded
		// one that sees only segments and one that sees every row don't take turns
		// firing and resolving an alert.
		name := fmt.Sprintf("alert-eval-%d-of-%d", shard, shards)
		loops.Go(func() { e.loop(ctx, name, evalTick, shard, shards) })
	}
	e.stop = func() {
		cancel()
		ended := make(chan struct{})
		go func() { loops.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(stopTimeout):
		}
	}
}

// Stop ends the loops and hands their shards to other workers. Call it before
// the broker connection closes.
func (e *Evaluator) Stop() {
	if e.stop != nil {
		e.stop()
	}
}

func (e *Evaluator) loop(ctx context.Context, name string, tick time.Duration, shard, shards int) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	lock := leaderlock.New(cache.GetCache(), name, leaseTTL)
	release := func() {
		// ctx has ended when the loop stops.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		if err := lock.Release(ctx); err != nil {
			e.log.Warn("alert evaluation lease not released", "shard", shard, "error", err)
		}
	}
	defer release()
	memory, skip := newShardMemory(), 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		e.dropIdleTails()
		if skip > 0 {
			skip--
			continue
		}
		ran, err := lock.RunHolding(ctx, func(ctx context.Context) error {
			return e.runShard(ctx, tick, shard, shards, memory)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			e.log.Error("alert evaluation failed", "shard", shard, "error", err)
		}
		if errors.Is(err, errBrokersSilent) {
			release()
			skip = silentTicks
		}
		if !ran {
			memory = newShardMemory() // another worker has the rules
		}
	}
}

// runShard evaluates the shard's rules that are due, evalParallelism at
// once. Each rule is claimed first, so a rule another runner already took
// (an overlapping pass) isn't evaluated twice. Log count rules of a project
// that share a short window are read in one scan (evalBatches).
//
// Groups that were slow to read or query are evaluated beside the passes, which
// go on every tick for the other rules meanwhile: with one project far behind,
// every rule used to wait for its refresh and queries, up to minutes.
func (e *Evaluator) runShard(
	ctx context.Context, tick time.Duration, shard, shards int, memory *shardMemory,
) error {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var beside chan error
	for {
		mine, err := e.dueOf(shard, shards)
		pass, slow := memory.split(mine)
		if beside == nil && len(slow) > 0 {
			beside = make(chan error, 1)
			go func() {
				started := time.Now()
				err := e.evaluateDue(ctx, slow, memory)
				memory.notSlowSince(slow, started)
				beside <- err
			}()
		}
		if err == nil {
			err = e.evaluateDue(ctx, pass, memory)
		}
		if beside == nil {
			return err
		}
		if err != nil {
			return errors.Join(err, <-beside)
		}
		select {
		case err := <-beside:
			return err
		case <-ticker.C:
		}
	}
}

// dueOf is the shard's rules that are due.
func (e *Evaluator) dueOf(shard, shards int) ([]*AlertRule, error) {
	rules, err := e.repo.dueRules(e.now())
	if err != nil {
		return nil, err
	}
	var mine []*AlertRule
	for _, rule := range rules {
		if shardOf(rule.ID, shards) == shard {
			mine = append(mine, rule)
		}
	}
	return mine, nil
}

func (e *Evaluator) evaluateDue(ctx context.Context, rules []*AlertRule, memory *shardMemory) error {
	type planned struct {
		rules []*AlertRule
		plan  readPlan
	}
	work := make(chan planned)
	var wg sync.WaitGroup
	for range evalParallelism {
		wg.Go(func() {
			for batch := range work {
				_ = recovery.Error(e.log, "alert-eval", func() error {
					e.judge(ctx, batch.rules, batch.plan)
					return nil
				})
			}
		})
	}
	err := e.planReads(ctx, rules, memory, func(rules []*AlertRule, plan readPlan) {
		for _, batch := range evalBatches(rules) {
			select {
			case work <- planned{batch, plan}:
			case <-ctx.Done():
				return
			}
		}
	})
	close(work)
	wg.Wait()
	return errors.Join(ctx.Err(), err)
}

// claim returns the rules of batch this runner got, and when.
func (e *Evaluator) claim(batch []*AlertRule) (claimed []*AlertRule, at time.Time) {
	at = e.now()
	for _, rule := range batch {
		ok, err := e.repo.claimRule(rule.ID, rule.LastEvalAt, at)
		if err != nil {
			e.log.Error("alert rule claim failed", "ruleId", rule.ID, "error", err)
			continue
		}
		if ok {
			claimed = append(claimed, rule)
		}
	}
	return claimed, at
}

// Evaluate runs one rule now: query, compare, advance each series' state,
// and queue the notifications - states and outbox in one transaction.
func (e *Evaluator) Evaluate(ctx context.Context, rule *AlertRule) error {
	_, err := e.evaluate(ctx, rule, readPlan{})
	return err
}

// evaluate is Evaluate as planned. judged is false, and nothing is recorded,
// when some of the rows couldn't be read.
func (e *Evaluator) evaluate(ctx context.Context, rule *AlertRule, plan readPlan) (judged bool, err error) {
	at, wall := plan.times(e.now())
	queryCtx, cancel := context.WithTimeout(ctx, evalTimeout)
	defer cancel()
	queryCtx, read := plan.context(queryCtx)
	samples, queryErr := e.recovered(rule, func() ([]sample, error) { return e.query(queryCtx, rule, at) })
	if ctx.Err() != nil || read.Missed() {
		return false, nil
	}
	return true, e.record(rule, samples, queryErr, plan, wall)
}

// recovered runs rule's query with a panic as an error: it would end the
// worker, again each time the rule is due.
func (e *Evaluator) recovered(rule *AlertRule, query func() ([]sample, error)) (samples []sample, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			e.log.Error("alert rule query panicked", "ruleId", rule.ID, "type", fmt.Sprintf("%T", recovered),
				"stack", string(debug.Stack()))
			err = errors.New("internal error while running the query")
		}
	}()
	return query()
}

// record advances rule's states from samples read by plan at wall, or
// records queryErr.
func (e *Evaluator) record(
	rule *AlertRule, samples []sample, queryErr error, plan readPlan, wall time.Time,
) error {
	at, _ := plan.times(wall)
	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		var lastError string
		evalAt := wall
		if queryErr != nil {
			// As in Prometheus, a failed evaluation changes no state.
			lastError = queryErr.Error()
			plan.failed(rule, wall)
		} else {
			if err := e.advance(tx, rule, samples, at, wall); err != nil {
				return err
			}
			lastError = plan.done(rule, wall)
			evalAt = plan.evalAt(wall)
		}
		// Not Updates: it would move updated_at, which is when the rule was changed.
		return tx.Model(&AlertRule{}).Where("id = ?", rule.ID).
			UpdateColumns(map[string]any{"last_eval_at": evalAt, "last_error": truncate(lastError, 1000)}).Error
	})
}

// advance applies the state machine: a series past the threshold becomes
// pending, then firing after ForSeconds (notify, and again every
// RepeatSeconds); a firing series no longer past it resolves (notify); a
// pending one is dropped. at is the time the samples are of, which can be
// before now: how long a condition held goes by it, notifications by now.
func (e *Evaluator) advance(tx *gorm.DB, rule *AlertRule, samples []sample, at, now time.Time) error {
	var existing []*AlertState
	if err := tx.Where("rule_id = ?", rule.ID).Find(&existing).Error; err != nil {
		return err
	}
	states := make(map[string]*AlertState, len(existing))
	for _, state := range existing {
		states[state.Fingerprint] = state
	}
	var silences []*Silence
	silencesLoaded := false
	mutedNow := func(labels Labels) (bool, error) {
		if !silencesLoaded {
			// A silence just made works at once; one that just ended still covers
			// what happened in it.
			if err := tx.Where("project_id = ? AND (starts_at <= ? AND ends_at > ? OR starts_at <= ? AND ends_at > ?)",
				rule.ProjectID, now, now, at, at).Find(&silences).Error; err != nil {
				return false, err
			}
			silencesLoaded = true
		}
		return silenced(silences, labels), nil
	}
	writes := stateWrites{saved: map[string]*AlertState{}}
	fired := 0
	lastNotified, reminding := time.Time{}, false
	var firing []*AlertState
	active := map[string]bool{}
	for _, s := range samples {
		if !compare(rule.Comparison, s.value, rule.Threshold) {
			continue
		}
		labels := alertLabels(rule, s.labels)
		fp := fingerprint(labels)
		if active[fp] {
			continue
		}
		active[fp] = true
		for name, value := range s.notes {
			labels[name] = value
		}
		state, ok := states[fp]
		if !ok || state.State == StateResolved {
			state = &AlertState{RuleID: rule.ID, Fingerprint: fp, State: StatePending, ActiveAt: at}
		}
		if state.State == StateFiring && state.LastNotifiedAt != nil {
			if state.LastNotifiedAt.After(lastNotified) {
				lastNotified = *state.LastNotifiedAt
			}
			if severityRank(s.notes["severity"]) > severityRank(state.Labels["severity"]) {
				state.LastNotifiedAt = nil // got worse: notify again
			}
		}
		state.Labels, state.Value, state.UpdatedAt = labels, finite(s.value), now
		if state.State == StatePending && !at.Before(state.ActiveAt.Add(time.Duration(rule.ForSeconds)*time.Second)) {
			state.State, state.FiredAt = StateFiring, &at
			fired++
		}
		if state.State == StateFiring {
			muted, err := mutedNow(labels)
			if err != nil {
				return err
			}
			if muted {
				// Held, not dropped: the first evaluation after the silence
				// (a maintenance window) ends notifies if it still fires.
				if dueToNotify(rule, state, now) {
					state.LastNotifiedAt = nil
				}
			} else {
				firing = append(firing, state)
				reminding = reminding || state.LastNotifiedAt != nil && dueToNotify(rule, state, now)
			}
		}
		if state.State != StateFiring {
			writes.save(state)
		} else {
			states[fp] = state
		}
	}
	var toNotify, resolved []*AlertState
	for _, state := range firing {
		// One reminder covers the whole group instead of one per alert's own clock.
		if dueToNotify(rule, state, now) || rule.GroupAlerts && reminding {
			state.LastNotifiedAt = &now
			toNotify = append(toNotify, state)
		}
	}
	if reminding {
		lastNotified = time.Time{}
	}
	stillFiring := false
	for fp, state := range states {
		if active[fp] {
			if state.State == StateFiring {
				stillFiring = true
				writes.save(state)
			}
			continue
		}
		switch state.State {
		case StatePending:
			writes.remove(state)
		case StateFiring:
			state.State, state.ResolvedAt, state.UpdatedAt = StateResolved, &at, now
			resolved = append(resolved, state)
			writes.save(state)
		case StateResolved:
			if state.ResolvedAt != nil && now.Sub(*state.ResolvedAt) > resolvedKeep {
				writes.remove(state)
			}
		}
	}
	if err := writes.flush(tx, rule.ID); err != nil {
		return err
	}
	if fired > 0 {
		if err := countActivity(tx, rule.ID, now, fired, 0); err != nil {
			return err
		}
	}
	sort.Slice(resolved, func(i, j int) bool { return resolved[i].ActiveAt.Before(resolved[j].ActiveAt) })
	return e.enqueueAll(tx, rule, toNotify, resolved, lastNotified, stillFiring, now)
}

func dueToNotify(rule *AlertRule, state *AlertState, now time.Time) bool {
	if state.LastNotifiedAt == nil {
		return true
	}
	return rule.RepeatSeconds > 0 &&
		!now.Before(state.LastNotifiedAt.Add(time.Duration(rule.RepeatSeconds)*time.Second))
}

// notificationSeverity is the rule's severity, or for a managed rule whose
// series carry their own severity (posture findings, AI budget thresholds),
// that one.
func notificationSeverity(rule *AlertRule, labels Labels) string {
	if rule.ManagedBy != "" {
		if severity, ok := managedSeriesSeverity(labels["severity"]); ok {
			return severity
		}
	}
	return normalizeSeverity(rule.Severity)
}

func (e *Evaluator) query(ctx context.Context, rule *AlertRule, now time.Time) ([]sample, error) {
	from := now.Add(-time.Duration(rule.WindowSeconds) * time.Second)
	switch rule.Source {
	case SourceMetrics:
		return promQLSamples(ctx, rule.ProjectID, rule.Query.PromQL, now)
	case SourceLogs:
		response, err := logs_core.GetLogCoreRepository().
			ExecuteAggregation(ctx, rule.ProjectID, &logs_core.AggregationRequestDTO{
				Query: rule.Query.Logs, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &now},
				GroupField: rule.Query.GroupBy, Limit: maxSeriesPerRule, ScanBudget: config.GetEnv().QueryMaxScanBytes,
			})
		if err != nil {
			return nil, err
		}
		var samples []sample
		for _, bucket := range response.Buckets {
			samples = append(
				samples,
				sample{labels: groupLabels(rule.Query.GroupBy, bucket.GroupKey), value: float64(bucket.Count)},
			)
		}
		if rule.Query.GroupBy == "" && len(samples) == 0 {
			samples = []sample{{labels: Labels{}, value: 0}}
		}
		return samples, nil
	case SourceLogsSQL:
		response, err := logs_core.GetLogCoreRepository().
			ExecuteSQLQueryContext(ctx, rule.ProjectID, &logs_core.ExecuteSQLQueryRequestDTO{
				SQL: rule.Query.SQL, TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &now},
				ScanBudget: config.GetEnv().QueryMaxScanBytes, KeepNonFinite: true,
			})
		if err != nil {
			return nil, err
		}
		if response.Truncated {
			return nil, fmt.Errorf("the query returns more than %d rows; aggregate it to one row per series",
				response.RowCount)
		}
		return sqlSamples(response.Columns, response.Rows)
	case SourceLogPatterns:
		return e.patternSamples(ctx, rule, from, now)
	case SourceTraces:
		metric := spans_core.AggregationMetric(rule.Query.Metric)
		if metric == "" {
			metric = spans_core.AggregationMetricCount
		}
		response, err := spans_core.GetSpanCoreRepository().
			ExecuteAggregation(ctx, rule.ProjectID, &spans_core.AggregationRequestDTO{
				TimeRange:   &spans_core.TimeRangeDTO{From: &from, To: &now},
				ServiceName: rule.Query.ServiceName, OperationName: rule.Query.OperationName,
				RootSpansOnly: rule.Query.RootSpansOnly, GroupField: spans_core.GroupField(rule.Query.GroupBy),
				Metric: metric, Limit: maxSeriesPerRule, ScanBudget: config.GetEnv().QueryMaxScanBytes,
			})
		if err != nil {
			return nil, err
		}
		var samples []sample
		for _, bucket := range response.Buckets {
			samples = append(
				samples,
				sample{labels: groupLabels(rule.Query.GroupBy, bucket.GroupKey), value: bucket.Value},
			)
		}
		countLike := metric == spans_core.AggregationMetricCount || metric == spans_core.AggregationMetricErrorCount
		if rule.Query.GroupBy == "" && len(samples) == 0 && countLike {
			samples = []sample{{labels: Labels{}, value: 0}}
		}
		return samples, nil
	case SourceAICost, SourceCloudCost, SourceCloudPosture, SourceSiteHealth:
		source := map[string]AICostSource{
			SourceAICost: aiCostSource, SourceCloudCost: cloudCostSource, SourceCloudPosture: cloudPostureSource,
			SourceSiteHealth: siteHealthSource,
		}[rule.Source]
		if source == nil {
			return nil, fmt.Errorf("the %s source isn't available on this Site", rule.Source)
		}
		computed, err := source(ctx, rule, now)
		if err != nil {
			return nil, err
		}
		samples := make([]sample, 0, len(computed))
		for _, s := range computed {
			samples = append(samples, sample{labels: s.Labels, value: s.Value, notes: s.Notes})
		}
		if len(samples) > maxSeriesPerRule {
			samples = samples[:maxSeriesPerRule]
		}
		return samples, nil
	}
	return nil, fmt.Errorf("unknown rule source %q", rule.Source)
}

func promQLSamples(ctx context.Context, projectID uuid.UUID, expression string, now time.Time) ([]sample, error) {
	query, err := metrics_promql.NewInstantQuery(ctx, projectID, metrics_promql.NormalizePromQL(expression), now)
	if err != nil {
		return nil, err
	}
	defer query.Close()
	result := query.Exec(ctx)
	if result.Err != nil {
		return nil, result.Err
	}
	switch value := result.Value.(type) {
	case promql.Vector:
		samples := make([]sample, 0, len(value))
		for _, point := range value {
			labels := Labels{}
			point.Metric.Range(func(label prom_labels.Label) {
				if label.Name != "__name__" {
					labels[label.Name] = label.Value
				}
			})
			samples = append(samples, sample{labels: labels, value: point.F})
		}
		if len(samples) > maxSeriesPerRule {
			return nil, fmt.Errorf(
				"query returns %d series; a rule may watch at most %d",
				len(samples),
				maxSeriesPerRule,
			)
		}
		return samples, nil
	case promql.Scalar:
		return []sample{{labels: Labels{}, value: value.V}}, nil
	default:
		return nil, errors.New("the query must return an instant vector or a scalar")
	}
}

func groupLabels(field, key string) Labels {
	if field == "" {
		return Labels{}
	}
	return Labels{field: key}
}

// alertLabels identify an alert: the rule's labels, the series', and its
// name.
func alertLabels(rule *AlertRule, series Labels) Labels {
	labels := Labels{}
	for key, value := range rule.Labels {
		labels[key] = value
	}
	for key, value := range series {
		labels[key] = value
	}
	labels["alertname"] = rule.Name
	return labels
}

func fingerprint(labels Labels) string {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hash := sha256.New()
	for _, key := range keys {
		hash.Write([]byte(key + "\x00" + labels[key] + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil))[:16]
}

// finite is value as JSON can hold it: a rate over nothing is infinite, and
// one such alert would fail its notification and the list of alerts.
func finite(value float64) float64 {
	return max(-math.MaxFloat64, min(math.MaxFloat64, value))
}

func compare(op string, value, threshold float64) bool {
	if math.IsNaN(value) {
		return false
	}
	switch op {
	case ">":
		return value > threshold
	case ">=":
		return value >= threshold
	case "<":
		return value < threshold
	case "<=":
		return value <= threshold
	case "==":
		return value == threshold
	case "!=":
		return value != threshold
	}
	return false
}

func shardOf(id uuid.UUID, shards int) int {
	hash := fnv.New32a()
	hash.Write(id[:])
	return int(hash.Sum32() % uint32(shards))
}

// truncate cuts value to at most limit bytes of valid UTF-8: Postgres
// rejects invalid UTF-8, which would fail every write of the value.
func truncate(value string, limit int) string {
	value = strings.ToValidUTF8(value, "\uFFFD")
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}
