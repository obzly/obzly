package metrics_querying_tests

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	metrics_querying "obzly/internal/features/metrics/querying"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"
	test_utils "obzly/internal/util/testing"

	"github.com/stretchr/testify/require"
)

// Time to uptime and time to p95 of the Synthetics monitor list over 7 days,
// through the HTTP API, with the queries the list sends at once for one
// destination (status now and a range ago, strips, uptime, certificates,
// p95). Before v1.3.5 the list showed nothing until every one was back;
// now uptime shows when all but the p95 are, the p95 after. A second load
// within 5 minutes reads the p95 from the shared result cache
// (alignSeconds). Skipped unless OBZLY_METRICS_BENCH_SYNTHETICS is set
// (-run Benchmark_SyntheticsList -v).
func Test_Benchmark_SyntheticsList(t *testing.T) {
	if os.Getenv("OBZLY_METRICS_BENCH_SYNTHETICS") == "" {
		t.Skip("set OBZLY_METRICS_BENCH_SYNTHETICS to run")
	}
	router := createTestRouter()
	owner := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project, _ := projects_testing.CreateTestProjectWithToken("Synthetics bench", owner.Token, router)
	metrics_testsupport.SeedSyntheticsWeek(t, project.ID, time.Now().UTC().Truncate(time.Minute))
	t.Cleanup(func() { _ = metrics_core.GetMetricCoreRepository().DeleteMetricsByProject(project.ID) })
	url := "/api/v1/metrics/query/promql/" + project.ID.String()

	const week = 604800
	run := func(align int) (toUptime, toP95 time.Duration) {
		now := time.Now().UTC()
		stripStep := week / 48
		to := time.Unix((now.Unix()/int64(stripStep)+1)*int64(stripStep), 0).UTC()
		from := to.Add(-48 * time.Duration(stripStep) * time.Second)
		previous := now.Add(-week * time.Second)
		instant := func(query string, at *time.Time, align int) metrics_querying.PromQLQueryRequestDTO {
			return metrics_querying.PromQLQueryRequestDTO{
				Query: query, Instant: true, End: at, MaxSeries: 10000, AlignSeconds: align,
			}
		}
		ranged := func(query string) metrics_querying.PromQLQueryRequestDTO {
			return metrics_querying.PromQLQueryRequestDTO{
				Query: query, Start: &from, End: &to, StepSeconds: stripStep, MaxSeries: 10000,
			}
		}
		perLocation := fmt.Sprintf(`min by (check_id, location) (min_over_time(synthetics_up[%ds]))`, stripStep)
		cheap := []metrics_querying.PromQLQueryRequestDTO{
			instant(`min by (check_id, location) (last_over_time(synthetics_up[180s]))`, nil, 0),
			instant(`max by (check_id, location) (last_over_time(synthetics_warn[180s]))`, nil, 0),
			ranged(fmt.Sprintf(`sum by (check_id) (%s == bool 0)`, perLocation)),
			ranged(fmt.Sprintf(`count by (check_id) (%s)`, perLocation)),
			ranged(fmt.Sprintf(`max by (check_id) (max_over_time(synthetics_warn[%ds]))`, stripStep)),
			instant(`sum by (check_id) (sum_over_time(synthetics_up[604800s])) / `+
				`sum by (check_id) (count_over_time(synthetics_up[604800s]))`, nil, align),
			instant(`min by (check_id) (last_over_time(synthetics_cert_expiry_seconds[2h]))`, nil, align),
			instant(`min by (check_id, location) (last_over_time(synthetics_up[180s]))`, &previous, 0),
			instant(`max by (check_id, location) (last_over_time(synthetics_warn[180s]))`, &previous, 0),
		}
		p95 := instant(`max by (check_id) (quantile_over_time(0.95, (max by (check_id, location) `+
			`(max_over_time(synthetics_duration_seconds{phase="total"}[300s])))[604800s:300s]))`, nil, align)

		started := time.Now()
		var wait sync.WaitGroup
		send := func(request metrics_querying.PromQLQueryRequestDTO) {
			defer wait.Done()
			var response metrics_querying.PromQLQueryResponseDTO
			test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, request,
				http.StatusOK, &response)
		}
		var p95Series int
		p95Done := make(chan time.Duration, 1)
		go func() {
			var response metrics_querying.PromQLQueryResponseDTO
			test_utils.MakePostRequestAndUnmarshal(t, router, url, "Bearer "+owner.Token, p95,
				http.StatusOK, &response)
			p95Series = len(response.Series)
			p95Done <- time.Since(started)
		}()
		wait.Add(len(cheap))
		for _, request := range cheap {
			go send(request)
		}
		wait.Wait()
		toUptime = time.Since(started)
		toP95 = <-p95Done
		require.Equal(t, metrics_testsupport.SyntheticsWeekChecks, p95Series)
		return toUptime, toP95
	}
	// Each measured load follows one that warms the page cache (and, with
	// align, the result cache: a second viewer within 5 minutes).
	measure := func(label string, align int) {
		var uptimes, p95s []time.Duration
		for range 5 {
			run(align)
			toUptime, toP95 := run(align)
			uptimes = append(uptimes, toUptime)
			p95s = append(p95s, toP95)
		}
		median := func(values []time.Duration) time.Duration {
			sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
			return values[len(values)/2].Round(time.Millisecond)
		}
		together := make([]time.Duration, len(uptimes))
		for i := range uptimes {
			together[i] = max(uptimes[i], p95s[i])
		}
		t.Logf("%-34s uptime shown at %7s, p95 at %7s (both waiting for the p95: %7s)",
			label, median(uptimes), median(p95s), median(together))
	}
	measure("7 days, uncached", 0)
	measure("7 days, aligned (result cache)", 300)
}
