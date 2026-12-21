package metrics_querying_tests

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	metrics_querying "obzly/internal/features/metrics/querying"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_PromQLQuery_Instant_ReturnsSeededValue(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL", owner.Token, router)

	now := time.Now().UTC()
	require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
		map[uuid.UUID][]*metrics_core.MetricSample{project.ID: {{
			ID: uuid.New(), ProjectID: project.ID, MetricName: "queue_depth",
			Value: 42, Timestamp: now.Add(-30 * time.Second), Type: metrics_core.MetricTypeGauge,
		}}},
	))
	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())

	var response metrics_querying.PromQLQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/metrics/query/promql/"+project.ID.String(),
		"Bearer "+owner.Token,
		metrics_querying.PromQLQueryRequestDTO{Query: "queue_depth", Instant: true, End: &now},
		http.StatusOK, &response)

	assert.Equal(t, "vector", response.ResultType)
	require.Len(t, response.Series, 1)
	assert.Equal(t, 42.0, response.Series[0].Points[0].Value)
}

func Test_PromQLQuery_InvalidExpression_ReturnsParseError(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL bad", owner.Token, router)

	resp := test_utils.MakePostRequest(t, router, "/api/v1/metrics/query/promql/"+project.ID.String(),
		"Bearer "+owner.Token, metrics_querying.PromQLQueryRequestDTO{Query: "rate(foo[5m"}, http.StatusBadRequest)
	assert.Contains(t, string(resp.Body), "invalid PromQL")
}

func Test_PromQLQuery_NonMember_ReturnsForbidden(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL private", owner.Token, router)
	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)

	test_utils.MakePostRequest(t, router, "/api/v1/metrics/query/promql/"+project.ID.String(),
		"Bearer "+outsider.Token, metrics_querying.PromQLQueryRequestDTO{Query: "up"}, http.StatusForbidden)
}

func Test_PromQLQuery_WithMaxSeries_ReturnsMoreThanDefaultLimit(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL many", owner.Token, router)

	now := time.Now().UTC()
	samples := make([]*metrics_core.MetricSample, 0, 150)
	for i := range 150 {
		samples = append(samples, &metrics_core.MetricSample{
			ID: uuid.New(), ProjectID: project.ID, MetricName: "check_up",
			Labels: map[string]string{"check_id": fmt.Sprintf("c%03d", i)},
			Value:  1, Timestamp: now.Add(-30 * time.Second), Type: metrics_core.MetricTypeGauge,
		})
	}
	require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
		map[uuid.UUID][]*metrics_core.MetricSample{project.ID: samples},
	))
	require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())

	url := "/api/v1/metrics/query/promql/" + project.ID.String()
	var limited metrics_querying.PromQLQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token,
		metrics_querying.PromQLQueryRequestDTO{Query: "check_up", Instant: true, End: &now},
		http.StatusOK, &limited)
	assert.Len(t, limited.Series, 100)
	assert.True(t, limited.Truncated)

	var all metrics_querying.PromQLQueryResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token,
		metrics_querying.PromQLQueryRequestDTO{Query: "check_up", Instant: true, End: &now, MaxSeries: 1000},
		http.StatusOK, &all)
	assert.Len(t, all.Series, 150)
	assert.False(t, all.Truncated)
}

// Storage failing under a valid query answers 500 with a fixed message. The
// cause (which names the fragment, the executor and the segment file) used
// to come back in a 400 as "invalid PromQL: ...", from building the query
// (its pushed-down fragments) and from evaluating it alike.
func Test_PromQLQuery_WhenStorageFails_Returns500WithoutTheCause(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL storage failure", owner.Token, router)
	metrics_testsupport.FailSampleReads(t, nil)

	for _, expression := range []string{"sum(rate(queue_depth[5m]))", "queue_depth"} {
		resp := test_utils.MakePostRequest(t, router, "/api/v1/metrics/query/promql/"+project.ID.String(),
			"Bearer "+owner.Token, metrics_querying.PromQLQueryRequestDTO{Query: expression},
			http.StatusInternalServerError)

		assert.JSONEq(t, `{"error":"failed to execute the PromQL query"}`, string(resp.Body), expression)
	}
}

// A limit storage sets is the caller's to fix: its text still reaches them.
func Test_PromQLQuery_WhenStorageRefusesForALimit_ReturnsTheLimit(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL storage limit", owner.Token, router)
	metrics_testsupport.FailSampleReads(t, fmt.Errorf("failed to merge query fragments: %w",
		&metrics_core.LimitError{Message: "query returns more than 10 points; narrow the time range or matchers"}))

	resp := test_utils.MakePostRequest(t, router, "/api/v1/metrics/query/promql/"+project.ID.String(),
		"Bearer "+owner.Token, metrics_querying.PromQLQueryRequestDTO{Query: "sum(rate(queue_depth[5m]))"},
		http.StatusBadRequest)

	assert.JSONEq(t,
		`{"error":"invalid PromQL: query returns more than 10 points; narrow the time range or matchers"}`,
		string(resp.Body))
}

// An instant query asking for an aligned end is evaluated at the end
// rounded down and shared until the next multiple: the same query again
// gets the kept result (a sample written since doesn't show), while one
// without alignSeconds, or with another series limit, runs.
func Test_PromQLQuery_InstantWithAlignSeconds_SharesTheAlignedResult(t *testing.T) {
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("PromQL aligned", owner.Token, router)
	url := "/api/v1/metrics/query/promql/" + project.ID.String()

	// An hour ago: the window is closed, so the entry keeps for alignSeconds.
	end := time.Now().UTC().Add(-time.Hour)
	aligned := time.UnixMilli(end.UnixMilli() / 300_000 * 300_000).UTC()
	store := func(value float64, at time.Time) {
		require.NoError(t, metrics_core.GetMetricCoreRepository().StoreSamplesBatch(
			map[uuid.UUID][]*metrics_core.MetricSample{project.ID: {{
				ID: uuid.New(), ProjectID: project.ID, MetricName: "synthetics_duration_seconds",
				Labels: map[string]string{"check_id": "c1"}, Value: value, Timestamp: at,
				Type: metrics_core.MetricTypeGauge,
			}}},
		))
		require.NoError(t, metrics_core.GetMetricCoreRepository().ForceFlush())
	}
	query := func(request metrics_querying.PromQLQueryRequestDTO) metrics_querying.PromQLQueryResponseDTO {
		var response metrics_querying.PromQLQueryResponseDTO
		test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, request,
			http.StatusOK, &response)
		require.Len(t, response.Series, 1)
		return response
	}
	const expression = "max(synthetics_duration_seconds)"

	store(0.42, aligned.Add(-30*time.Second))
	first := query(metrics_querying.PromQLQueryRequestDTO{
		Query: expression, Instant: true, End: &end, AlignSeconds: 300,
	})
	assert.Equal(t, 0.42, first.Series[0].Points[0].Value)
	assert.True(t, first.Series[0].Points[0].Timestamp.Equal(aligned), "evaluated at the aligned end")

	store(0.07, aligned.Add(-10*time.Second))
	later := end.Add(-time.Duration(end.UnixMilli()-aligned.UnixMilli()) * time.Millisecond / 2)
	shared := query(metrics_querying.PromQLQueryRequestDTO{
		Query: expression, Instant: true, End: &later, AlignSeconds: 300,
	})
	assert.Equal(t, 0.42, shared.Series[0].Points[0].Value, "the same aligned window is shared")

	fresh := query(metrics_querying.PromQLQueryRequestDTO{Query: expression, Instant: true, End: &aligned})
	assert.Equal(t, 0.07, fresh.Series[0].Points[0].Value, "without alignSeconds the query runs")
	otherLimit := query(metrics_querying.PromQLQueryRequestDTO{
		Query: expression, Instant: true, End: &end, AlignSeconds: 300, MaxSeries: 500,
	})
	assert.Equal(t, 0.07, otherLimit.Series[0].Points[0].Value, "another series limit is another entry")

	outsider := users_testing.CreateTestUser(users_enums.UserRoleMember)
	test_utils.MakePostRequest(t, router, url, "Bearer "+outsider.Token, metrics_querying.PromQLQueryRequestDTO{
		Query: expression, Instant: true, End: &end, AlignSeconds: 300,
	}, http.StatusForbidden)
}
