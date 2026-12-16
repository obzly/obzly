package segments

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Short-lived handles share one budget: once it is spoken for, a new one
// gets only the minimum, and a closed handle's share comes back.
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
	assert.Equal(t, MemoryLimitBytes(DefaultMaxSpillSize), grantSpill(first))
	assert.Equal(t, MemoryLimitBytes("2GB"), grantSpill(second))
	assert.Equal(t, minSpillGrant, grantSpill(third))

	_ = os.RemoveAll(first)
	assert.Equal(t, MemoryLimitBytes(DefaultMaxSpillSize)-minSpillGrant, grantSpill(dir("d")))
}
