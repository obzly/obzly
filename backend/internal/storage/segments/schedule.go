package segments

import (
	"cmp"
	"slices"
	"sync"
	"time"

	"obzly/internal/util/logger"

	"github.com/google/uuid"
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

	mu     sync.Mutex
	behind map[uuid.UUID]bool
}

// NewCompactionQueue is a queue for passes over streams that stop starting
// projects after budget.
func NewCompactionQueue(budget time.Duration, streams ...string) *CompactionQueue {
	return &CompactionQueue{
		streams: streams, budget: budget, repo: &SegmentRepository{}, now: time.Now, behind: map[uuid.UUID]bool{},
	}
}

// Run calls compact for projects in queue order until the budget is spent
// and returns how many it ran; the rest go first next time.
func (q *CompactionQueue) Run(projects []uuid.UUID, compact func(uuid.UUID)) int {
	ordered := q.order(projects)
	started := q.now()
	ran := 0
	for ; ran < len(ordered); ran++ {
		if ran > 0 && q.now().Sub(started) >= q.budget {
			break
		}
		compact(ordered[ran])
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.behind = make(map[uuid.UUID]bool, len(ordered)-ran)
	for _, projectID := range ordered[ran:] {
		q.behind[projectID] = true
	}
	if skipped := len(ordered) - ran; skipped > 0 {
		logger.GetLogger().Info("compaction pass reached its time budget, the rest go first next pass",
			"streams", q.streams, "budget", q.budget, "compacted", ran, "deferred", skipped)
	}
	return ran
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
