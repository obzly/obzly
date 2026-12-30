package alerting

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"obzly/internal/broker"
	"obzly/internal/cache"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/util/leaderlock"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// fakePending is the brokers' side of the evaluator: the project's oldest
// pending batch arrived at oldest (zero: none is pending).
type fakePending struct {
	mu                   sync.Mutex
	oldest               time.Time
	err                  error
	complete, overBudget bool
	probes, refreshes    int
	idleChecks           int
	// slow: how long the brokers take to answer.
	slow time.Duration
	// held, when set, holds every Refresh until it is closed.
	held chan struct{}
}

func (p *fakePending) OldestPending(context.Context, uuid.UUID) (time.Time, bool, error) {
	time.Sleep(p.slow)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probes++
	return p.oldest, !p.oldest.IsZero(), p.err
}

func (p *fakePending) Refresh(context.Context, uuid.UUID) (complete, overBudget bool) {
	time.Sleep(p.slow)
	if p.held != nil {
		<-p.held
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshes++
	return p.complete, p.overBudget
}

func (p *fakePending) DropIdle(time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idleChecks++
}

func (p *fakePending) probed() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.probes
}

func (p *fakePending) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

// halfReadLogs is a log repository whose tail can't give every pending row to
// the queries that want them.
type halfReadLogs struct{ logs_core.LogRepository }

type halfReadTail struct{ segments.TailSource }

func (halfReadTail) MayHoldRows(context.Context, uuid.UUID, time.Time) bool { return true }

func (halfReadTail) TailFiles(context.Context, uuid.UUID, string, time.Time, []uint64) ([]segments.TailFile, bool) {
	return nil, false
}

func (r halfReadLogs) ExecuteAggregation(
	ctx context.Context, projectID uuid.UUID, request *logs_core.AggregationRequestDTO,
) (*logs_core.AggregationResponseDTO, error) {
	segments.AppendTailNoting(ctx, segments.OnRequest(halfReadTail{}), projectID, "logs", nil,
		*request.TimeRange.From, *request.TimeRange.To, nil)
	return r.LogRepository.ExecuteAggregation(ctx, projectID, request)
}

func (r halfReadLogs) ExecuteCounts(
	ctx context.Context, projectID uuid.UUID, request *logs_core.CountsRequestDTO,
) ([]int64, error) {
	segments.AppendTailNoting(ctx, segments.OnRequest(halfReadTail{}), projectID, "logs", nil,
		*request.TimeRange.From, *request.TimeRange.To, nil)
	return r.LogRepository.ExecuteCounts(ctx, projectID, request)
}

func Test_EvaluateDue_JudgesRulesAsOfATimeWhoseRowsCanAllBeRead(t *testing.T) {
	cases := map[string]struct {
		oldestAge            time.Duration // 0: none pending
		shift                time.Duration
		interval             int
		complete, overBudget bool
		wantAgo              time.Duration
		wantRefreshes        int
		wantNote             string
	}{
		"nothing pending":         {0, time.Minute, 60, false, false, 0, 0, ""},
		"recent batch":            {20 * time.Second, time.Minute, 60, false, false, 22 * time.Second, 0, ""},
		"old batch":               {5 * time.Minute, time.Minute, 60, true, false, 2 * time.Second, 1, ""},
		"no older than the rule":  {20 * time.Second, time.Minute, 15, true, false, 2 * time.Second, 1, ""},
		"SERVICE_MODE=all":        {time.Second, 0, 60, true, false, 2 * time.Second, 1, ""},
		"pending rows not read":   {5 * time.Minute, time.Minute, 60, false, false, 302 * time.Second, 1, "evaluated as of"},
		"more than a tail can be": {5 * time.Minute, time.Minute, 60, false, true, 302 * time.Second, 1, "evaluated as of"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "https://example.com/hook", newSender())
			rule := f.rule(t, "time()", 0, 0) // its value is the time it is judged at
			rule.IntervalSeconds = tc.interval
			require.NoError(t, f.repo.saveRule(rule))
			pending := &fakePending{complete: tc.complete, overBudget: tc.overBudget}
			if tc.oldestAge > 0 {
				pending.oldest = f.clock.Add(-tc.oldestAge)
			}
			f.usePending(pending, tc.shift)
			memory := newShardMemory()
			f.hasWaited(t, memory, rule)

			stored := f.pass(t, memory, rule)

			require.WithinDuration(t, f.clock.Add(-tc.wantAgo), f.judgedAt(t, rule), 2*time.Millisecond)
			require.Equal(t, tc.wantRefreshes, pending.refreshes)
			require.Contains(t, stored.LastError, tc.wantNote)
			require.Equal(t, tc.wantNote == "", stored.LastError == "", stored.LastError)
			require.WithinDuration(t, f.clock, *stored.LastEvalAt, time.Millisecond, "the interval goes by the clock")
			states, err := f.repo.states(rule.ID)
			require.NoError(t, err)
			require.WithinDuration(t, f.clock.Add(-tc.wantAgo), *states[0].FiredAt, time.Millisecond)
			require.WithinDuration(t, f.clock, *states[0].LastNotifiedAt, time.Millisecond)
		})
	}
}

// When all that can be read is older than what a rule was judged at before, it
// waits: going back in time could resolve and fire an alert again.
func Test_EvaluateDue_OnlyOlderRowsReadable_RuleWaits(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	pending := &fakePending{}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	before := f.pass(t, memory, rule)
	judged := f.judgedAt(t, rule)

	pending.oldest = f.clock.Add(-time.Second) // stored just before the last pass, not seen by it
	for range 3 {
		f.clock = f.clock.Add(time.Minute)
		stored := f.pass(t, memory, rule)
		require.Equal(t, before.LastEvalAt, stored.LastEvalAt, "still due")
		require.Contains(t, stored.LastError, "not evaluated")
		require.Equal(t, judged, f.judgedAt(t, rule))
	}
	// Another worker, which knows only last_eval_at, waits as well.
	f.clock = f.clock.Add(time.Minute)
	pending.oldest = before.LastEvalAt.Add(-time.Minute)
	require.Equal(t, before.LastEvalAt, f.pass(t, newShardMemory(), rule).LastEvalAt)

	pending.complete = true
	stored := f.pass(t, memory, rule)
	require.Empty(t, stored.LastError)
	require.WithinDuration(t, f.clock.Add(-arrivalMargin), f.judgedAt(t, rule), 2*time.Millisecond)
}

// The first refresh after a worker start with a backlog is mostly cut off, and
// succeeds seconds later. A new or changed rule was judged by the old rows
// meanwhile, and fired for what was long over.
func Test_EvaluateDue_NewRuleAndOnlyOldRowsReadable_WaitsForNewerOnes(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	pending := &fakePending{oldest: f.clock.Add(-15 * time.Minute)}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	waits := func() {
		t.Helper()
		stored := f.pass(t, memory, rule)
		require.Nil(t, stored.LastEvalAt, "still due")
		require.Contains(t, stored.LastError, "not evaluated")
		states, err := f.repo.states(rule.ID)
		require.NoError(t, err)
		require.Empty(t, states)
	}

	waits()
	f.clock = f.clock.Add(firstJudgementWait - time.Second)
	waits()

	pending.complete = true
	stored := f.pass(t, memory, rule)
	require.Empty(t, stored.LastError)
	require.WithinDuration(t, f.clock.Add(-arrivalMargin), f.judgedAt(t, rule), 2*time.Millisecond)
	require.Empty(t, memory.waiting)
}

// Rows that stay unreadable must not keep a new rule from ever being judged.
func Test_EvaluateDue_NewRuleAndNewerRowsStayUnreadable_IsJudgedByTheOldOnes(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	oldest := f.clock.Add(-15 * time.Minute)
	f.usePending(&fakePending{oldest: oldest}, time.Minute)
	memory := newShardMemory()

	require.Nil(t, f.pass(t, memory, rule).LastEvalAt)
	f.clock = f.clock.Add(firstJudgementWait)
	stored := f.pass(t, memory, rule)

	require.NotNil(t, stored.LastEvalAt)
	require.Contains(t, stored.LastError, "evaluated as of")
	require.WithinDuration(t, oldest.Add(-arrivalMargin), f.judgedAt(t, rule), 2*time.Millisecond)
}

// A failed query judges nothing: the rule waits on, but not longer in all. Once
// it is changed it is a new rule, which waits from then.
func Test_EvaluateDue_NewRuleFailsThenChanged_WaitsAgain(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "sum(", 0, 0)
	f.usePending(&fakePending{oldest: f.clock.Add(-15 * time.Minute)}, time.Minute)
	memory := newShardMemory()
	next := func(after time.Duration) *AlertRule {
		t.Helper()
		f.clock = f.clock.Add(after)
		return f.pass(t, memory, rule)
	}

	require.Nil(t, next(0).LastEvalAt)
	failed := next(firstJudgementWait)
	require.NotNil(t, failed.LastEvalAt)
	require.NotContains(t, failed.LastError, "evaluated")
	require.True(t, failed.UpdatedAt.Equal(f.reload(t, rule).UpdatedAt))
	require.NotContains(t, next(time.Minute).LastError, "not evaluated", "it has waited")

	rule = f.reload(t, rule)
	rule.Query, rule.UpdatedAt, rule.LastEvalAt = RuleQuery{PromQL: "vector(1)"}, f.clock, nil
	require.NoError(t, f.repo.saveRule(rule))
	require.Contains(t, next(0).LastError, "not evaluated")
	require.Contains(t, next(firstJudgementWait-time.Second).LastError, "not evaluated")
	require.Contains(t, next(time.Second).LastError, "evaluated as of")
}

// The first query read new rows but failed, and at the next pass only old ones
// can be read: the rule still has no judgement to fall back on.
func Test_EvaluateDue_FirstQueryFailedThenOnlyOldRowsReadable_Waits(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "sum(", 0, 0)
	pending := &fakePending{oldest: f.clock.Add(-15 * time.Minute), complete: true}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	failed := f.pass(t, memory, rule)
	require.NotNil(t, failed.LastEvalAt)
	require.NotContains(t, failed.LastError, "not evaluated")

	pending.complete = false
	f.clock = f.clock.Add(time.Minute)

	require.Contains(t, f.pass(t, memory, rule).LastError, "not evaluated")
	f.clock = f.clock.Add(firstJudgementWait)
	require.NotContains(t, f.pass(t, memory, rule).LastError, "not evaluated")
}

// Evaluating a rule doesn't change it.
func Test_EvaluateDue_RuleJudged_KeepsWhenItWasChanged(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "vector(1)", 0, 0)
	before := f.reload(t, rule).UpdatedAt

	stored := f.pass(t, newShardMemory(), rule)

	require.NotNil(t, stored.LastEvalAt)
	require.True(t, stored.UpdatedAt.Equal(before))
}

// The brokers not answering says nothing about the rows: an alert neither fires
// nor resolves, and even a rule that runs once a day is due at the next tick.
func Test_EvaluateDue_BrokersDontAnswer_KeepsStatesAndStaysDue(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	firing := f.rule(t, "vector(1)", 0, 0)
	pending := &fakePending{}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	f.pass(t, memory, firing)
	firing.Query = RuleQuery{PromQL: "vector(0)"} // would resolve
	require.NoError(t, f.repo.saveRule(firing))
	daily := f.rule(t, "vector(1)", 0, 0)
	daily.IntervalSeconds = 24 * 3600
	require.NoError(t, f.repo.saveRule(daily))

	f.clock = f.clock.Add(time.Minute)
	pending.fail(errors.New("no responders"))
	err := f.passErr(t, memory, firing, daily)

	require.ErrorIs(t, err, errBrokersSilent)
	require.Equal(t, 4, pending.probes, "one probe for the project's rules, then one for each other signal")
	state, _ := f.stateOf(t, firing)
	require.Equal(t, StateFiring, state)
	state, _ = f.stateOf(t, daily)
	require.Empty(t, state)
	due, err := f.repo.dueRules(f.clock)
	require.NoError(t, err)
	for _, rule := range []*AlertRule{firing, daily} {
		require.Contains(t, ruleIDs(due), rule.ID)
		require.Contains(t, f.reload(t, rule).LastError, "brokers didn't answer")
	}

	f.clock = f.clock.Add(evalTick)
	pending.fail(nil)
	require.NoError(t, f.passErr(t, memory, firing, daily))
	state, _ = f.stateOf(t, firing)
	require.Equal(t, StateResolved, state)
	state, _ = f.stateOf(t, daily)
	require.Equal(t, StateFiring, state)
	require.Empty(t, f.reload(t, daily).LastError)
}

// The state a rule has comes from a time the next worker doesn't know. One that
// can only read older rows waits: it resolved the alert, and fired it again once
// it could read the newer ones.
func Test_EvaluateDue_HandedOverWhileRowsCantBeRead_AlertKeepsItsState(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "vector(1)", 0, 0)
	since := f.clock.Add(-10 * time.Second)
	rule.Query = RuleQuery{PromQL: fmt.Sprintf("vector(time() > bool %d)", since.Unix())}
	rule.IntervalSeconds = 60
	require.NoError(t, f.repo.saveRule(rule))
	pending := &fakePending{oldest: f.clock.Add(-5 * time.Minute), complete: true}
	f.usePending(pending, time.Minute)
	first := f.pass(t, newShardMemory(), rule)
	state, _ := f.stateOf(t, rule)
	require.Equal(t, StateFiring, state)

	f.clock = f.clock.Add(61 * time.Second)
	pending.complete, pending.oldest = false, first.LastEvalAt.Add(-40*time.Second)
	memory := newShardMemory()
	stored := f.pass(t, memory, rule)
	require.Contains(t, stored.LastError, "not evaluated")
	require.Equal(t, first.LastEvalAt, stored.LastEvalAt)
	state, _ = f.stateOf(t, rule)
	require.Equal(t, StateFiring, state)

	pending.complete = true
	require.Empty(t, f.pass(t, memory, rule).LastError)
	state, _ = f.stateOf(t, rule)
	require.Equal(t, StateFiring, state)
	require.Len(t, f.outbox(t), 1, "one notification")
}

// A failing query leaves a rule judged at the time it was before, so while
// workers are behind it isn't held back until they have caught up.
func Test_EvaluateDue_QueryFailedWhileBehind_IsTriedAgain(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	pending := &fakePending{oldest: f.clock.Add(-10 * time.Minute)}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	f.hasWaited(t, memory, rule)
	f.pass(t, memory, rule)
	query := func(promql string) {
		// Not saveRule: a changed rule is judged anew.
		require.NoError(t, storage.GetDb().Model(&AlertRule{}).Where("id = ?", rule.ID).
			Update("query", RuleQuery{PromQL: promql}).Error)
	}
	next := func() *AlertRule {
		f.clock, pending.oldest = f.clock.Add(time.Minute), pending.oldest.Add(time.Minute)
		return f.pass(t, memory, rule)
	}

	query("time(")
	require.NotContains(t, next().LastError, "evaluated")
	query("time()")
	require.Contains(t, next().LastError, "evaluated as of")

	require.WithinDuration(t, pending.oldest.Add(-arrivalMargin), f.judgedAt(t, rule), 2*time.Millisecond)
}

// A stream without a leader says nothing about the other signals: their rules go
// on, and stay with this worker also in a pass with only the silent signal's.
func Test_EvaluateDue_OneSignalSilent_OthersAreJudgedAndStayHere(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	metrics := f.rule(t, "vector(1)", 0, 0)
	traces := f.rule(t, "", 0, 0)
	traces.Source, traces.Query = SourceTraces, RuleQuery{Metric: "count"}
	require.NoError(t, f.repo.saveRule(traces))
	answering, silent := &fakePending{}, &fakePending{err: errors.New("no responders")}
	f.evaluator.UsePendingRows(map[string]PendingRows{
		broker.SignalMetrics: answering, broker.SignalSpans: silent,
	}, time.Minute)
	memory := newShardMemory()

	require.NoError(t, f.passErr(t, memory, metrics, traces))
	state, _ := f.stateOf(t, metrics)
	require.Equal(t, StateFiring, state)
	require.Contains(t, f.reload(t, traces).LastError, "brokers didn't answer")

	require.NoError(t, f.passErr(t, memory, traces))
	answering.fail(errors.New("no responders"))
	require.ErrorIs(t, f.passErr(t, memory, traces), errBrokersSilent)
}

// With one project far behind, its refresh and queries made passes last up to a
// minute, and every other rule waited for them.
func Test_RunShard_GroupSlowToRead_OtherRulesGoOnEveryTick(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	quiet := f.rule(t, "vector(1)", 0, 0)
	behind := f.rule(t, "", 0, 0)
	behind.Source, behind.Query = SourceTraces, RuleQuery{Metric: "count"}
	require.NoError(t, f.repo.saveRule(behind))
	slow := &fakePending{oldest: f.clock.Add(-5 * time.Minute), overBudget: true, held: make(chan struct{})}
	f.evaluator.UsePendingRows(map[string]PendingRows{
		broker.SignalMetrics: &fakePending{}, broker.SignalSpans: slow,
	}, time.Minute)
	memory := newShardMemory()
	f.hasWaited(t, memory, behind)
	memory.took(groupOf(behind), slowGroup+time.Second)
	ended := make(chan error, 1)
	go func() { ended <- f.evaluator.runShard(context.Background(), 20*time.Millisecond, 0, 1, memory) }()
	evaluated := func(rule *AlertRule) func() bool {
		return func() bool { return f.reload(t, rule).LastEvalAt != nil }
	}

	require.Eventually(t, evaluated(quiet), 10*time.Second, 20*time.Millisecond)
	later := f.rule(t, "vector(2)", 0, 0)
	require.Eventually(t, evaluated(later), 10*time.Second, 20*time.Millisecond, "a later tick")
	require.False(t, evaluated(behind)())
	require.Empty(t, ended)

	close(slow.held)
	require.NoError(t, <-ended)
	require.True(t, evaluated(behind)())
	pass, beside := memory.split([]*AlertRule{quiet, behind})
	require.Equal(t, []*AlertRule{quiet}, pass)
	require.Equal(t, []*AlertRule{behind}, beside, "over the budget still")
}

func Test_ShardMemory_GroupNoLongerSlow_IsBackInThePass(t *testing.T) {
	memory := newShardMemory()
	rule := &AlertRule{ProjectID: uuid.New(), Source: SourceLogs}
	started := time.Now()
	memory.took(groupOf(rule), slowGroup+time.Second)

	memory.notSlowSince([]*AlertRule{rule}, started)
	_, slow := memory.split([]*AlertRule{rule})
	require.Len(t, slow, 1, "slow this time too")

	memory.took(groupOf(rule), slowGroup)
	memory.notSlowSince([]*AlertRule{rule}, time.Now())
	pass, _ := memory.split([]*AlertRule{rule})
	require.Len(t, pass, 1)
}

// With brokers that take 1.5 s an answer, one pass took a minute: projects were
// asked about one after another, and a quiet one's rules waited for them all.
func Test_PlanReads_SlowBrokers_PassStaysShort(t *testing.T) {
	const slow = 1500 * time.Millisecond
	plan := func(t *testing.T, projects int, pending *fakePending, memory *shardMemory) (
		ran map[uuid.UUID]time.Duration, took time.Duration,
	) {
		t.Helper()
		e := &Evaluator{now: time.Now, maxShift: time.Minute, pending: map[string]PendingRows{
			broker.SignalMetrics: pending,
		}}
		rules := make([]*AlertRule, projects)
		for i := range rules {
			// Its error is noted already, so postponing it writes nothing.
			rules[i] = &AlertRule{ID: uuid.New(), ProjectID: uuid.New(), Source: SourceMetrics, IntervalSeconds: 60,
				LastError: "not evaluated: the brokers answered too slowly to read new rows"}
		}
		memory.oldest[rowGroup{broker.SignalMetrics, rules[0].ProjectID}] = time.Now().Add(-10 * time.Second)
		ran, started := map[uuid.UUID]time.Duration{}, time.Now()
		require.NoError(t, e.planReads(context.Background(), rules, memory, func(rules []*AlertRule, _ readPlan) {
			for _, rule := range rules {
				ran[rule.ID] = time.Since(started)
			}
		}))
		require.Contains(t, ran, rules[0].ID)
		require.Zero(t, ran[rules[0].ID], "known to have only recent rows: nothing to wait for")
		return ran, time.Since(started)
	}

	t.Run("asked about at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ran, took := plan(t, 28, &fakePending{slow: slow}, newShardMemory())
			require.Len(t, ran, 28)
			require.LessOrEqual(t, took, 4*slow)
		})
	})
	t.Run("too many for one pass", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ran, took := plan(t, 300, &fakePending{slow: slow}, newShardMemory())
			require.Greater(t, len(ran), 50)
			require.Less(t, len(ran), 300)
			require.LessOrEqual(t, took, probeBudget+slow)
		})
	})
	t.Run("refreshes that get nowhere", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pending := &fakePending{slow: probeTimeout + time.Second, oldest: time.Now().Add(-time.Hour)}
			ran, _ := plan(t, 9, pending, newShardMemory())
			require.Len(t, ran, 9)
			require.Equal(t, maxSlowOfSignal, pending.refreshes, "the others don't wait for as long")
		})
	})
}

// slowRows is the brokers' side of some projects, whose rows are all an hour old:
// a refresh takes took, and gets the rows unless it was cut off at refreshWait.
type slowRows struct {
	PendingRows
	took      map[uuid.UUID]time.Duration
	refreshed map[uuid.UUID]int
	mu        *sync.Mutex
}

// refreshWait is how long a worker's tail waits for a refresh.
const refreshWait = 10 * time.Second

func (r slowRows) OldestPending(context.Context, uuid.UUID) (time.Time, bool, error) {
	return time.Now().Add(-time.Hour), true, nil
}

func (r slowRows) Refresh(_ context.Context, project uuid.UUID) (complete, overBudget bool) {
	r.mu.Lock()
	r.refreshed[project]++
	took := r.took[project]
	r.mu.Unlock()
	time.Sleep(min(took, refreshWait))
	return took < refreshWait, false
}

// slowPass plans one pass over a rule of each signal for each project in took,
// and returns the plan of each group.
func slowPass(t *testing.T, memory *shardMemory, took map[string]map[uuid.UUID]time.Duration) (
	plans map[rowGroup]readPlan, refreshed map[rowGroup]int, lasted time.Duration,
) {
	t.Helper()
	e := &Evaluator{now: time.Now, maxShift: time.Minute, pending: map[string]PendingRows{}}
	sources := map[string]string{
		broker.SignalLogs: SourceLogs, broker.SignalSpans: SourceTraces, broker.SignalMetrics: SourceMetrics,
	}
	var rules []*AlertRule
	mu := &sync.Mutex{}
	for signal, projects := range took {
		e.pending[signal] = slowRows{took: projects, refreshed: map[uuid.UUID]int{}, mu: mu}
		for project := range projects {
			rules = append(rules, &AlertRule{ID: uuid.New(), ProjectID: project, Source: sources[signal],
				IntervalSeconds: 60})
		}
	}
	plans, refreshed = map[rowGroup]readPlan{}, map[rowGroup]int{}
	started := time.Now()
	require.NoError(t, e.planReads(context.Background(), rules, memory, func(rules []*AlertRule, plan readPlan) {
		for _, rule := range rules {
			require.NotContains(t, plans, groupOf(rule))
			plans[groupOf(rule)] = plan
		}
	}))
	lasted = time.Since(started)
	require.Len(t, plans, len(rules), "every rule is judged")
	for signal, rows := range e.pending {
		for project, count := range rows.(slowRows).refreshed {
			refreshed[rowGroup{signal, project}] = count
		}
	}
	return plans, refreshed, lasted
}

// One refresh that took too long ended all others of its pass: on a worker just
// started the rules of every project were judged on rows minutes old.
func Test_PlanReads_OneProjectSlow_OthersAreReadInTheSamePass(t *testing.T) {
	for name, slowSignals := range map[string][]string{
		"in one signal":  {broker.SignalLogs},
		"in all signals": {broker.SignalLogs, broker.SignalSpans, broker.SignalMetrics},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for range 20 { // groups go in map order
					behind := uuid.New()
					took := map[string]map[uuid.UUID]time.Duration{
						broker.SignalLogs: {}, broker.SignalSpans: {}, broker.SignalMetrics: {},
					}
					for _, signal := range slowSignals {
						took[signal][behind] = time.Minute
					}
					for range 8 {
						project := uuid.New()
						for _, projects := range took {
							projects[project] = time.Second
						}
					}

					plans, _, lasted := slowPass(t, newShardMemory(), took)

					for group, plan := range plans {
						require.Equal(t, group.projectID != behind, plan.pending, "%v", group)
					}
					require.LessOrEqual(t, lasted, refreshBudget+refreshWait)
				}
			})
		})
	}
}

// A stream that is slow for every project doesn't take new rows from the rules
// on the other signals.
func Test_PlanReads_OneSignalSlow_OtherSignalsAreRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 20 {
			took := map[string]map[uuid.UUID]time.Duration{
				broker.SignalLogs: {}, broker.SignalSpans: {}, broker.SignalMetrics: {},
			}
			for range 8 {
				project := uuid.New()
				took[broker.SignalLogs][project] = time.Minute
				took[broker.SignalSpans][project] = 500 * time.Millisecond
				took[broker.SignalMetrics][project] = 500 * time.Millisecond
			}

			plans, _, _ := slowPass(t, newShardMemory(), took)

			for group, plan := range plans {
				require.Equal(t, group.signal != broker.SignalLogs, plan.pending, "%v", group)
			}
		}
	})
}

// With brokers slow for all, a pass gives up after a few projects. The next one
// starts with those it left out, which are due again at once.
func Test_PlanReads_EveryProjectSlow_PassStaysShortAndTheNextGoesOnWithTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 20 {
			took := map[string]map[uuid.UUID]time.Duration{
				broker.SignalLogs: {}, broker.SignalSpans: {}, broker.SignalMetrics: {},
			}
			for range 9 {
				project := uuid.New()
				for _, projects := range took {
					projects[project] = time.Minute
				}
			}
			memory, tried, passes := newShardMemory(), map[rowGroup]bool{}, 0
			for ; len(tried) < 27; passes++ {
				plans, refreshed, lasted := slowPass(t, memory, took)

				require.LessOrEqual(t, lasted, 2*refreshWait)
				for group, plan := range plans {
					require.False(t, plan.pending)
					if refreshed[group] > 0 {
						tried[group] = true
					} else {
						require.True(t, plan.again)
					}
				}
			}
			require.LessOrEqual(t, passes, 12, "at least two or three others each time")
		}
	})
}

// A refresh cut off goes on, and mostly has the rows at the next pass. One cut off
// again held up every other on a worker, whose tails share one gate, at each pass.
func Test_PlanReads_RefreshCutOff_IsTriedAgainAtOnceThenPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		project := uuid.New()
		group, memory := rowGroup{broker.SignalLogs, project}, newShardMemory()
		pass := func(took time.Duration) (again bool, refreshes int) {
			plans, refreshed, _ := slowPass(t, memory, map[string]map[uuid.UUID]time.Duration{
				broker.SignalLogs: {project: took},
			})
			return plans[group].again, refreshed[group]
		}
		expect := func(took time.Duration, wantAgain bool, wantRefreshes int) {
			t.Helper()
			again, refreshes := pass(took)
			require.Equal(t, wantAgain, again)
			require.Equal(t, wantRefreshes, refreshes)
		}

		expect(time.Minute, true, 1)
		expect(time.Minute, false, 1)
		expect(time.Second, false, 0)
		time.Sleep(overBudgetPause)
		expect(time.Second, false, 1)
		expect(time.Minute, true, 1)
	})
}

// One that had to wait for another's refresh may be fast by itself.
func Test_PlanReads_CutOffBesideASlowRefresh_IsNotPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		memory := newShardMemory()
		took := map[string]map[uuid.UUID]time.Duration{
			broker.SignalLogs: {uuid.New(): time.Minute, uuid.New(): time.Minute},
		}

		slowPass(t, memory, took)
		require.Empty(t, memory.paused)
		_, refreshed, _ := slowPass(t, memory, took)

		require.Len(t, refreshed, 2)
		require.Len(t, memory.paused, 1, "only the first of the two")
	})
}

// A rule judged without rows that may be readable a moment later used to wait
// its whole interval for them.
func Test_Judge_NewerRowsMayBeReadableSoon_RuleIsDueAgainButNeverGoesBack(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	stored, memory := f.clock.Add(-5*time.Minute), newShardMemory()
	f.hasWaited(t, memory, rule)

	f.evaluator.judge(context.Background(), []*AlertRule{f.reload(t, rule)},
		readPlan{at: stored, again: true, memory: memory})

	require.WithinDuration(t, stored, f.judgedAt(t, rule), 2*time.Millisecond)
	rule = f.reload(t, rule)
	require.Contains(t, rule.LastError, "evaluated as of")
	due, err := f.repo.dueRules(f.clock)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{rule.ID}, ruleIDs(due))
	for name, holder := range map[string]*shardMemory{"this worker": memory, "another worker": newShardMemory()} {
		require.False(t, holder.allows(rule, stored.Add(-time.Second)), name)
		require.True(t, holder.allows(rule, stored.Add(time.Second)), name)
	}
}

// Left out by several passes, a rule is due at each, and was queried at each for a
// few more rows, by a worker already too busy to read them all.
func Test_Judge_LeftOutAgain_IsQueriedOnceAnIntervalOfRows(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	stored, memory := f.clock.Add(-5*time.Minute), newShardMemory()
	f.hasWaited(t, memory, rule)
	interval := time.Duration(f.reload(t, rule).IntervalSeconds) * time.Second
	judge := func(at time.Time) {
		f.evaluator.judge(context.Background(), []*AlertRule{f.reload(t, rule)},
			readPlan{at: at, again: true, memory: memory})
	}

	judge(stored)
	judge(stored.Add(interval))
	require.WithinDuration(t, stored, f.judgedAt(t, rule), 2*time.Millisecond)
	due, err := f.repo.dueRules(f.clock)
	require.NoError(t, err)
	require.Equal(t, []uuid.UUID{rule.ID}, ruleIDs(due))

	judge(stored.Add(interval + time.Second))
	require.WithinDuration(t, stored.Add(interval+time.Second), f.judgedAt(t, rule), 2*time.Millisecond)
}

// A source with data of its own doesn't wait for the brokers, and reads as before.
func Test_EvaluateDue_RuleNotOnIngestedRows_IgnoresTheBrokers(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	previous := aiCostSource
	t.Cleanup(func() { SetAICostSource(previous) })
	var at time.Time
	SetAICostSource(func(ctx context.Context, _ *AlertRule, now time.Time) ([]SourceSample, error) {
		require.Nil(t, segments.TailReadOf(ctx))
		at = now
		return nil, nil
	})
	rule := f.rule(t, "", 0, 0)
	rule.Source = SourceAICost
	require.NoError(t, f.repo.saveRule(rule))
	pending := &fakePending{err: errors.New("no responders")}
	f.usePending(pending, time.Minute)

	require.NoError(t, f.passErr(t, newShardMemory(), rule))

	require.Equal(t, f.clock, at)
	require.Zero(t, pending.probes)
}

// A refresh that worked and a query that then missed rows (a segment written in
// between needed another refresh): the result, zero logs, isn't compared. Nor is
// that of a scan for several rules.
func Test_EvaluateDue_QueryMissedPendingRows_IsNotJudgedByThem(t *testing.T) {
	for name, count := range map[string]int{"one rule": 1, "rules read in one scan": 2} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "https://example.com/hook", newSender())
			f.seedLogs(t)
			scans := countLogScans(t, f.projectID)
			logs_core.SetRepository(halfReadLogs{scans})
			var rules []*AlertRule
			for range count {
				rules = append(rules, f.logsRule(t, condition("service_name", "nothing-logs-this"), 0)) // always fires
			}
			pending := &fakePending{oldest: f.clock.Add(-5 * time.Minute), complete: true}
			f.usePending(pending, time.Minute)
			memory := newShardMemory()
			f.hasWaited(t, memory, rules...)

			require.NoError(t, f.passErr(t, memory, rules...))
			require.Equal(t, count > 1, scans.counts.Load() > 0)
			var evaluatedAt []*time.Time
			for _, rule := range rules {
				stored := f.reload(t, rule)
				require.Contains(t, stored.LastError, "evaluated as of", "judged as of before the pending rows instead")
				evaluatedAt = append(evaluatedAt, stored.LastEvalAt)
				states, err := f.repo.states(rule.ID)
				require.NoError(t, err)
				require.WithinDuration(t, pending.oldest.Add(-arrivalMargin), *states[0].FiredAt, time.Millisecond)
				// Would resolve. Not saveRule: a changed rule is judged anew.
				require.NoError(t, storage.GetDb().Exec("UPDATE alert_rules SET threshold = 1 WHERE id = ?", rule.ID).Error)
			}

			f.clock = f.clock.Add(time.Minute)
			require.NoError(t, f.passErr(t, memory, rules...))
			for i, rule := range rules {
				again := f.reload(t, rule)
				require.Equal(t, evaluatedAt[i], again.LastEvalAt, "the claim is given back")
				require.Contains(t, again.LastError, "not evaluated")
				state, _ := f.stateOf(t, rule)
				require.Equal(t, StateFiring, state)
			}
		})
	}
}

// "logs" ends at the time a rule is judged at, so that is also the current time
// in its SQL: by the clock a busy project's last minute would hold too few rows.
func Test_EvaluateDue_SQLUsingTheCurrentTime_IsJudgedAsOfItsRows(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.clock = time.Now().UTC()
	for i := 1; i < 20; i++ {
		f.storeLogs(t, f.clock.Add(-time.Duration(i)*10*time.Second), "web")
	}
	rule := f.rule(t, "", 0, 0)
	rule.Source, rule.Comparison, rule.Threshold = SourceLogsSQL, "<", 5
	rule.Query = RuleQuery{
		SQL: "SELECT count(*) AS value FROM logs WHERE timestamp > now() - INTERVAL 1 MINUTE",
	}
	require.NoError(t, f.repo.saveRule(rule))
	f.usePending(&fakePending{oldest: f.clock.Add(-55 * time.Second)}, time.Minute)

	require.Empty(t, f.pass(t, newShardMemory(), rule).LastError)

	state, value := f.stateOf(t, rule)
	require.Empty(t, state, "value %v", value)
}

// Stopping mid-pass gives claimed rules back rather than record the cut query.
func Test_EvaluateDue_Stopped_GivesTheClaimBack(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "vector(1)", 0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	f.evaluator.judge(ctx, []*AlertRule{rule}, readPlan{at: f.clock, memory: newShardMemory()})

	stored := f.reload(t, rule)
	require.Nil(t, stored.LastEvalAt)
	require.Empty(t, stored.LastError)
	state, _ := f.stateOf(t, rule)
	require.Empty(t, state)
}

// With more pending than a refresh reads, trying at each pass would read tens of
// megabytes from the brokers every few seconds while workers are behind already.
func Test_EvaluateDue_MorePendingThanARefreshReads_PausesRefreshes(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	pending := &fakePending{oldest: f.clock.Add(-10 * time.Minute), overBudget: true}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()

	var refreshed []int // minutes after the first
	for minute := range 20 {
		before := pending.refreshes
		f.pass(t, memory, rule)
		if pending.refreshes > before {
			refreshed = append(refreshed, minute)
		}
		f.clock = f.clock.Add(time.Minute)
		pending.oldest = pending.oldest.Add(time.Minute)
	}
	require.Equal(t, []int{0, 1, 3, 7, 12, 17}, refreshed)

	f.clock = f.clock.Add(time.Minute)
	pending.oldest = f.clock.Add(-time.Second) // workers caught up
	require.Empty(t, f.pass(t, memory, rule).LastError)
	f.clock = f.clock.Add(2 * time.Minute)
	f.pass(t, memory, rule)
	require.Len(t, refreshed, pending.refreshes-1, "the pause ended with that")
}

// Senders deliver what they queued during an outage shortly after it: a rule
// that no logs arrived, with a hold time, doesn't notify for that gap.
func Test_EvaluateDue_AfterABrokerOutage_NoLogsRuleWithAHoldTimeStaysQuiet(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.seedLogs(t)
	rule := f.logsRule(t, condition("service_name", "web"), 1)
	rule.Comparison, rule.ForSeconds, rule.WindowSeconds = "<", 300, 300
	require.NoError(t, f.repo.saveRule(rule))
	pending := &fakePending{}
	f.usePending(pending, time.Minute)
	memory := newShardMemory()
	f.pass(t, memory, rule)

	pending.fail(errors.New("no responders"))
	for range 12 {
		f.clock = f.clock.Add(time.Minute)
		require.Error(t, f.passErr(t, memory, rule))
	}
	pending.fail(nil)
	f.pass(t, memory, rule)
	state, _ := f.stateOf(t, rule)
	require.Equal(t, StatePending, state)

	f.clock = f.clock.Add(30 * time.Second)
	f.storeLogs(t, f.clock.Add(-10*time.Second), "web")
	f.pass(t, memory, rule)

	state, _ = f.stateOf(t, rule)
	require.Empty(t, state)
	require.Empty(t, f.outbox(t))
}

// How long a condition held goes by the times it was judged at.
func Test_Advance_JudgedInThePast_HoldTimeGoesByTheRowsNotTheClock(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "vector(1)", 60, 0)
	start := f.clock
	judge := func(at, now time.Time, value float64) {
		require.NoError(t, storage.GetDb().Transaction(func(tx *gorm.DB) error {
			return f.evaluator.advance(tx, rule, []sample{{labels: Labels{}, value: value}}, at, now)
		}))
	}

	judge(start.Add(-50*time.Second), start, 1)
	judge(start.Add(9*time.Second), start.Add(70*time.Second), 1)
	state, _ := f.stateOf(t, rule)
	require.Equal(t, StatePending, state, "held for 59 s, though 70 s passed")
	judge(start.Add(10*time.Second), start.Add(71*time.Second), 1)
	state, _ = f.stateOf(t, rule)
	require.Equal(t, StateFiring, state)
	judge(start.Add(20*time.Second), start.Add(80*time.Second), 0)

	states, err := f.repo.states(rule.ID)
	require.NoError(t, err)
	require.WithinDuration(t, start.Add(20*time.Second), *states[0].ResolvedAt, time.Millisecond)
}

func Test_Advance_SilenceCoveringTheRowsOrTheClock_Mutes(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to time.Duration // from the clock; the rule is judged 40 s before it
		want     int
	}{
		"just ended, covers the rows": {-time.Hour, -20 * time.Second, 0},
		"just made":                   {-10 * time.Second, time.Hour, 0},
		"over before the rows":        {-time.Hour, -time.Minute, 1},
		"starts later":                {time.Second, time.Hour, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "https://example.com/hook", newSender())
			rule := f.rule(t, "vector(1)", 0, 0)
			rule.Labels = Labels{"team": "core"}
			require.NoError(t, storage.GetDb().Create(&Silence{
				ID: uuid.New(), ProjectID: f.projectID, Matchers: Matchers{{Name: "team", Value: "core"}},
				StartsAt: f.clock.Add(tc.from), EndsAt: f.clock.Add(tc.to), CreatedAt: f.clock,
			}).Error)

			require.NoError(t, storage.GetDb().Transaction(func(tx *gorm.DB) error {
				return f.evaluator.advance(tx, rule, []sample{{labels: Labels{}, value: 1}},
					f.clock.Add(-40*time.Second), f.clock)
			}))

			require.Len(t, f.outbox(t), tc.want)
		})
	}
}

// One worker judges a shard's rules for as long as its brokers answer: its
// tails stay in use, and a v1.3.10 worker beside it, which sees only segments
// and takes the same lock, doesn't change its alerts in between.
func Test_Loop_TwoWorkers_OneKeepsTheRulesUntilItsBrokersAreSilentOrItStops(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.rule(t, "vector(1)", 0, 0)
	name := "alert-eval-" + f.projectID.String()
	start := func() (*fakePending, context.CancelFunc, chan struct{}) {
		pending := &fakePending{}
		evaluator := &Evaluator{repo: f.repo, log: f.evaluator.log, now: func() time.Time { return time.Now().UTC() },
			pending: map[string]PendingRows{broker.SignalMetrics: pending}, maxShift: time.Minute}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		ended := make(chan struct{})
		go func() { evaluator.loop(ctx, name, 50*time.Millisecond, 0, 1); close(ended) }()
		return pending, cancel, ended
	}
	// The rule is due at every tick for this test.
	due := time.NewTicker(20 * time.Millisecond)
	defer due.Stop()
	dueAlways := func(probes func() int) bool {
		before := probes()
		for range 100 {
			storage.GetDb().Exec("UPDATE alert_rules SET last_eval_at = NULL WHERE project_id = ?", f.projectID)
			<-due.C
			if probes() > before+1 {
				return true
			}
		}
		return false
	}
	first, stopFirst, _ := start()
	require.True(t, dueAlways(first.probed))
	second, _, _ := start()
	require.True(t, dueAlways(first.probed))
	require.Zero(t, second.probed(), "the first worker keeps the rules")
	for range 20 {
		ran, err := leaderlock.RunExclusive(context.Background(), cache.GetCache(), name, 2*evalTimeout,
			func(context.Context) error { return nil })
		require.NoError(t, err)
		require.False(t, ran, "a v1.3.10 worker's pass")
		time.Sleep(10 * time.Millisecond)
	}

	first.fail(errors.New("no responders"))
	require.True(t, dueAlways(second.probed), "the worker with brokers takes over")
	first.fail(nil)
	stopFirst()

	third, _, _ := start()
	require.True(t, dueAlways(second.probed))
	require.Zero(t, third.probed())
}

// The brokers are asked again only when the known oldest batch no longer does,
// or another worker may have judged the rules since.
func Test_Loop_OldestBatchKnown_AsksTheBrokersAgainOnlyAfterLosingTheRules(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	f.rule(t, "vector(1)", 0, 0)
	name, ctx := "alert-eval-"+f.projectID.String(), context.Background()
	pending := &fakePending{oldest: time.Now().UTC().Add(-time.Second)}
	f.usePending(pending, time.Minute)
	f.evaluator.now = func() time.Time { return time.Now().UTC() }
	loopCtx, stop := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() { f.evaluator.loop(loopCtx, name, 20*time.Millisecond, 0, 1); close(ended) }()
	defer func() { stop(); <-ended }()
	evaluatedAgain := func() {
		t.Helper()
		require.NoError(t, storage.GetDb().Exec(
			"UPDATE alert_rules SET last_eval_at = NULL WHERE project_id = ?", f.projectID).Error)
		require.Eventually(t, func() bool {
			var due int64
			require.NoError(t, storage.GetDb().Model(&AlertRule{}).
				Where("project_id = ? AND last_eval_at IS NULL", f.projectID).Count(&due).Error)
			return due == 0
		}, 10*time.Second, 10*time.Millisecond)
	}

	for range 3 {
		evaluatedAgain()
	}
	require.Equal(t, 1, pending.probed())

	client := cache.GetCache()
	require.NoError(t, client.Do(ctx, client.B().Del().Key(leaderlock.Key(name)).Build()).Error())
	other := leaderlock.New(client, name, time.Minute)
	require.Eventually(t, func() bool {
		held, err := other.TryAcquire(ctx)
		if err == nil && !held { // the loop was faster
			err = client.Do(ctx, client.B().Del().Key(leaderlock.Key(name)).Build()).Error()
		}
		require.NoError(t, err)
		return held
	}, 5*time.Second, time.Millisecond)
	time.Sleep(200 * time.Millisecond) // some ticks without the lock
	require.NoError(t, other.Release(ctx))
	evaluatedAgain()

	require.Equal(t, 2, pending.probed())
	pending.mu.Lock()
	defer pending.mu.Unlock()
	require.Positive(t, pending.idleChecks)
}

// A worker that gets its rules back after its brokers were silent still knows
// what it judged them at, as nobody judged them since: with workers behind it
// would otherwise wait until they have caught up.
func Test_Loop_RulesTakenBackAfterSilentBrokers_AreJudgedOnFromWhereTheyWere(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	rule := f.rule(t, "time()", 0, 0)
	oldest := f.clock.Add(-10 * time.Minute)
	pending := &fakePending{oldest: oldest}
	f.usePending(pending, time.Minute)
	// 100 times as fast, so the rule is due every 150 ms.
	f.evaluator.now = func() time.Time { return f.clock.Add(100 * time.Since(f.clock)) }
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		f.evaluator.loop(ctx, "alert-eval-"+f.projectID.String(), 50*time.Millisecond, 0, 1)
		close(ended)
	}()
	defer func() { stop(); <-ended }()
	untilNoted := func(note string) {
		t.Helper()
		require.Eventually(t, func() bool { return strings.Contains(f.reload(t, rule).LastError, note) },
			10*time.Second, 10*time.Millisecond)
	}
	untilNoted("evaluated as of " + oldest.Add(-arrivalMargin).Format(time.TimeOnly))
	pending.fail(errors.New("no responders"))
	untilNoted("brokers didn't answer")

	oldest = oldest.Add(5 * time.Second)
	pending.mu.Lock()
	pending.oldest, pending.err = oldest, nil
	pending.mu.Unlock()

	untilNoted("evaluated as of " + oldest.Add(-arrivalMargin).Format(time.TimeOnly))
}

func Test_Stop_ReleasesTheRulesForOtherWorkers(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	name := "alert-eval-" + f.projectID.String()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { f.evaluator.loop(ctx, name, 20*time.Millisecond, 0, 1); close(ended) }()
	free := func() bool {
		lock := leaderlock.New(cache.GetCache(), name, time.Second)
		got, err := lock.TryAcquire(context.Background())
		require.NoError(t, err)
		if got {
			require.NoError(t, lock.Release(context.Background()))
		}
		return got
	}
	require.Eventually(t, func() bool { return !free() }, 5*time.Second, 30*time.Millisecond)

	cancel()
	<-ended

	require.True(t, free(), "without waiting for the lease to expire")
}

func (f *fixture) usePending(rows PendingRows, shift time.Duration) {
	f.evaluator.UsePendingRows(map[string]PendingRows{
		broker.SignalMetrics: rows, broker.SignalLogs: rows, broker.SignalSpans: rows,
	}, shift)
}

// pass evaluates rule as a tick does when it is due, and returns it as stored.
func (f *fixture) pass(t *testing.T, memory *shardMemory, rule *AlertRule) *AlertRule {
	t.Helper()
	require.NoError(t, f.passErr(t, memory, rule))
	return f.reload(t, rule)
}

// hasWaited makes new rules be judged by rows however old.
func (f *fixture) hasWaited(t *testing.T, memory *shardMemory, rules ...*AlertRule) {
	t.Helper()
	for _, rule := range rules {
		memory.waiting[rule.ID] = firstWait{
			since: f.clock.Add(-firstJudgementWait), updatedAt: f.reload(t, rule).UpdatedAt,
		}
	}
}

func (f *fixture) passErr(t *testing.T, memory *shardMemory, rules ...*AlertRule) error {
	t.Helper()
	stored := make([]*AlertRule, len(rules))
	for i, rule := range rules {
		stored[i] = f.reload(t, rule)
	}
	return f.evaluator.evaluateDue(context.Background(), stored, memory)
}

func (f *fixture) reload(t *testing.T, rule *AlertRule) *AlertRule {
	t.Helper()
	stored, err := f.repo.rule(f.projectID, rule.ID)
	require.NoError(t, err)
	return stored
}

// judgedAt is the time a firing "time()" rule was last judged at.
func (f *fixture) judgedAt(t *testing.T, rule *AlertRule) time.Time {
	t.Helper()
	state, value := f.stateOf(t, rule)
	require.Equal(t, StateFiring, state)
	return time.UnixMicro(int64(value * 1e6)).UTC()
}

func (f *fixture) storeLogs(t *testing.T, at time.Time, service string) {
	t.Helper()
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{f.projectID: {{
		ID: uuid.New(), ProjectID: f.projectID, Timestamp: at, Level: logs_core.LogLevelInfo,
		Message: "Contoso checkout", Fields: map[string]any{"service_name": service},
	}}}))
	require.NoError(t, repository.ForceFlush())
}

func ruleIDs(rules []*AlertRule) []uuid.UUID {
	ids := make([]uuid.UUID, len(rules))
	for i, rule := range rules {
		ids[i] = rule.ID
	}
	return ids
}
