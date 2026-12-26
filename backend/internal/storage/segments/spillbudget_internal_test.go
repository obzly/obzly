package segments

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withSpillBudget sets the budget and one handle's cap for a test.
func withSpillBudget(t *testing.T, budget, most string) {
	t.Helper()
	SetSpillBudget(budget)
	SetMaxSpillSize(most)
	t.Cleanup(func() {
		setSpillBudgetBytes(0)
		SetMaxSpillSize(DefaultMaxSpillSize)
	})
}

func spillTestDir(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(path, 0o755))
	return path
}

// Short-lived handles share one budget: each gets part of what is left (so
// the next one still finds room), never less than the minimum, and a closed
// handle's share comes back.
func Test_GrantSpill_SharesTheBudgetAndFreesClosedHandles(t *testing.T) {
	withSpillBudget(t, "10GB", "8GB")
	root := t.TempDir()
	first, second, third := spillTestDir(t, root, "a"), spillTestDir(t, root, "b"), spillTestDir(t, root, "c")

	assert.Equal(t, MemoryLimitBytes("5GB"), grantSpill(first, 0))
	assert.InDelta(t, 1_666_000_000, grantSpill(second, 0), 1_000_000)
	assert.InDelta(t, 555_000_000, grantSpill(third, 0), 1_000_000)
	assert.InDelta(t, 555_000_000, SpillGrant(third), 1_000_000)

	require.NoError(t, os.RemoveAll(first))
	assert.InDelta(t, 3_518_000_000, grantSpill(spillTestDir(t, root, "d"), 0), 1_000_000)
	assert.Equal(t, int64(100_000_000), grantSpill(spillTestDir(t, root, "small"), 100_000_000),
		"no more than the caller asks for")

	SetSpillBudget("100MB")
	assert.Equal(t, int64(25_000_000), grantSpill(spillTestDir(t, root, "e"), 0), "a quarter of a small budget")
	SetSpillBudget("2GB")
	assert.Equal(t, minSpillGrant, grantSpill(spillTestDir(t, root, "g"), 0), "never less than the minimum")
	SetSpillBudget("100GB")
	assert.Equal(t, MemoryLimitBytes("8GB"), grantSpill(spillTestDir(t, root, "f"), 0), "never more than one handle's cap")
}

// Queries that reserve much and spill nothing leave searches and merges a
// quarter of the budget.
func Test_GrantSpill_ManyAtOnce_LeaveRoomForLongLivedHandles(t *testing.T) {
	withSpillBudget(t, "12GB", "8GB")
	root := t.TempDir()
	var granted int64
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		granted += grantSpill(spillTestDir(t, root, name), 0)
	}
	assert.InDelta(t, MemoryLimitBytes("9GB"), granted, float64(2*minSpillGrant))
	assert.Equal(t, granted, reservedSpill())
}

// What a search spills now isn't free for a SQL query's grant.
func Test_GrantSpill_LeavesOutWhatLongLivedHandlesSpill(t *testing.T) {
	withSpillBudget(t, "10GB", "8GB")
	handle := &Handle{connector: &handleConnector{}}
	spillMu.Lock()
	spillShares[handle] = &spillShare{used: MemoryLimitBytes("6GB")}
	spillMu.Unlock()
	t.Cleanup(func() { unshareSpill(handle) })

	assert.Equal(t, MemoryLimitBytes("2GB"), grantSpill(spillTestDir(t, t.TempDir(), "a"), 0))
}

// An operator who gave one handle more than the default budget still gets it.
func Test_SpillBudget_WhenUnset_FitsOneHandlesCap(t *testing.T) {
	withSpillBudget(t, "", "8GB")
	budget := func() int64 {
		spillMu.Lock()
		defer spillMu.Unlock()
		return spillBudgetLocked()
	}
	assert.Equal(t, MemoryLimitBytes("12GB"), budget())
	SetMaxSpillSize("50GB")
	assert.Equal(t, MemoryLimitBytes("75GB"), budget())
	SetSpillBudget("20GB")
	assert.Equal(t, MemoryLimitBytes("20GB"), budget(), "a budget that is set stands")
}

func Test_SpillCaps_ShareWhatIsLeft(t *testing.T) {
	const gb = int64(1_000_000_000)
	for name, test := range map[string]struct {
		used []int64
		left int64
		want []int64
	}{
		"all idle: any one may use it all, up to its cap": {[]int64{0, 0, 0}, 12 * gb, []int64{8 * gb, 8 * gb, 8 * gb}},
		"one spilling may go on to the end":               {[]int64{3 * gb, 0}, 4 * gb, []int64{7 * gb, 2 * gb}},
		"two spilling share the rest":                     {[]int64{3 * gb, gb}, 4 * gb, []int64{5 * gb, 3 * gb}},
		"nothing left: the spilling one stops there": {
			[]int64{8 * gb / 2, 0}, 0, []int64{4*gb + spillSlack, minSpillGrant},
		},
		"nothing left: a small spill still gets the minimum": {
			[]int64{spillSlack + 1, 0}, 0, []int64{minSpillGrant, minSpillGrant},
		},
		"over the budget": {[]int64{4 * gb, 0}, -gb, []int64{4*gb + spillSlack, minSpillGrant}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, spillCaps(test.used, test.left, 8*gb))
		})
	}
}

func openSpillTestHandle(t *testing.T) *Handle {
	t.Helper()
	handle, err := OpenHandle(HandleOptions{
		Kind: "test_spill", MemoryLimit: "64MB", SpillRoot: filepath.Join(t.TempDir(), "spill"), Threads: 2,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })
	return handle
}

func spillCapOf(t *testing.T, handle *Handle) int64 {
	t.Helper()
	var setting string
	require.NoError(t, handle.DB.QueryRow("SELECT current_setting('max_temp_directory_size')").Scan(&setting))
	return MemoryLimitBytes(setting)
}

// A SQL query's grant comes out of what the open search handles may spill,
// and goes back to them when the query ends.
func Test_OpenHandle_ItsSpillCapFollowsTheBudget(t *testing.T) {
	withSpillBudget(t, "4GB", "4GB")
	handle := openSpillTestHandle(t)
	about := func(want string) func() bool {
		return func() bool {
			return assert.InDelta(&testing.T{}, MemoryLimitBytes(want), spillCapOf(t, handle), 100_000_000)
		}
	}
	require.Eventually(t, about("4GB"), 5*time.Second, 50*time.Millisecond)

	sandbox := spillTestDir(t, t.TempDir(), "sandbox")
	require.Equal(t, MemoryLimitBytes("2GB"), grantSpill(sandbox, 0))
	require.Eventually(t, about("2GB"), 5*time.Second, 50*time.Millisecond)

	require.NoError(t, os.RemoveAll(sandbox))
	require.Eventually(t, about("4GB"), 5*time.Second, 50*time.Millisecond)
}

// The statement that reopens a broken database can be the one setting its
// cap; the handle must not keep that cap once the budget is free again.
func Test_OpenHandle_WhenItReopensWhileCapped_GetsItsCapBack(t *testing.T) {
	withSpillBudget(t, "4GB", "4GB")
	handle := openSpillTestHandle(t)
	require.Eventually(t, func() bool {
		spillMu.Lock()
		defer spillMu.Unlock()
		return spillShares[handle].cap > 0
	}, 5*time.Second, 10*time.Millisecond)
	before := handle.SpillDirectory()
	_ = breakDatabase(t, handle.DB)

	sandbox := spillTestDir(t, t.TempDir(), "sandbox")
	grantSpill(sandbox, 0)
	require.Eventually(t, func() bool {
		now := handle.SpillDirectory()
		return now != "" && now != before
	}, 5*time.Second, time.Millisecond, "the watcher's own statement reopens it")
	require.NoError(t, os.RemoveAll(sandbox))

	require.Eventually(t, func() bool {
		return spillCapOf(t, handle) > MemoryLimitBytes("3.8GB")
	}, 5*time.Second, 50*time.Millisecond)
}

// Two searches that each fit their own cap would together pass the budget:
// they stop at it instead, and the handles work on.
func Test_OpenHandle_HandlesSpillingAtOnce_StayWithinTheBudget(t *testing.T) {
	withSpillBudget(t, "700MB", "600MB")
	handles := []*Handle{openSpillTestHandle(t), openSpillTestHandle(t)}

	var most int64
	stop, measured := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(measured)
		for {
			var now int64
			for _, handle := range handles {
				now += directorySize(handle.SpillDirectory())
			}
			most = max(most, now)
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	errs := make([]error, len(handles))
	var running sync.WaitGroup
	for i, handle := range handles {
		running.Go(func() {
			_, errs[i] = handle.DB.ExecContext(context.Background(),
				"CREATE TEMP TABLE big AS SELECT i, md5(i::VARCHAR) m, hash(i) h FROM range(12000000) t(i) ORDER BY h")
		})
	}
	running.Wait()
	close(stop)
	<-measured

	failed := 0
	for _, err := range errs {
		if err != nil {
			require.ErrorContains(t, err, "max_temp_directory_size")
			failed++
		}
	}
	require.Positive(t, failed, "both would need more than the budget (spilled %d MB)", most/1_000_000)
	require.Greater(t, most, int64(300_000_000))
	// A handle can pass its part by what it writes between two checks.
	require.Less(t, most, int64(1_000_000_000))
	for _, handle := range handles {
		var one int
		require.NoError(t, handle.DB.QueryRow("SELECT 1").Scan(&one))
	}
}

// The footer handle spills under /tmp, not the data volume: a fixed cap.
func Test_OpenHandle_WithMaxSpill_KeepsItsOwnCap(t *testing.T) {
	handle, err := OpenHandle(HandleOptions{
		Kind: "test_fixed_spill", MemoryLimit: "32MB", SpillRoot: t.TempDir(), MaxSpill: metadataMaxSpill,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = handle.Close() })

	assert.InDelta(t, metadataMaxSpill, spillCapOf(t, handle), 50_000_000)
	spillMu.Lock()
	defer spillMu.Unlock()
	assert.NotContains(t, spillShares, handle)
}
