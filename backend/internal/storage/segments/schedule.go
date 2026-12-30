package segments

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"
)

// CompactionQueue orders the projects of each compaction pass: projects a
// pass ran out of time for go first in the next, then the rest by backlog,
// largest first. A pass starts no project after its budget, so the uploads
// that follow it, and the next pass, aren't held up by a long backlog. A
// project's own work per pass is bounded by PassBudgetBytes.
type CompactionQueue struct {
	streams []string
	budget  time.Duration
	repo    *SegmentRepository
	now     func() time.Time
	// memoryBusy: see awaitMemory.
	memoryBusy func() bool
	pause      func(time.Duration)
	stopping   func() bool
	// turn is held for each project's merges (nil: queues don't take turns).
	turn *semaphore.Weighted

	mu     sync.Mutex
	behind map[uuid.UUID]bool
}

// A pass doesn't start while the container has no room for a merge: a worker
// reading a deep backlog was OOM-killed as its merges started. Most of that
// passes within seconds; a pass that waited memoryHoldMax runs all the same, so
// merges are never held back for good.
const (
	memoryHoldMax  = 2 * time.Minute
	memoryHoldPoll = 2 * time.Second
	// turnHoldMax is what one signal's pass waits where they take turns: the
	// three together wait memoryHoldMax, which leaves half a pass to merge in.
	turnHoldMax = memoryHoldMax / 3
	// turnPoll is how soon a queue waiting for its turn sees a shutdown.
	turnPoll = 250 * time.Millisecond
)

// mergeTurn is the process's one turn. On a worker too small for two merges
// at once (oneMergeAtATime) the signals' passes, which start together, merge a
// project each in the order they asked: a 1 GiB worker was OOM-killed when all
// three found the same free memory and took it. Whoever holds the turn waits
// for the compactor's gate, never the other way round.
var mergeTurn = semaphore.NewWeighted(1)

// MergeTurns runs work that takes about a merge's memory while no merge runs,
// one task at a time, where there is no room for both (oneMergeAtATime): on a
// 1 GiB worker the minute's correlation scan started in the middle of a merge.
// On larger workers it just runs the tasks.
type MergeTurns struct {
	turn *semaphore.Weighted

	mu sync.Mutex
	// left is how long the tasks may still wait for the turn, all together.
	left time.Duration
}

// NewMergeTurns is for one pass of tasks, which wait for merges at most wait in
// all; after that they run beside them.
func NewMergeTurns(wait time.Duration) *MergeTurns {
	turns := &MergeTurns{left: wait}
	if oneMergeAtATime {
		turns.turn = mergeTurn
	}
	return turns
}

// Run runs task, always.
func (t *MergeTurns) Run(ctx context.Context, task func()) {
	if t.turn == nil {
		task()
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	taken := t.turn.TryAcquire(1)
	if !taken && t.left > 0 {
		started := time.Now()
		waiting, cancel := context.WithTimeout(ctx, t.left)
		taken = t.turn.Acquire(waiting, 1) == nil
		cancel()
		t.left -= time.Since(started)
	}
	if taken {
		defer t.turn.Release(1)
	}
	task()
}

// NewCompactionQueue is a queue for passes over streams that stop starting
// projects after budget.
func NewCompactionQueue(budget time.Duration, streams ...string) *CompactionQueue {
	queue := &CompactionQueue{
		streams: streams, budget: budget, repo: &SegmentRepository{}, now: time.Now, behind: map[uuid.UUID]bool{},
		memoryBusy: memoryBusy, pause: time.Sleep, stopping: config.IsShouldShutdown,
	}
	if oneMergeAtATime {
		queue.turn = mergeTurn
	}
	return queue
}

// Run calls compact for projects in queue order until the budget is spent or
// the process shuts down, and returns how many it ran; the rest go first next
// time.
func (q *CompactionQueue) Run(projects []uuid.UUID, compact func(uuid.UUID)) int {
	var waited time.Duration
	started := q.now()
	if q.turn == nil {
		waited = q.awaitMemory(memoryHoldMax, 1)
		started = q.now()
	}
	ordered := q.order(projects)
	ran := 0
	for ; ran < len(ordered); ran++ {
		overBudget := func() bool { return ran > 0 && q.now().Sub(started) >= q.budget }
		if q.stopping() || overBudget() {
			break
		}
		if q.turn == nil {
			compact(ordered[ran])
		} else if !q.compactInTurn(ordered[ran], ran == 0, overBudget, &waited, compact) {
			break
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.behind = make(map[uuid.UUID]bool, len(ordered)-ran)
	for _, projectID := range ordered[ran:] {
		q.behind[projectID] = true
	}
	// The second look alone always takes one memoryHoldPoll.
	if q.turn != nil && waited > memoryHoldPoll {
		logger.GetLogger().Info("compaction waited for memory", "streams", q.streams, "waited", waited)
	}
	if skipped := len(ordered) - ran; skipped > 0 && !q.stopping() {
		logger.GetLogger().Info("compaction pass reached its time budget, the rest go first next pass",
			"streams", q.streams, "budget", q.budget, "compacted", ran, "deferred", skipped)
	}
	return ran
}

// compactInTurn compacts projectID once it is this queue's turn and there is
// memory for it, adding the wait for memory to waited. False: it didn't, as the
// pass ran over its budget or the process is shutting down.
func (q *CompactionQueue) compactInTurn(
	projectID uuid.UUID, first bool, overBudget func() bool, waited *time.Duration, compact func(uuid.UUID),
) bool {
	if !q.takeTurn(func() bool { return q.stopping() || overBudget() }) {
		return false
	}
	// Deferred: a panic must not keep the turn from the other signals.
	defer q.turn.Release(1)
	looks := 1
	if first {
		// A pass starts in the same second as the minute's correlation scan, which
		// takes a merge's memory for about 3 seconds: a second look sees it.
		looks = 2
	}
	*waited += q.awaitMemory(turnHoldMax-*waited, looks)
	if q.stopping() {
		return false
	}
	compact(projectID)
	return true
}

// takeTurn waits for the turn, first come first served, until giveUp.
func (q *CompactionQueue) takeTurn(giveUp func() bool) bool {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	taken := make(chan error, 1)
	go func() { taken <- q.turn.Acquire(ctx, 1) }()
	poll := time.NewTicker(turnPoll)
	defer poll.Stop()
	for {
		select {
		case err := <-taken:
			return err == nil
		case <-poll.C:
			if !giveUp() {
				continue
			}
			cancel()
			if err := <-taken; err == nil {
				q.turn.Release(1)
			}
			return false
		}
	}
}

// awaitMemory waits, up to limit, until the container has had room for a merge
// in looks looks in a row, and returns how long it waited.
func (q *CompactionQueue) awaitMemory(limit time.Duration, looks int) time.Duration {
	var waited time.Duration
	for free := 0; waited < limit && !q.stopping(); waited += memoryHoldPoll {
		if q.memoryBusy() {
			free = 0
		} else if free++; free >= looks {
			break
		}
		q.pause(memoryHoldPoll)
	}
	if waited > 0 && q.turn == nil {
		logger.GetLogger().Info("compaction waited for memory", "streams", q.streams, "waited", waited)
	}
	return waited
}

// memoryBusy reports whether a merge, a third over its memory limit, would take
// the container past 90% of its memory.
func memoryBusy() bool {
	limit := ContainerMemoryLimit()
	merge := MemoryLimitBytes(compactorMemoryLimit) * 4 / 3
	return limit > 0 && containerMemoryUsed() > limit*9/10-merge
}

func (q *CompactionQueue) order(projects []uuid.UUID) []uuid.UUID {
	backlog := map[uuid.UUID]int64{}
	for _, stream := range q.streams {
		bytes, err := q.repo.CompactionBacklog(stream)
		if err != nil {
			// Unordered still compacts everything.
			logger.GetLogger().Warn("failed to read the compaction backlog", "stream", stream, "error", err)
			continue
		}
		for projectID, size := range bytes {
			backlog[projectID] += size
		}
	}

	q.mu.Lock()
	behind := q.behind
	q.mu.Unlock()
	ordered := slices.Clone(projects)
	slices.SortStableFunc(ordered, func(a, b uuid.UUID) int {
		if behind[a] != behind[b] {
			if behind[a] {
				return -1
			}
			return 1
		}
		return cmp.Compare(backlog[b], backlog[a])
	})
	return ordered
}
