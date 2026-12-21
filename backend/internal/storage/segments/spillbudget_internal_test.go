package segments

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Short-lived handles share one budget: each gets at most half of what is
// left (so the next one still finds room), never less than the minimum, and
// a closed handle's share comes back.
func Test_GrantSpill_SharesTheBudgetAndFreesClosedHandles(t *testing.T) {
	t.Cleanup(func() {
		spillGrants = map[string]int64{}
		spillBudget = MemoryLimitBytes(DefaultSpillBudget)
	})
	spillGrants = map[string]int64{}
	spillBudget = MemoryLimitBytes("10GB")
	root := t.TempDir()
	dir := func(name string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}

	first, second, third := dir("a"), dir("b"), dir("c")
	assert.Equal(t, MemoryLimitBytes("5GB"), grantSpill(first))
	assert.Equal(t, MemoryLimitBytes("2.5GB"), grantSpill(second))
	assert.Equal(t, MemoryLimitBytes("1.25GB"), grantSpill(third))
	assert.Equal(t, MemoryLimitBytes("1.25GB"), SpillGrant(third))

	_ = os.RemoveAll(first)
	assert.Equal(t, MemoryLimitBytes("3.125GB"), grantSpill(dir("d")))

	spillBudget = MemoryLimitBytes("100MB")
	assert.Equal(t, minSpillGrant, grantSpill(dir("e")), "never less than the minimum")
	spillBudget = MemoryLimitBytes("100GB")
	spillGrants = map[string]int64{}
	assert.Equal(t, MemoryLimitBytes(DefaultMaxSpillSize), grantSpill(dir("f")), "never more than one handle's cap")
}
