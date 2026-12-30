package alerting

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"obzly/internal/broker"
	"obzly/internal/ingest"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
)

// With JetStream, rows wait in the brokers for up to INGEST_L0_MAX_AGE before
// they are in a segment. A rule that read only segments missed them, and took
// the gap for silence. So each rule is judged as of a time for which every
// accepted row can be read:
//
//   - nothing is pending: now;
//   - the oldest pending batch is recent (MaxShift): just before it arrived. A
//     worker acks a batch only once its segment can be read, so everything that
//     arrived earlier is in segments;
//   - it is older: just now, reading the pending rows too (the tail);
//   - those can't all be read: just before the oldest one arrived, however old.
//
// A rule never goes back in time: when all that can be judged is older than what
// it was judged at before, or the brokers don't answer, it keeps its state and
// stays due. One that was never judged has no such time, so it waits up to
// firstJudgementWait for newer rows.

const (
	// MaxShift: how far in the past a worker judges a rule (at most its
	// interval) rather than read pending rows. A busy project's segments are
	// written faster than this, so its rows are never read twice.
	MaxShift = time.Minute
	// arrivalMargin: a refreshed tail may be this old, and clocks differ a bit.
	arrivalMargin = ingest.TailRefreshAfter
	probeTimeout  = 2 * time.Second
	// probeParallelism and probeBudget bound how long a pass asks the brokers for
	// oldest batches; the projects left wait for the next one.
	probeParallelism = 8
	probeBudget      = 10 * time.Second
	// refreshBudget bounds how long a pass starts refreshes; the projects left are
	// judged without theirs, and are the first in the next pass.
	refreshBudget = 30 * time.Second
	// refreshesAtOnce: a slow refresh, and those of the others one by one. With more,
	// all of them get slow on a busy worker, whose tails share one gate.
	refreshesAtOnce = 2
	// maxSlow and maxSlowOfSignal: with this many refreshes in a row over
	// probeTimeout without getting the rows, the brokers are slow rather than a
	// project, and the pass starts no more, or none of the signal.
	maxSlow         = 3
	maxSlowOfSignal = 2
	// overBudgetPause: a project with more pending rows than one refresh reads
	// is judged without them for this long, or until workers have caught up. So is
	// one whose refreshes keep being cut off: a worker's tails share one gate, and
	// it would keep the others from it.
	// Each time in a row doubles it, up to maxOverBudgetPause: most backlogs are
	// gone within a minute, a project that is always over costs little.
	overBudgetPause    = time.Minute
	maxOverBudgetPause = 5 * time.Minute
	// slowGroup: a group whose rows took longer than this to read or query runs
	// beside the passes, not in them (runShard).
	slowGroup = 3 * time.Second
	// firstJudgementWait: how long a new or changed rule waits while only rows older
	// than MaxShift can be read. On a worker just started the pending ones mostly
	// can be within seconds; judged without them it fires for what is long over.
	// Longer than overBudgetPause, so a paused group is tried again first.
	firstJudgementWait = 2 * time.Minute
	// tailIdle: tails no rule used for this long are dropped.
	tailIdle = 10 * time.Minute
)

// PendingRows is one signal's accepted rows that are in no segment yet
// (ingest.Tail).
type PendingRows interface {
	OldestPending(ctx context.Context, projectID uuid.UUID) (at time.Time, ok bool, err error)
	Refresh(ctx context.Context, projectID uuid.UUID) (complete, overBudget bool)
	DropIdle(maxIdle time.Duration)
}

// errBrokersSilent: some rules weren't judged as the brokers didn't answer.
var errBrokersSilent = errors.New("the brokers didn't say which rows are pending")

// errProbesTooSlow: a project wasn't asked about within probeBudget.
var errProbesTooSlow = errors.New("the brokers answer too slowly")

// ruleSignals is the ingest signal each source reads; the other sources have
// data of their own.
var ruleSignals = map[string]string{
	SourceLogs: broker.SignalLogs, SourceLogsSQL: broker.SignalLogs, SourceLogPatterns: broker.SignalLogs,
	SourceTraces: broker.SignalSpans, SourceMetrics: broker.SignalMetrics,
}

// rowGroup is the rules whose rows wait in the same place.
type rowGroup struct {
	signal    string
	projectID uuid.UUID
}

// readPlan is when rules are judged and how their rows are read. The zero plan
// is now, reading as any other query does.
type readPlan struct {
	at      time.Time
	pending bool // read the tail
	// stored: with pending, a time whose rows are all in segments.
	stored time.Time
	// again: newer rows may be readable at the next pass, so the rules are due an
	// interval after at, not after now.
	again  bool
	memory *shardMemory
}

// refreshPause is how long a group over the budget isn't refreshed.
type refreshPause struct {
	until  time.Time
	length time.Duration
}

// shardMemory is what the holder of a shard's lease remembers between passes.
type shardMemory struct {
	mu sync.Mutex
	// judged: the time each rule was last judged at.
	judged map[uuid.UUID]judgement
	// waiting: the rules that wait, or waited, for their first judgement.
	waiting map[uuid.UUID]firstWait
	// oldest: when a group's oldest pending batch arrived. It only moves
	// forward, so everything before it stays readable.
	oldest map[rowGroup]time.Time
	// paused: the groups over the budget, not refreshed for a while.
	paused map[rowGroup]refreshPause
	// slow: when a group last took longer than slowGroup.
	slow map[rowGroup]time.Time
	// refreshedAt: when a group's last refresh started.
	refreshedAt map[rowGroup]time.Time
	// unread: the groups whose last refresh didn't get every row.
	unread map[rowGroup]bool
	// refreshing: how many refreshes run, in the pass and beside it.
	refreshing int
}

// judgement is the time a rule was judged at, and the last_eval_at stored with
// it: another worker judged the rule since if that has changed.
type judgement struct {
	at, evalAt time.Time
}

// firstWait is since when a rule waits, as it was last changed at updatedAt.
type firstWait struct {
	since, updatedAt time.Time
}

// probed is the brokers' answer for one group: whether rows were pending at
// askedAt, and when the oldest batch arrived.
type probed struct {
	group           rowGroup
	askedAt, oldest time.Time
	pending         bool
	err             error
}

// refreshed is how one group's refresh, asked for at askedAt, went.
type refreshed struct {
	group   rowGroup
	askedAt time.Time
	// first: no other ran when it started, so it was slow by itself.
	first                bool
	took                 time.Duration
	complete, overBudget bool
}

// refreshes is what a pass knows of its refreshes.
type refreshes struct {
	running map[rowGroup]bool
	// slowProjects had a slow one: their other signals go last.
	slowProjects map[uuid.UUID]bool
	// slow and slowOfSignal: slow ones in a row, of any signal and of each.
	slow         int
	slowOfSignal map[string]int
}

// UsePendingRows makes the rules see rows no segment holds yet, by signal, and
// judges them at most shift in the past to avoid reading those. Call before
// Start; without it rules read as any other query does.
func (e *Evaluator) UsePendingRows(rows map[string]PendingRows, shift time.Duration) {
	e.pending, e.maxShift = rows, shift
}

func newShardMemory() *shardMemory {
	return &shardMemory{
		judged: map[uuid.UUID]judgement{}, waiting: map[uuid.UUID]firstWait{},
		oldest: map[rowGroup]time.Time{}, paused: map[rowGroup]refreshPause{},
		slow: map[rowGroup]time.Time{}, refreshedAt: map[rowGroup]time.Time{}, unread: map[rowGroup]bool{},
	}
}

// planReads gives run every group of rules with the plan it can be judged by.
// Those that need a refresh come last, so they hold up no other.
func (e *Evaluator) planReads(
	ctx context.Context, rules []*AlertRule, memory *shardMemory, run func([]*AlertRule, readPlan),
) error {
	var others []*AlertRule
	groups := map[rowGroup][]*AlertRule{}
	for _, rule := range rules {
		signal := ruleSignals[rule.Source]
		if e.pending[signal] == nil {
			others = append(others, rule)
			continue
		}
		group := rowGroup{signal, rule.ProjectID}
		groups[group] = append(groups[group], rule)
	}
	run(others, readPlan{memory: memory})

	// Projects whose oldest batch is known to be recent first: slow brokers hold
	// up only the others. In map order, so a project that is slow to read isn't
	// always first.
	runStored := func(group rowGroup) bool {
		oldest, known := memory.oldestOf(group)
		stored := oldest.Add(-arrivalMargin)
		if !known || e.now().Sub(oldest) > e.shiftOf(groups[group]) || !memory.allowsAll(groups[group], stored) {
			return false
		}
		memory.resume(group)
		run(groups[group], readPlan{at: stored, memory: memory})
		return true
	}
	var unknown []rowGroup
	for group := range groups {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !runStored(group) {
			unknown = append(unknown, group)
		}
	}

	var silent error
	answered := false
	behind := map[rowGroup]time.Time{}
	for probe := range e.probeAll(ctx, unknown) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		group := probe.group
		switch {
		case errors.Is(probe.err, errProbesTooSlow):
			e.postponeAll(groups[group], "not evaluated: the brokers answered too slowly to read new rows")
		case probe.err != nil:
			silent = probe.err
			e.postponeAll(groups[group], "not evaluated: the brokers didn't answer, so new rows could not be read")
		case !probe.pending:
			answered = true
			memory.caughtUp(group)
			run(groups[group], readPlan{at: probe.askedAt, memory: memory})
		default:
			answered = true
			memory.setOldest(group, probe.oldest)
			if !runStored(group) {
				behind[group] = probe.oldest.Add(-arrivalMargin)
			}
		}
	}

	e.refreshAll(ctx, behind, memory, func(group rowGroup, plan readPlan) { run(groups[group], plan) })
	if silent != nil && !answered && !e.othersAnswer(ctx, unknown) {
		return fmt.Errorf("%w: %w", errBrokersSilent, silent)
	}
	return ctx.Err()
}

// refreshAll refreshes the groups in behind, each with the time its rows are
// stored up to, and gives run the plan each can be judged by.
//
// One runs at a time while they are fast. One that takes longer than probeTimeout
// goes on beside the next: when it held them up, a single project with many
// rows, or the first of all on a worker just started, left every other rule
// without new rows for minutes.
func (e *Evaluator) refreshAll(
	ctx context.Context, behind map[rowGroup]time.Time, memory *shardMemory, run func(rowGroup, readPlan),
) {
	var queue []rowGroup
	for group, stored := range behind {
		if e.now().Before(memory.pausedUntil(group)) {
			run(group, readPlan{at: stored, memory: memory})
		} else {
			queue = append(queue, group)
		}
	}
	memory.longestWaitingFirst(queue)

	deadline := time.Now().Add(refreshBudget)
	done := make(chan refreshed, len(queue))
	state := refreshes{running: map[rowGroup]bool{}, slowProjects: map[uuid.UUID]bool{}, slowOfSignal: map[string]int{}}
	var last rowGroup
	var lastAt time.Time
	for ctx.Err() == nil {
		alone := state.running[last] && time.Since(lastAt) < probeTimeout
		if !alone && time.Now().Before(deadline) {
			if next := state.next(queue); next >= 0 {
				last, lastAt, alone = queue[next], time.Now(), true
				queue = slices.Delete(queue, next, next+1)
				state.running[last] = true
				go e.refresh(ctx, last, memory.refreshStarted(last, lastAt), memory, done)
			}
		}
		if len(state.running) == 0 {
			break
		}
		var overdue <-chan time.Time
		if alone {
			overdue = time.After(time.Until(lastAt.Add(probeTimeout)))
		}
		select {
		case result := <-done:
			state.ended(result)
			run(result.group, memory.planAfter(result, behind[result.group]))
		case <-overdue:
		case <-ctx.Done():
		}
	}
	for _, group := range queue {
		if ctx.Err() != nil {
			return
		}
		run(group, readPlan{at: behind[group], again: true, memory: memory})
	}
}

func (e *Evaluator) refresh(
	ctx context.Context, group rowGroup, first bool, memory *shardMemory, done chan<- refreshed,
) {
	result, started := refreshed{group: group, askedAt: e.now(), first: first}, time.Now()
	// A panic here would end the worker, again at each pass; it counts as rows
	// not read.
	_ = recovery.Error(e.log, "alert-refresh", func() error {
		result.complete, result.overBudget = e.pending[group.signal].Refresh(ctx, group.projectID)
		return nil
	})
	result.took = time.Since(started)
	memory.refreshEnded()
	done <- result
}

// probeAll asks for the oldest pending batch of each group. A signal that once
// didn't answer isn't asked about again.
func (e *Evaluator) probeAll(ctx context.Context, groups []rowGroup) <-chan probed {
	work, results := make(chan rowGroup, len(groups)), make(chan probed, len(groups))
	for _, group := range groups {
		work <- group
	}
	close(work)
	deadline := time.Now().Add(probeBudget)
	var mu sync.Mutex
	silent := map[string]error{}
	var wg sync.WaitGroup
	for range min(probeParallelism, len(groups)) {
		wg.Go(func() {
			for group := range work {
				result := probed{group: group, askedAt: e.now()}
				mu.Lock()
				result.err = silent[group.signal]
				mu.Unlock()
				switch {
				case result.err != nil:
				case !time.Now().Before(deadline):
					result.err = errProbesTooSlow
				default:
					result.oldest, result.pending, result.err = e.oldestPending(ctx, group)
				}
				if result.err != nil && !errors.Is(result.err, errProbesTooSlow) {
					mu.Lock()
					silent[group.signal] = result.err
					mu.Unlock()
				}
				results <- result
			}
		})
	}
	go func() { wg.Wait(); close(results) }()
	return results
}

// othersAnswer reports whether the brokers answer for a signal none of asked is
// of: one stream without a leader is no reason to hand every rule over.
func (e *Evaluator) othersAnswer(ctx context.Context, asked []rowGroup) bool {
	others := map[string]bool{}
	for signal := range e.pending {
		others[signal] = true
	}
	for _, group := range asked {
		delete(others, group.signal)
	}
	var groups []rowGroup
	for signal := range others {
		groups = append(groups, rowGroup{signal, asked[0].projectID})
	}
	answered := false
	for probe := range e.probeAll(ctx, groups) {
		answered = answered || probe.err == nil
	}
	return answered
}

// judge claims and evaluates a batch of rules by plan. Rules whose rows can't
// all be read stay due, with their state as it was.
func (e *Evaluator) judge(ctx context.Context, rules []*AlertRule, plan readPlan) {
	started := time.Now()
	defer func() {
		if len(rules) > 0 && plan.memory != nil {
			plan.memory.took(groupOf(rules[0]), time.Since(started))
		}
	}()
	allowed := e.allowed(rules, plan, nil)
	claimed, claimedAt := e.claim(allowed)
	missed := e.evaluateBatch(ctx, claimed, plan)
	if len(missed) > 0 && plan.pending {
		// Mostly a worker wrote pending rows to a segment just after the query
		// listed those there are: another try finds it.
		missed = e.evaluateBatch(ctx, missed, plan)
	}
	if len(missed) > 0 && plan.pending && ctx.Err() == nil {
		plan = readPlan{at: plan.stored, memory: plan.memory}
		missed = e.evaluateBatch(ctx, e.allowed(missed, plan, &claimedAt), plan)
	}
	for _, rule := range missed {
		// Stopping, or another worker took over: nothing is wrong with the rule.
		e.postpone(rule, &claimedAt, rule.LastError)
	}
}

// allowed is the rules that may be judged at plan's time; the others wait.
// claimedAt: when they were claimed, nil before.
func (e *Evaluator) allowed(rules []*AlertRule, plan readPlan, claimedAt *time.Time) []*AlertRule {
	var allowed []*AlertRule
	for _, rule := range rules {
		at := plan.at
		if plan.again {
			// It is due at every pass: judge it at the same pace as ever, by the rows.
			at = at.Add(-time.Duration(rule.IntervalSeconds) * time.Second)
		}
		if plan.at.IsZero() || plan.memory.allows(rule, at) && !plan.memory.firstWaits(rule, plan, e.now()) {
			allowed = append(allowed, rule)
			continue
		}
		held := claimedAt
		if held == nil {
			held = rule.LastEvalAt
		}
		e.postpone(rule, held, fmt.Sprintf(
			"not evaluated: rows that arrived after %s UTC could not be read yet", plan.at.Format(time.TimeOnly)))
	}
	return allowed
}

func (e *Evaluator) postponeAll(rules []*AlertRule, reason string) {
	for _, rule := range rules {
		e.postpone(rule, rule.LastEvalAt, reason)
	}
}

// postpone leaves rule due, noting why. evalAt is its stored last_eval_at.
func (e *Evaluator) postpone(rule *AlertRule, evalAt *time.Time, reason string) {
	telemetry.AlertEvaluations.WithLabelValues("postponed").Inc()
	if evalAt == rule.LastEvalAt && reason == rule.LastError {
		return // not claimed, and noted at an earlier tick
	}
	if err := e.repo.postponeRule(rule, evalAt, truncate(reason, 1000)); err != nil {
		e.log.Error("failed to postpone an alert rule", "ruleId", rule.ID, "error", err)
	}
}

func (e *Evaluator) oldestPending(ctx context.Context, group rowGroup) (time.Time, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return e.pending[group.signal].OldestPending(ctx, group.projectID)
}

// shiftOf is how far in the past all of rules may be judged.
func (e *Evaluator) shiftOf(rules []*AlertRule) time.Duration {
	shift := e.maxShift
	for _, rule := range rules {
		shift = min(shift, time.Duration(rule.IntervalSeconds)*time.Second)
	}
	return shift
}

// dropIdleTails keeps this disk free of tails whose rules moved to another
// worker or are gone.
func (e *Evaluator) dropIdleTails() {
	for _, rows := range e.pending {
		rows.DropIdle(tailIdle)
	}
}

// evalAt is the last_eval_at of a rule judged by the plan at wall.
func (p readPlan) evalAt(wall time.Time) time.Time {
	if p.again {
		return p.at.Add(arrivalMargin) // what shardMemory.allows takes off
	}
	return wall
}

// times is when to judge at and the time now.
func (p readPlan) times(now time.Time) (at, wall time.Time) {
	if p.at.IsZero() {
		return now, now
	}
	return p.at, now
}

// behind reports whether the rows the plan reads end long before now.
func (p readPlan) behind(now time.Time) bool {
	return !p.at.IsZero() && !p.pending && now.Sub(p.at) > MaxShift+arrivalMargin
}

// context makes the queries run with it read as planned; read is nil for the
// zero plan.
func (p readPlan) context(ctx context.Context) (context.Context, *segments.TailRead) {
	if p.at.IsZero() {
		return ctx, nil
	}
	read := &segments.TailRead{At: p.at, Pending: p.pending}
	return segments.WithTailRead(ctx, read), read
}

// done notes that rule was judged by the plan, and says so if it is behind.
func (p readPlan) done(rule *AlertRule, wall time.Time) (note string) {
	at, _ := p.times(wall)
	if p.memory != nil {
		p.memory.mu.Lock()
		p.memory.judged[rule.ID] = judgement{at: at, evalAt: p.evalAt(wall)}
		delete(p.memory.waiting, rule.ID)
		p.memory.mu.Unlock()
	}
	read := "stored"
	switch {
	case p.pending:
		read = "tail"
	case p.behind(wall):
		read = "behind"
		note = fmt.Sprintf("evaluated as of %s UTC; newer rows could not be read yet", at.Format(time.TimeOnly))
	}
	telemetry.AlertEvaluations.WithLabelValues(read).Inc()
	return note
}

// failed notes that rule's query failed at wall, which left it judged at the
// time it was before.
func (p readPlan) failed(rule *AlertRule, wall time.Time) {
	if p.memory == nil {
		return
	}
	p.memory.mu.Lock()
	defer p.memory.mu.Unlock()
	if !p.behind(wall) {
		delete(p.memory.waiting, rule.ID) // it had new rows: a later backlog is another wait
	}
	if last, ok := p.memory.last(rule); ok || rule.LastEvalAt == nil {
		p.memory.judged[rule.ID] = judgement{at: last, evalAt: wall}
	}
}

// allows reports whether judging rule at at doesn't go back in time. After
// another worker judged it only last_eval_at is known: the rule may have been
// judged with the tail, arrivalMargin before that, so nothing older will do. A
// rule just changed starts over.
func (m *shardMemory) allows(rule *AlertRule, at time.Time) bool {
	if rule.LastEvalAt == nil {
		return true
	}
	m.mu.Lock()
	last, ok := m.last(rule)
	m.mu.Unlock()
	if !ok {
		last = rule.LastEvalAt.Add(-arrivalMargin)
	}
	return at.After(last)
}

// firstWaits reports whether rule, never judged as it is, waits for newer rows
// than the plan reads. One whose query only ever failed wasn't judged either; a
// failure doesn't start the wait again, a change does.
func (m *shardMemory) firstWaits(rule *AlertRule, plan readPlan, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	last, ok := m.last(rule)
	if rule.LastEvalAt != nil && (!ok || !last.IsZero()) {
		return false
	}
	if !plan.behind(now) {
		return false
	}
	wait, waits := m.waiting[rule.ID]
	if !waits || !wait.updatedAt.Equal(rule.UpdatedAt) {
		wait = firstWait{since: now, updatedAt: rule.UpdatedAt}
		m.waiting[rule.ID] = wait
	}
	return now.Sub(wait.since) < firstJudgementWait
}

// last is the time rule was last judged at, if that was by this worker. Call
// with m.mu held.
func (m *shardMemory) last(rule *AlertRule) (time.Time, bool) {
	judged, ok := m.judged[rule.ID]
	// Postgres keeps microseconds.
	if !ok || rule.LastEvalAt == nil || judged.evalAt.Sub(*rule.LastEvalAt).Abs() > time.Millisecond {
		return time.Time{}, false
	}
	return judged.at, true
}

func groupOf(rule *AlertRule) rowGroup {
	return rowGroup{ruleSignals[rule.Source], rule.ProjectID}
}

func (m *shardMemory) oldestOf(group rowGroup) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldest, known := m.oldest[group]
	return oldest, known
}

func (m *shardMemory) setOldest(group rowGroup, oldest time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.oldest[group] = oldest
}

// caughtUp notes that nothing of group is pending.
func (m *shardMemory) caughtUp(group rowGroup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.oldest, group)
	delete(m.paused, group)
	delete(m.refreshedAt, group)
	delete(m.unread, group)
}

func (m *shardMemory) pausedUntil(group rowGroup) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused[group].until
}

// pause: call with m.mu held.
func (m *shardMemory) pause(group rowGroup, now time.Time) {
	length := min(max(2*m.paused[group].length, overBudgetPause), maxOverBudgetPause)
	m.paused[group] = refreshPause{until: now.Add(length), length: length}
}

func (m *shardMemory) resume(group rowGroup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.paused, group)
	delete(m.unread, group)
}

// planAfter is how a group is judged after a refresh; its rows up to stored are
// in segments.
func (m *shardMemory) planAfter(result refreshed, stored time.Time) readPlan {
	m.took(result.group, result.took)
	if result.complete {
		m.resume(result.group)
		return readPlan{at: result.askedAt.Add(-arrivalMargin), pending: true, stored: stored, memory: m}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A refresh that wasn't waited for to its end mostly has the rows a moment
	// later. Trying one that didn't at every pass would cost too much.
	cutOff := !result.overBudget && result.took > probeTimeout
	again := cutOff && !m.unread[result.group]
	if result.overBudget || cutOff && !again && result.first {
		m.pause(result.group, result.askedAt)
	}
	m.unread[result.group] = true
	return readPlan{at: stored, again: again, memory: m}
}

// longestWaitingFirst sorts groups by when their last refresh started, so those
// one pass left out are the first in the next.
func (m *shardMemory) longestWaitingFirst(groups []rowGroup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	slices.SortStableFunc(groups, func(a, b rowGroup) int { return m.refreshedAt[a].Compare(m.refreshedAt[b]) })
}

// refreshStarted reports whether no other refresh runs.
func (m *shardMemory) refreshStarted(group rowGroup, at time.Time) (first bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshedAt[group] = at
	m.refreshing++
	return m.refreshing == 1
}

func (m *shardMemory) refreshEnded() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshing--
}

// took notes that reading or querying group took this long.
func (m *shardMemory) took(group rowGroup, duration time.Duration) {
	if duration <= slowGroup {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.slow[group] = time.Now()
}

// split separates the rules of slow groups: those that were slow the last time
// or have more pending rows than one refresh reads.
func (m *shardMemory) split(rules []*AlertRule) (pass, slow []*AlertRule) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rule := range rules {
		group := groupOf(rule)
		_, paused := m.paused[group]
		if _, known := m.slow[group]; known || paused {
			slow = append(slow, rule)
		} else {
			pass = append(pass, rule)
		}
	}
	return pass, slow
}

// notSlowSince forgets the groups of rules that weren't slow since then.
func (m *shardMemory) notSlowSince(rules []*AlertRule, since time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rule := range rules {
		if group := groupOf(rule); m.slow[group].Before(since) {
			delete(m.slow, group)
		}
	}
}

func (m *shardMemory) allowsAll(rules []*AlertRule, at time.Time) bool {
	for _, rule := range rules {
		if !m.allows(rule, at) {
			return false
		}
	}
	return true
}

// next is the index in queue of the group to refresh now, -1 for none.
func (r *refreshes) next(queue []rowGroup) int {
	next := slices.IndexFunc(queue, func(group rowGroup) bool {
		return !r.slowProjects[group.projectID] && r.mayStart(group)
	})
	if next >= 0 {
		return next
	}
	return slices.IndexFunc(queue, r.mayStart)
}

func (r *refreshes) mayStart(group rowGroup) bool {
	ofSignal := r.slowOfSignal[group.signal]
	for running := range r.running {
		if running.projectID == group.projectID {
			return false
		}
		if running.signal == group.signal {
			ofSignal++
		}
	}
	return len(r.running) < refreshesAtOnce && r.slow+len(r.running) < maxSlow && ofSignal < maxSlowOfSignal
}

func (r *refreshes) ended(result refreshed) {
	delete(r.running, result.group)
	switch {
	case result.complete || result.overBudget: // the brokers gave rows
		r.slow = 0
		delete(r.slowOfSignal, result.group.signal)
	case result.took > probeTimeout:
		r.slowProjects[result.group.projectID] = true
		r.slow++
		r.slowOfSignal[result.group.signal]++
	}
}
