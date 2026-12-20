package logs_ingester

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_FlushSourceIndex_WhenTwoWorkersFlushTheSameSourcesAtOnce_NeitherDeadlocks(t *testing.T) {
	projectID := uuid.New()
	at := time.Now().UTC().Add(-time.Minute)
	const sources, rounds = 2000, 4

	for round := range rounds {
		indexes := []*sourceIndex{newSourceIndex(), newSourceIndex()}
		for _, index := range indexes {
			for i := range sources {
				index.observe(projectID, map[string]any{"k8s_pod_name": fmt.Sprintf("pod-%d", i)}, at)
			}
		}
		var wg sync.WaitGroup
		errs := make([]error, len(indexes))
		for i, index := range indexes {
			wg.Go(func() { errs[i] = index.flush(projectID) })
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err, "round %d", round)
		}
	}

	var count int64
	require.NoError(t, storage.GetDb().Raw(
		`SELECT count(*) FROM log_source_index WHERE project_id = ?`, projectID,
	).Scan(&count).Error)
	assert.Equal(t, int64(sources), count)
	t.Cleanup(func() {
		_ = storage.GetDb().Exec(`DELETE FROM log_source_index WHERE project_id = ?`, projectID).Error
	})
}
