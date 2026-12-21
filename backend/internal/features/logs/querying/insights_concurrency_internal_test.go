package logs_querying

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_CachedInsight_ConcurrentCallersOfOneKey_ComputeOnce(t *testing.T) {
	service := &LogQueryService{}
	var computed atomic.Int64
	compute := func() (*logs_core.VolumeResponseDTO, error) {
		computed.Add(1)
		time.Sleep(200 * time.Millisecond)
		return &logs_core.VolumeResponseDTO{Today: 42}, nil
	}
	key := insightKey("volume", uuid.New(), "single-flight")

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			response, err := cachedInsight(context.Background(), service, key, compute)
			assert.NoError(t, err)
			assert.Equal(t, int64(42), response.Today)
		})
	}
	wg.Wait()
	assert.Equal(t, int64(1), computed.Load())
}

func Test_CachedInsight_WhenTheComputingCallerLeaves_OthersStillGetAnAnswer(t *testing.T) {
	service := &LogQueryService{}
	key := insightKey("volume", uuid.New(), "leader-leaves")
	leaderCtx, leave := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		_, _ = cachedInsight(leaderCtx, service, key, func() (*logs_core.VolumeResponseDTO, error) {
			close(started)
			<-leaderCtx.Done()
			return nil, leaderCtx.Err()
		})
	}()
	<-started

	done := make(chan *logs_core.VolumeResponseDTO)
	go func() {
		response, err := cachedInsight(context.Background(), service, key,
			func() (*logs_core.VolumeResponseDTO, error) { return &logs_core.VolumeResponseDTO{Today: 7}, nil })
		assert.NoError(t, err)
		done <- response
	}()
	time.Sleep(50 * time.Millisecond)
	leave()
	select {
	case response := <-done:
		require.NotNil(t, response)
		assert.Equal(t, int64(7), response.Today)
	case <-time.After(5 * time.Second):
		t.Fatal("the remaining caller got no answer")
	}
}

// Volume's independent reads run together: each grouped count here waits
// for three to be in flight, so read one after another they'd each wait
// out the timeout and the test fails.
func Test_Volume_RunsItsIndependentReadsTogether(t *testing.T) {
	repository := &concurrentCounts{wanted: 3, timeout: 2 * time.Second}
	previous := currentRepository()
	logs_core.SetRepository(repository)
	t.Cleanup(func() { logs_core.SetRepository(previous) })

	started := time.Now()
	response, err := (&LogQueryService{}).volume(context.Background(), uuid.New(), 7, time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, response)
	assert.GreaterOrEqual(t, repository.peak.Load(), int64(3))
	assert.Less(t, time.Since(started), 2*time.Second)
}

// currentRepository is the wired repository, or nil.
func currentRepository() (repository logs_core.LogRepository) {
	defer func() { _ = recover() }()
	return logs_core.GetLogCoreRepository()
}

type concurrentCounts struct {
	logs_core.LogRepository
	wanted   int64
	timeout  time.Duration
	inFlight atomic.Int64
	peak     atomic.Int64
}

func (c *concurrentCounts) ExecuteGroupWindows(
	_ context.Context, _ uuid.UUID, request *logs_core.GroupWindowsRequestDTO,
) (*logs_core.GroupWindowsResponseDTO, error) {
	now := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		peak := c.peak.Load()
		if now <= peak || c.peak.CompareAndSwap(peak, now) {
			break
		}
	}
	deadline := time.Now().Add(c.timeout)
	for c.peak.Load() < c.wanted && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return &logs_core.GroupWindowsResponseDTO{
		Totals:     make([]int64, len(request.Windows)),
		Selections: make([]logs_core.GroupSelectionResultDTO, len(request.Selections)),
	}, nil
}

func (c *concurrentCounts) GetProjectLogStats(uuid.UUID) (*logs_core.LogsStatsDTO, error) {
	return nil, nil
}
