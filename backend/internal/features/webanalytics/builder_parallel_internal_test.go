package webanalytics

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/util/geoip"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// overlapRepository records how many projects' reads run at once.
type overlapRepository struct {
	logs_core.LogRepository
	mu       sync.Mutex
	inFlight map[uuid.UUID]int
	most     int
}

func (r *overlapRepository) ExecuteScopedSQL(projectID uuid.UUID, request *logs_core.ScopedSQLRequestDTO,
) ([]*logs_core.SQLQueryResponseDTO, error) {
	r.mu.Lock()
	r.inFlight[projectID]++
	r.most = max(r.most, len(r.inFlight))
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.inFlight[projectID]--; r.inFlight[projectID] == 0 {
			delete(r.inFlight, projectID)
		}
		r.mu.Unlock()
	}()
	time.Sleep(30 * time.Millisecond)
	return r.LogRepository.ExecuteScopedSQL(projectID, request)
}

func Test_BuildProjects_WithTwoSmallProjects_BuildsThemAtTheSameTime(t *testing.T) {
	first, second := newTestEnv(t), newTestEnv(t)
	reads := &overlapRepository{LogRepository: logs_core.GetLogCoreRepository(), inFlight: map[uuid.UUID]int{}}
	builder := parallelTestBuilder(reads)

	started := time.Now()
	require.NoError(t, builder.buildProjects(context.Background(), []Settings{*first.settings(t), *second.settings(t)}))

	assert.Equal(t, 2, reads.most, "both projects read at once")
	for _, env := range []*testEnv{first, second} {
		builds, err := repo.builds(context.Background(), env.project.ID, granularityHour,
			env.now().Add(-backfillWindow), env.now())
		require.NoError(t, err)
		assert.Len(t, builds, hoursPerPass)
	}
	t.Logf("2 projects x %d hours built in %s", hoursPerPass, time.Since(started))
}

func Test_BuildProjects_WhenAProjectIsBusy_BuildsItAloneWithAllTheMemory(t *testing.T) {
	busy, small := newTestEnv(t), newTestEnv(t)
	reads := &overlapRepository{LogRepository: logs_core.GetLogCoreRepository(), inFlight: map[uuid.UUID]int{}}
	builder := parallelTestBuilder(reads)
	builder.splits.put(busy.project.ID, 30*time.Minute, builder.now())

	require.NoError(t, builder.buildProjects(context.Background(), []Settings{*busy.settings(t), *small.settings(t)}))

	assert.Equal(t, 1, reads.most, "a busy project takes every share")
}

func parallelTestBuilder(reads logs_core.LogRepository) *Builder {
	now := func() time.Time { return time.Now().UTC() }
	return &Builder{repo, func() logs_core.LogRepository { return reads },
		geoip.NewCountryDB(func() string { return "" }, slog.Default()), slog.Default(), now, newSharedSplitMemory(nil),
		nil, newHourRetries(nil), nil, time.Time{}}
}
