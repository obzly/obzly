package logs_querying_tests

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Other users' queries fill the project's slots: a new user is refused too,
// until those queries' leases end.
func Test_ExecuteSQLQuery_WhenTheProjectRunsItsMaximumQueries_ReturnsTooManyRequests(t *testing.T) {
	router := CreateLogQueryTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Project limit "+uuid.NewString()[:8], owner.Token, router)
	key := querylimit.ProjectKey("logs", project.ID)
	fillSlots(t, key, config.GetEnv().QueryProjectConcurrency, time.Now().UTC().Add(time.Hour))

	executeSQLQuery(t, project.ID, owner.Token, "SELECT count(*) FROM logs", http.StatusTooManyRequests)

	fillSlots(t, key, config.GetEnv().QueryProjectConcurrency, time.Now().UTC().Add(-time.Second))
	executeSQLQuery(t, project.ID, owner.Token, "SELECT count(*) FROM logs", http.StatusOK)
}

// SQL statements queue for the project's SQL slots instead of failing.
func Test_ExecuteSQLQuery_WhenTheProjectsSQLSlotsAreTaken_WaitsForOne(t *testing.T) {
	router := CreateLogQueryTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("SQL limit "+uuid.NewString()[:8], owner.Token, router)
	key := querylimit.ProjectKey("sql", project.ID)
	fillSlots(t, key, config.GetEnv().QuerySQLProjectConcurrency, time.Now().UTC().Add(time.Hour))
	client := cache.GetCache()
	go func() {
		time.Sleep(time.Second)
		client.Do(context.Background(), client.B().Zrem().Key(key).Member("held-0").Build())
	}()

	started := time.Now().UTC()
	executeSQLQuery(t, project.ID, owner.Token, "SELECT count(*) FROM logs", http.StatusOK)
	require.GreaterOrEqual(t, time.Since(started), time.Second, "it waited for the slot to free")
}

// fillSlots replaces key's members with count queries whose leases end at until.
func fillSlots(t *testing.T, key string, count int, until time.Time) {
	t.Helper()
	client := cache.GetCache()
	ctx := context.Background()
	require.NoError(t, client.Do(ctx, client.B().Del().Key(key).Build()).Error())
	t.Cleanup(func() { client.Do(context.Background(), client.B().Del().Key(key).Build()) })
	for i := range count {
		require.NoError(t, client.Do(ctx, client.B().Zadd().Key(key).ScoreMember().
			ScoreMember(float64(until.UnixMilli()), fmt.Sprintf("held-%d", i)).Build()).Error())
	}
}
