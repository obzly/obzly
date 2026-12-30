package alerting

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gorm_logger "gorm.io/gorm/logger"
)

// countingLogs counts the log scans run for one project.
type countingLogs struct {
	logs_core.LogRepository
	projectID    uuid.UUID
	aggregations atomic.Int64
	counts       atomic.Int64
}

func (c *countingLogs) ExecuteAggregation(
	ctx context.Context, projectID uuid.UUID, request *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	if projectID == c.projectID {
		c.aggregations.Add(1)
	}
	return c.LogRepository.ExecuteAggregation(ctx, projectID, request)
}

func (c *countingLogs) ExecuteCounts(
	ctx context.Context, projectID uuid.UUID, request *logs_core.CountsRequestDTO,
) ([]int64, error) {
	if projectID == c.projectID {
		c.counts.Add(1)
	}
	return c.LogRepository.ExecuteCounts(ctx, projectID, request)
}

// statementCounter counts the SQL statements run through it.
type statementCounter struct {
	gorm_logger.Interface
	statements atomic.Int64
}

func (s *statementCounter) LogMode(gorm_logger.LogLevel) gorm_logger.Interface { return s }

func (s *statementCounter) Trace(context.Context, time.Time, func() (string, int64), error) {
	s.statements.Add(1)
}

func countLogScans(t *testing.T, projectID uuid.UUID) *countingLogs {
	t.Helper()
	previous := logs_core.GetLogCoreRepository()
	counting := &countingLogs{LogRepository: previous, projectID: projectID}
	logs_core.SetRepository(counting)
	t.Cleanup(func() { logs_core.SetRepository(previous) })
	return counting
}

func condition(field, value string) *logs_core.QueryNode {
	return &logs_core.QueryNode{Type: logs_core.QueryNodeTypeCondition, Condition: &logs_core.ConditionNode{
		Field: field, Operator: logs_core.ConditionOperatorEquals, Value: value,
	}}
}

func (f *fixture) logsRule(t *testing.T, query *logs_core.QueryNode, threshold float64) *AlertRule {
	t.Helper()
	rule := f.rule(t, "", 0, 0)
	rule.Source, rule.Query = SourceLogs, RuleQuery{Logs: query}
	rule.Comparison, rule.Threshold = ">=", threshold
	require.NoError(t, f.repo.saveRule(rule))
	return rule
}

func (f *fixture) seedLogs(t *testing.T) {
	t.Helper()
	now := time.Now().UTC()
	var logs []*logs_core.LogItem
	add := func(n int, level logs_core.LogLevel, service string) {
		for range n {
			logs = append(logs, &logs_core.LogItem{
				ID: uuid.New(), ProjectID: f.projectID, Timestamp: now.Add(-time.Duration(len(logs)) * time.Second),
				Level: level, Message: "Contoso checkout", Fields: map[string]any{"service_name": service},
			})
		}
	}
	add(4, logs_core.LogLevelError, "web")
	add(2, logs_core.LogLevelError, "api")
	add(3, logs_core.LogLevelInfo, "web")
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{f.projectID: logs}))
	require.NoError(t, repository.ForceFlush())
	f.clock = now.Add(time.Second)
}

func (f *fixture) stateOf(t *testing.T, rule *AlertRule) (string, float64) {
	t.Helper()
	states, err := f.repo.states(rule.ID)
	require.NoError(t, err)
	if len(states) == 0 {
		return "", 0
	}
	require.Len(t, states, 1)
	return states[0].State, states[0].Value
}

// Log count rules of a project sharing a window are read in one scan, and
// leave the states one evaluation per rule leaves.
func Test_EvaluateBatch_LogCountRulesSharingAWindow_OneScanSameStates(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.seedLogs(t)
	queries := []struct {
		query     *logs_core.QueryNode
		threshold float64
	}{
		{condition("level", "error"), 3},
		{condition("level", "info"), 5},
		{condition("service_name", "api"), 1},
		{nil, 9},
	}
	var batched, single []*AlertRule
	for _, q := range queries {
		batched = append(batched, f.logsRule(t, q.query, q.threshold))
		single = append(single, f.logsRule(t, q.query, q.threshold))
	}
	scans := countLogScans(t, f.projectID)

	batches := evalBatches(batched)
	require.Len(t, batches, 1)
	f.evaluator.evaluateBatch(context.Background(), batches[0], readPlan{})
	require.Equal(t, int64(1), scans.counts.Load())
	require.Zero(t, scans.aggregations.Load())

	for _, rule := range single {
		require.NoError(t, f.evaluator.Evaluate(context.Background(), rule))
	}
	require.Equal(t, int64(len(single)), scans.aggregations.Load(), "one scan per rule unbatched")

	want := []struct {
		state string
		value float64
	}{{StateFiring, 6}, {"", 0}, {StateFiring, 2}, {StateFiring, 9}}
	for i := range batched {
		state, value := f.stateOf(t, batched[i])
		require.Equal(t, want[i].state, state, "rule %d", i)
		require.Equal(t, want[i].value, value, "rule %d", i)
		singleState, singleValue := f.stateOf(t, single[i])
		require.Equal(t, singleState, state, "rule %d", i)
		require.Equal(t, singleValue, value, "rule %d", i)
	}
	stored, err := f.repo.rule(f.projectID, batched[0].ID)
	require.NoError(t, err)
	require.NotNil(t, stored.LastEvalAt)
	require.Empty(t, stored.LastError)
}

// A rule the batch can't run is evaluated alone, so its error stays its own.
func Test_EvaluateBatch_OneRuleTooComplex_OthersStillEvaluated(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.seedLogs(t)
	deep := condition("level", "error")
	for range 2*logs_core.MaxQueryDepth + 2 {
		deep = &logs_core.QueryNode{Type: logs_core.QueryNodeTypeLogical, Logic: &logs_core.LogicalNode{
			Operator: logs_core.LogicalOperatorAnd, Children: []logs_core.QueryNode{*deep},
		}}
	}
	good := f.logsRule(t, condition("level", "error"), 3)
	bad := f.logsRule(t, deep, 3)

	f.evaluator.evaluateBatch(context.Background(), []*AlertRule{good, bad}, readPlan{})

	state, value := f.stateOf(t, good)
	require.Equal(t, StateFiring, state)
	require.Equal(t, 6.0, value)
	stored, err := f.repo.rule(f.projectID, bad.ID)
	require.NoError(t, err)
	require.Contains(t, stored.LastError, "nests deeper")
	state, _ = f.stateOf(t, bad)
	require.Empty(t, state)
}

func Test_EvalBatches_GroupsLogCountRulesByProjectAndShortWindow(t *testing.T) {
	project, other := uuid.New(), uuid.New()
	rule := func(projectID uuid.UUID, source string, window int, groupBy string) *AlertRule {
		return &AlertRule{ID: uuid.New(), ProjectID: projectID, Source: source, WindowSeconds: window,
			Query: RuleQuery{GroupBy: groupBy}}
	}
	a := rule(project, SourceLogs, 300, "")
	b := rule(project, SourceLogs, 300, "")
	c := rule(project, SourceLogs, 60, "")
	grouped := rule(project, SourceLogs, 300, "service_name")
	long := rule(project, SourceLogs, 3*3600, "")
	long2 := rule(project, SourceLogs, 3*3600, "")
	elsewhere := rule(other, SourceLogs, 300, "")
	metrics := rule(project, SourceMetrics, 300, "")

	batches := evalBatches([]*AlertRule{a, grouped, b, long, c, long2, elsewhere, metrics})

	require.ElementsMatch(t, [][]*AlertRule{
		{grouped}, {long}, {long2}, {metrics}, {a, b}, {c}, {elsewhere},
	}, batches)
}

func Test_EvalBatches_LargeGroup_SplitAtMaxBatchSize(t *testing.T) {
	project := uuid.New()
	var rules []*AlertRule
	for range maxBatchSize + 3 {
		rules = append(rules, &AlertRule{ID: uuid.New(), ProjectID: project, Source: SourceLogs, WindowSeconds: 300})
	}
	batches := evalBatches(rules)
	require.Len(t, batches, 2)
	require.Len(t, batches[0], maxBatchSize)
	require.Len(t, batches[1], 3)
}

func Test_DueRules_OnlyEnabledRulesPastTheirInterval(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	now := time.Now().UTC()
	at := func(ago time.Duration) *time.Time { t := now.Add(-ago); return &t }
	never := f.rule(t, "vector(1)", 0, 0)
	due := f.rule(t, "vector(1)", 0, 0)
	notYet := f.rule(t, "vector(1)", 0, 0)
	disabled := f.rule(t, "vector(1)", 0, 0)
	for _, change := range []struct {
		rule    *AlertRule
		last    *time.Time
		enabled bool
	}{{due, at(16 * time.Second), true}, {notYet, at(5 * time.Second), true}, {disabled, nil, false}} {
		require.NoError(t, storage.GetDb().Model(&AlertRule{}).Where("id = ?", change.rule.ID).
			Updates(map[string]any{"last_eval_at": change.last, "enabled": change.enabled}).Error)
	}

	rules, err := f.repo.dueRules(now)
	require.NoError(t, err)
	var got []uuid.UUID
	for _, rule := range rules {
		if rule.ProjectID == f.projectID {
			got = append(got, rule.ID)
			require.Equal(t, []uuid.UUID{f.channel.ID}, rule.ChannelIDs)
		}
	}
	require.ElementsMatch(t, []uuid.UUID{never.ID, due.ID}, got)
}

// States are written in one statement per evaluation, not one per series:
// 200 series firing then resolving.
func Test_Advance_ManySeries_FewStatements(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "", 0, 0)
	rule.ChannelIDs = nil
	var samples []sample
	for i := range 200 {
		samples = append(samples, sample{labels: Labels{"pod": fmt.Sprintf("web-%d", i)}, value: 1})
	}
	advance := func(samples []sample) int64 {
		counter := &statementCounter{Interface: gorm_logger.Discard}
		db := storage.GetDb().Session(&gorm.Session{Logger: counter})
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			return f.evaluator.advance(tx, rule, samples, f.clock, f.clock)
		}))
		return counter.statements.Load()
	}

	fired := advance(samples)
	states, err := f.repo.states(rule.ID)
	require.NoError(t, err)
	require.Len(t, states, 200)
	for _, state := range states {
		require.Equal(t, StateFiring, state.State)
	}
	var activity int
	require.NoError(t, storage.GetDb().Raw("SELECT fired FROM alert_rule_activity WHERE rule_id = ?", rule.ID).
		Scan(&activity).Error)
	require.Equal(t, 200, activity)

	f.clock = f.clock.Add(time.Minute)
	resolved := advance(nil)
	states, err = f.repo.states(rule.ID)
	require.NoError(t, err)
	require.Len(t, states, 200)
	for _, state := range states {
		require.Equal(t, StateResolved, state.State)
	}
	t.Logf("statements: %d to fire 200 series (was ~402), %d to resolve them (was ~201)", fired, resolved)
	require.LessOrEqual(t, fired, int64(5))
	require.LessOrEqual(t, resolved, int64(3))
}
