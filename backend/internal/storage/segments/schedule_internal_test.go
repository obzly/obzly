package segments

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func createBacklog(t *testing.T, projectID uuid.UUID, files int) {
	t.Helper()
	repo := &SegmentRepository{}
	base := time.Now().UTC().Truncate(time.Hour).Add(-24 * time.Hour)
	for i := range files {
		require.NoError(t, repo.Create(&SegmentRecord{
			ProjectID: projectID, Stream: "logs", Path: "/data/logs/" + uuid.NewString() + ".parquet",
			RowCount: 10, SizeBytes: 1024, MinTime: base.Add(time.Duration(i) * time.Minute),
			MaxTime: base.Add(time.Duration(i+1) * time.Minute), SchemaVersion: CurrentSchemaVersion,
		}))
	}
}

// The biggest backlog goes first; a project a pass had no time left for
// goes first in the next, so busy projects can't starve it.
func Test_CompactionQueue_OrdersByBacklog_AndRunsDeferredProjectsFirst(t *testing.T) {
	small, large, medium := uuid.New(), uuid.New(), uuid.New()
	createBacklog(t, small, 1)
	createBacklog(t, large, 3)
	createBacklog(t, medium, 2)
	clock := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	queue := NewCompactionQueue(2*time.Minute, "logs")
	queue.now = func() time.Time { return clock }
	var order []uuid.UUID
	compact := func(projectID uuid.UUID) {
		order = append(order, projectID)
		clock = clock.Add(time.Minute)
	}

	ran := queue.Run([]uuid.UUID{small, large, medium}, compact)

	require.Equal(t, 2, ran)
	require.Equal(t, []uuid.UUID{large, medium}, order, "the pass stops starting projects after its budget")

	order = nil
	queue.Run([]uuid.UUID{small, large, medium}, compact)

	require.Equal(t, []uuid.UUID{small, large}, order)
}

func Test_CompactionQueue_MemoryShort_WaitsButNotForGood(t *testing.T) {
	queue := NewCompactionQueue(time.Minute, "logs")
	var waited time.Duration
	freeAfter := 10 * time.Second
	queue.pause = func(pause time.Duration) { waited += pause }
	queue.memoryBusy = func() bool { return waited < freeAfter }
	compacted := 0

	queue.Run([]uuid.UUID{uuid.New()}, func(uuid.UUID) { compacted++ })
	require.Equal(t, freeAfter, waited)
	require.Equal(t, 1, compacted)

	waited, freeAfter = 0, time.Hour
	queue.Run([]uuid.UUID{uuid.New()}, func(uuid.UUID) { compacted++ })
	require.Equal(t, memoryHoldMax, waited)
	require.Equal(t, 2, compacted, "merges are never held back for good")
}

// Three passes that start together each found the same free memory and took it.
func Test_CompactionQueue_SmallWorker_SignalsMergeAProjectEachInTurn(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	require.NoError(t, turn.Acquire(t.Context(), 1))
	var running, most atomic.Int32
	var mu sync.Mutex
	var order []string
	var passes sync.WaitGroup
	for _, stream := range []string{"logs", "spans", "metrics"} {
		queue := smallWorkerQueue(turn, stream)
		passes.Go(func() {
			ran := queue.Run([]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}, func(uuid.UUID) {
				most.Store(max(most.Load(), running.Add(1)))
				time.Sleep(20 * time.Millisecond) // the others ask for the turn meanwhile
				mu.Lock()
				order = append(order, stream)
				mu.Unlock()
				running.Add(-1)
			})
			require.Equal(t, 3, ran)
		})
	}
	time.Sleep(200 * time.Millisecond) // every pass is waiting
	turn.Release(1)
	passes.Wait()

	require.EqualValues(t, 1, most.Load())
	require.Len(t, order, 9)
	for round := range 3 {
		require.ElementsMatch(t, []string{"logs", "spans", "metrics"}, order[round*3:round*3+3], "%v", order)
	}
	require.True(t, turn.TryAcquire(1), "the turn is free again")
}

func Test_CompactionQueue_LargerWorker_SignalsMergeTogether(t *testing.T) {
	require.False(t, oneMergeAtATime, "tests run without a small container limit")
	var together, passes sync.WaitGroup
	together.Add(2)
	for _, stream := range []string{"logs", "spans"} {
		queue := NewCompactionQueue(time.Minute, stream)
		queue.memoryBusy = func() bool { return false }
		queue.pause = func(time.Duration) { t.Error("no second look") }
		passes.Go(func() {
			queue.Run([]uuid.UUID{uuid.New()}, func(uuid.UUID) {
				together.Done()
				together.Wait() // hangs when one waits for the other to finish
			})
		})
	}
	passes.Wait()
}

// The first look is in the same second as the correlation scan's start.
func Test_CompactionQueue_SmallWorker_LooksTwiceThenBeforeEveryProject(t *testing.T) {
	queue := smallWorkerQueue(semaphore.NewWeighted(1), "logs")
	var waited time.Duration
	queue.pause = func(pause time.Duration) { waited += pause }
	busy := func(from, until time.Duration) bool { return waited >= from && waited < until }
	queue.memoryBusy = func() bool { return busy(2*time.Second, 6*time.Second) || busy(9*time.Second, 14*time.Second) }
	var startedAt []time.Duration

	queue.Run([]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}, func(uuid.UUID) {
		startedAt = append(startedAt, waited)
		waited += time.Second
	})

	require.Equal(t, []time.Duration{8 * time.Second, 15 * time.Second, 16 * time.Second}, startedAt)
}

func Test_CompactionQueue_SmallWorkerMemoryStaysShort_MergesAfterTheHold(t *testing.T) {
	queue := smallWorkerQueue(semaphore.NewWeighted(1), "logs")
	var waited time.Duration
	queue.pause = func(pause time.Duration) { waited += pause }
	queue.memoryBusy = func() bool { return true }

	ran := queue.Run([]uuid.UUID{uuid.New(), uuid.New(), uuid.New()}, func(uuid.UUID) {})

	require.Equal(t, 3, ran)
	require.Equal(t, turnHoldMax, waited, "once a pass, not once a project")
}

// The uploads after a pass must not wait for the other signals' long merges.
func Test_CompactionQueue_SmallWorkerBudgetSpentWaitingForItsTurn_EndsThePass(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	queue := smallWorkerQueue(turn, "logs")
	var spent atomic.Int64
	start := time.Now()
	queue.now = func() time.Time { return start.Add(time.Duration(spent.Load())) }
	first, second := uuid.New(), uuid.New()
	var others sync.WaitGroup
	var compacted []uuid.UUID

	ran := queue.Run([]uuid.UUID{first, second}, func(projectID uuid.UUID) {
		compacted = append(compacted, projectID)
		others.Go(func() { _ = turn.Acquire(t.Context(), 1) })
		time.Sleep(50 * time.Millisecond) // it waits before this pass asks again
		time.AfterFunc(50*time.Millisecond, func() { spent.Store(int64(time.Hour)) })
	})

	others.Wait()
	require.Equal(t, 1, ran)
	require.Equal(t, []uuid.UUID{first}, compacted)
	require.True(t, queue.behind[second], "it goes first next pass")
	turn.Release(1)
	require.True(t, turn.TryAcquire(1), "the pass that gave up left nothing behind")
}

func Test_CompactionQueue_ShuttingDown_StartsNoMergeAndStopsWaiting(t *testing.T) {
	projects := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	var stopping atomic.Bool
	compacted := 0
	stopAfterOne := func(uuid.UUID) { compacted++; stopping.Store(true) }

	for name, queue := range map[string]*CompactionQueue{
		"larger worker": NewCompactionQueue(time.Minute, "logs"),
		"small worker":  smallWorkerQueue(semaphore.NewWeighted(1), "logs"),
	} {
		stopping.Store(false)
		compacted = 0
		queue.stopping = stopping.Load
		require.Equal(t, 1, queue.Run(projects, stopAfterOne), name)
		require.Equal(t, 1, compacted, name)

		stopping.Store(false)
		queue.memoryBusy = func() bool { return true }
		queue.pause = func(time.Duration) { stopping.Store(true) }
		require.Zero(t, queue.Run(projects, stopAfterOne), "%s waiting for memory", name)
	}

	stopping.Store(false)
	held := semaphore.NewWeighted(1)
	require.NoError(t, held.Acquire(t.Context(), 1))
	waiting := smallWorkerQueue(held, "logs")
	waiting.stopping = stopping.Load
	time.AfterFunc(50*time.Millisecond, func() { stopping.Store(true) })
	require.Zero(t, waiting.Run(projects, stopAfterOne), "waiting for its turn")
}

// The workers recover a panic and end: the other signals must go on.
func Test_CompactionQueue_MergePanics_GivesTheTurnBack(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	queue := smallWorkerQueue(turn, "logs")

	require.Panics(t, func() { queue.Run([]uuid.UUID{uuid.New()}, func(uuid.UUID) { panic("merge") }) })

	require.True(t, turn.TryAcquire(1))
}

func Test_MergeTurns_SmallWorker_TaskRunsAfterTheMerge_OneAtATime(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	require.NoError(t, turn.Acquire(t.Context(), 1))
	turns := &MergeTurns{turn: turn, left: time.Minute}
	var merging atomic.Bool
	merging.Store(true)
	var running, ran atomic.Int32
	var tasks sync.WaitGroup
	for range 4 {
		tasks.Go(func() {
			turns.Run(t.Context(), func() {
				assert.False(t, merging.Load(), "beside a merge")
				assert.EqualValues(t, 1, running.Add(1), "beside another task")
				time.Sleep(5 * time.Millisecond)
				running.Add(-1)
				ran.Add(1)
			})
		})
	}
	time.Sleep(50 * time.Millisecond)
	merging.Store(false)
	turn.Release(1)
	tasks.Wait()
	require.EqualValues(t, 4, ran.Load())
	require.True(t, turn.TryAcquire(1), "the turn is free again")
}

func Test_MergeTurns_LongMerge_TasksWaitOnceThenRunBesideIt(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	require.NoError(t, turn.Acquire(t.Context(), 1))
	turns := &MergeTurns{turn: turn, left: 100 * time.Millisecond}
	started := time.Now()
	ran := 0
	for range 20 {
		turns.Run(t.Context(), func() { ran++ })
	}
	require.Equal(t, 20, ran)
	require.GreaterOrEqual(t, time.Since(started), 100*time.Millisecond)
	require.Less(t, time.Since(started), time.Second, "the wait is for all tasks together")
	require.False(t, turn.TryAcquire(1), "the merge still has its turn")

	turn.Release(1)
	turns.Run(t.Context(), func() { assert.False(t, turn.TryAcquire(1), "a free turn is still taken") })
}

func Test_MergeTurns_TaskPanics_GivesTheTurnBack(t *testing.T) {
	turn := semaphore.NewWeighted(1)
	turns := &MergeTurns{turn: turn, left: time.Minute}
	require.Panics(t, func() { turns.Run(t.Context(), func() { panic("scan") }) })
	turns.Run(t.Context(), func() {})
	require.True(t, turn.TryAcquire(1))
}

func Test_MergeTurns_LargerWorker_TasksDontWait(t *testing.T) {
	turns := &MergeTurns{}
	first, second := make(chan struct{}), make(chan struct{})
	go turns.Run(t.Context(), func() { <-first; close(second) })
	turns.Run(t.Context(), func() { close(first); <-second })
}

// smallWorkerQueue takes turns on turn, with memory free and no pauses.
func smallWorkerQueue(turn *semaphore.Weighted, stream string) *CompactionQueue {
	queue := NewCompactionQueue(time.Minute, stream)
	queue.turn = turn
	queue.memoryBusy = func() bool { return false }
	queue.pause = func(time.Duration) {}
	return queue
}
