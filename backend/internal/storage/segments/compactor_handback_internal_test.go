package segments

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// DuckDB keeps what a merge freed for a second or two, and the next merge of a
// 1 GiB worker came on top. Setting the limit again returns it.
func Test_ExecGated_OnlyOneMergeFits_HandsMemoryBackAfterEachStatement(t *testing.T) {
	original := oneMergeAtATime
	t.Cleanup(func() { oneMergeAtATime = original })
	compactor, err := NewCompactor(WithSpillDir(t.TempDir()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = compactor.Close() })
	limit, _ := handleSettings(t, compactor.db)
	statement := fmt.Sprintf("COPY (SELECT 1 AS n) TO '%s' (FORMAT PARQUET)", filepath.Join(t.TempDir(), "n.parquet"))
	limitAfter := func(statement string) string {
		_, err := compactor.db.Exec("SET memory_limit = '300MB'") // another one, to see it set again
		require.NoError(t, err)
		_ = compactor.execGated(true, statement)
		after, _ := handleSettings(t, compactor.db)
		return after
	}

	oneMergeAtATime = true
	require.Equal(t, limit, limitAfter(statement))
	require.Equal(t, limit, limitAfter("SELECT * FROM missing"), "a failed one leaves memory too")

	oneMergeAtATime = false
	require.NotEqual(t, limit, limitAfter(statement), "larger workers keep it for the next merge")
}

// A cold merge's check of the ids holds up to 210 MB, and the copy came on top.
func Test_ColdMerge_OnlyOneMergeFits_HandsBackTheIDCheckBeforeTheCopy(t *testing.T) {
	original := oneMergeAtATime
	t.Cleanup(func() { oneMergeAtATime = original })
	compactor, dir := newRepeatsCompactor(t)
	records := writeRepeatInputs(t, compactor, dir, fmt.Sprintf(repeatedRows, 0), fmt.Sprintf(repeatedRows, 1_000))
	limit, _ := handleSettings(t, compactor.db)
	rowsWithTheLimitSetAgain := func() int {
		_, err := compactor.db.Exec("SET memory_limit = '300MB'")
		require.NoError(t, err)
		merged, err := compactor.MergeSegmentsWhere(records, dir, LevelCold,
			"current_setting('memory_limit') = ?", []any{limit})
		require.NoError(t, err)
		return merged.RowCount
	}

	oneMergeAtATime = true
	require.Equal(t, 2_000, rowsWithTheLimitSetAgain())

	oneMergeAtATime = false
	require.Zero(t, rowsWithTheLimitSetAgain(), "larger workers keep it")
}
