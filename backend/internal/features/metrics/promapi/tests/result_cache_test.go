package metrics_promapi_tests

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A dashboard's range query asked again within its step is answered from the
// shared result (storage failing now proves it isn't run again), and only to
// readers of the project.
func Test_RangeQuery_AskedAgainWithinItsStep_IsServedFromTheSharedResult(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Shared Range")
	now := time.Now().UTC().Truncate(time.Minute).Add(time.Minute)
	path := fmt.Sprintf("query_range?query=sum(http_requests_total)&start=%d&end=%d&step=60",
		now.Add(-15*time.Minute).Unix(), now.Unix())
	owner := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+fixture.owner.Token) }

	first := promapiGet(t, fixture, path, owner)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Contains(t, first.Body.String(), `"resultType":"matrix"`)

	metrics_testsupport.FailSampleReads(t, nil)
	again := promapiGet(t, fixture, path, owner)
	require.Equal(t, http.StatusOK, again.Code, again.Body.String())
	assert.JSONEq(t, first.Body.String(), again.Body.String())

	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
	refused := promapiGet(t, fixture, path, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+outsider.Token)
	})
	assert.Equal(t, http.StatusForbidden, refused.Code)
}

// A failed range query is not kept: once storage recovers the same range answers.
func Test_RangeQuery_AfterAFailure_RunsAgain(t *testing.T) {
	fixture := setUpFixtureWithKey(t, "Promapi Failure Not Kept")
	now := time.Now().UTC().Truncate(time.Minute).Add(time.Minute)
	path := fmt.Sprintf("query_range?query=sum(http_requests_total)&start=%d&end=%d&step=60",
		now.Add(-15*time.Minute).Unix(), now.Unix())
	owner := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+fixture.owner.Token) }

	t.Run("storage failing", func(t *testing.T) {
		metrics_testsupport.FailSampleReads(t, nil)
		failed := promapiGet(t, fixture, path, owner)
		require.Equal(t, http.StatusInternalServerError, failed.Code, failed.Body.String())
	})
	recovered := promapiGet(t, fixture, path, owner)
	require.Equal(t, http.StatusOK, recovered.Code, recovered.Body.String())
}
