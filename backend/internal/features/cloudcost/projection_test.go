package cloudcost

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

func Test_CostForecast_AConnectionWithoutOne_CountsAtItsOwnAverage(t *testing.T) {
	f := newFixture(t, "Cost mixed forecast")
	forecasted := batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Amazon EC2", 10)...)
	forecasted.Forecast = []spec.CostForecast{{Month: "2026-11", Currency: "USD", RemainingMicros: 220_000_000}}
	f.send(t, f.apiKey, forecasted, http.StatusOK)
	usd, budget := f.summary(t), f.budget(t, Filters{})
	assert.Equal(t, MethodForecast, usd.ForecastMethod)
	assert.InDelta(t, 300, *usd.Forecast, 1e-9)
	assert.Equal(t, MethodForecast, budget.Method)

	// The second connection has 5 a day and no forecast: 40 so far, 22 more days.
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Amazon S3", 5)...), http.StatusOK)
	// A third one cost nothing for months, and holds nothing back.
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceAPI, "2026-08-01", "2026-11-09"), http.StatusOK)

	usd, budget = f.summary(t), f.budget(t, Filters{})
	require.NotNil(t, usd.Forecast)
	assert.InDelta(t, 450, *usd.Forecast, 1e-9)
	assert.Equal(t, MethodMixed, usd.ForecastMethod)
	assert.InDelta(t, 450, budget.Projected, 1e-9)
	assert.Equal(t, MethodMixed, budget.Method)

	// A connection that stopped reading cost keeps what it spent and adds nothing.
	stopped := uuid.New()
	f.send(t, f.apiKey, batch(stopped, spec.CostSourceAPI, "2026-10-01", "2026-11-05",
		daily("2026-10-25", "2026-11-05", "Amazon RDS", 4)...), http.StatusOK)
	f.retire(t, stopped)
	usd = f.summary(t)
	assert.InDelta(t, 470, *usd.Forecast, 1e-9)

	// A forecast read four days ago is too old.
	require.NoError(t, storage.GetDb().Exec(`UPDATE cloud_cost_forecasts SET updated_at = ? WHERE project_id = ?`,
		testNow.AddDate(0, 0, -4), f.project).Error)
	usd = f.summary(t)
	assert.Equal(t, MethodRunRate, usd.ForecastMethod)
	assert.InDelta(t, 470, *usd.Forecast, 1e-9)
}

func Test_CostForecast_ReadDaysAgo_DoesntCountThoseDaysTwice(t *testing.T) {
	f := newFixture(t, "Cost forecast start")
	payload := batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Amazon EC2", 10)...)
	payload.Forecast = []spec.CostForecast{{Month: "2026-11", Currency: "USD", RemainingMicros: 240_000_000}}
	f.send(t, f.apiKey, payload, http.StatusOK)
	require.NoError(t, storage.GetDb().Exec(`UPDATE cloud_cost_forecasts SET updated_at = ? WHERE project_id = ?`,
		testNow.AddDate(0, 0, -2), f.project).Error)

	assert.InDelta(t, 300, *f.summary(t).Forecast, 1e-9, "6 days before November 7, and what follows from then")
}

func Test_CostRunRateAndComparison_LeaveOutDaysThatHaventArrived(t *testing.T) {
	f := newFixture(t, "Cost late days")
	rows := daily("2026-10-01", "2026-11-06", "Amazon EC2", 10)
	// The day before yesterday is partly there and estimated; nothing yet for the last two days.
	partly := row("2026-11-07", "111111111111", "Amazon EC2", "", "USD", 2_000_000, 2_000_000)
	partly.Estimated = true
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, "2026-10-01", "2026-11-09",
		append(rows, partly)...), http.StatusOK)

	usd, budget := f.summary(t), f.budget(t, Filters{Service: []string{"Amazon EC2"}})

	assert.InDelta(t, 62, budget.Spent, 1e-9)
	assert.InDelta(t, 300, budget.Projected, 1e-9)
	assert.InDelta(t, 300, *usd.Forecast, 1e-9)
	assert.InDelta(t, 90, usd.LastMonthSameDays, 1e-9)
	assert.Equal(t, &MonthComparison{Through: "2026-11-06", MonthToDate: 60, LastMonth: 60}, usd.Compared)
}

func Test_CostRunRate_AveragesDeliveredDaysOnly_AndNothingIsComparedAcrossAGap(t *testing.T) {
	f := newFixture(t, "Cost gap run rate")
	connection := uuid.New()
	f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-10-01", "2026-11-02",
		daily("2026-10-01", "2026-11-02", "Amazon EC2", 10)...), http.StatusOK)
	f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-05", "2026-11-09",
		daily("2026-11-05", "2026-11-08", "Amazon EC2", 10)...), http.StatusOK)

	usd := f.summary(t)

	// 60 on six days, then 10 on each of the 22 days after November 8.
	assert.InDelta(t, 280, *usd.Forecast, 1e-9)
	assert.Nil(t, usd.Compared)
}

func Test_CostBudget_OnATag_IsNotAvailableWithoutAnExport(t *testing.T) {
	f := newFixture(t, "Cost tag budget")
	team := Filters{Tags: map[string][]string{"team": {"checkout"}}}
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Amazon EC2", 10)...), http.StatusOK)

	assert.Equal(t, CoverageNone, f.budget(t, team).Coverage)
	assert.Equal(t, CoverageFull, f.budget(t, Filters{}).Coverage)
	byTag := ExploreRequest{From: "2026-11-01", To: "2026-11-06", Granularity: GranularityMonthly, GroupBy: "tag:team"}
	response := f.explore(t, byTag)
	assert.Equal(t, CoverageNone, response.Periods[0].Coverage)
	assert.Empty(t, response.Currencies, "not untagged: the billing API doesn't say")

	rows := daily("2026-11-01", "2026-11-06", "Amazon EC2", 3)
	for i := range rows {
		rows[i].Tags = map[string]string{"team": "checkout"}
	}
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, "2026-11-01", "2026-11-09", rows...), http.StatusOK)
	budget := f.budget(t, team)
	assert.Equal(t, CoveragePartial, budget.Coverage)
	assert.InDelta(t, 18, budget.Spent, 1e-9)
	response = f.explore(t, byTag)
	assert.Equal(t, CoveragePartial, response.Periods[0].Coverage)
	assert.InDelta(t, 18, total(response, "USD"), 1e-9)
}

func Test_CostBudget_OnATagAndAnAccount_GoesByThatAccountsConnection(t *testing.T) {
	f := newFixture(t, "Cost account tag budget")
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Amazon EC2", 10)...), http.StatusOK)
	exported := daily("2026-10-01", "2026-11-09", "Amazon EC2", 3)
	for i := range exported {
		exported[i].SubAccount = "222222222222"
		exported[i].Tags = map[string]string{"team": "checkout"}
	}
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, "2026-10-01", "2026-11-09", exported...),
		http.StatusOK)
	of := func(account string) Filters {
		return Filters{Account: []string{account}, Tags: map[string][]string{"team": {"checkout"}}}
	}

	assert.Equal(t, CoverageNone, f.budget(t, of("111111111111")).Coverage, "read from the billing API: no tags")
	assert.Equal(t, CoverageFull, f.budget(t, of("222222222222")).Coverage)
	assert.Equal(t, CoveragePartial, f.budget(t, of("333333333333")).Coverage, "an account nobody has read")
}

func Test_CostBudget_OnARegion_IsNotAvailableWhenAzureGivesNone(t *testing.T) {
	f := newFixture(t, "Cost region budget")
	group := batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09",
		daily("2026-10-25", "2026-11-08", "Virtual Machines", 10)...)
	group.Provider = spec.ProviderAzure
	f.send(t, f.apiKey, group, http.StatusOK)
	region := Filters{Region: []string{"westeurope"}}
	assert.Equal(t, CoverageNone, f.budget(t, region).Coverage)

	located := daily("2026-10-25", "2026-11-08", "Virtual Machines", 2)
	for i := range located {
		located[i].Region = "westeurope"
	}
	subscription := batch(uuid.New(), spec.CostSourceAPI, "2026-10-01", "2026-11-09", located...)
	subscription.Provider = spec.ProviderAzure
	f.send(t, f.apiKey, subscription, http.StatusOK)
	budget := f.budget(t, region)
	assert.Equal(t, CoveragePartial, budget.Coverage)
	assert.InDelta(t, 16, budget.Spent, 1e-9)
}

func Test_CostSummary_Daily_IsNinetyDays(t *testing.T) {
	f := newFixture(t, "Cost ninety days")
	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceAPI, "2026-07-01", "2026-11-09",
		daily("2026-07-01", "2026-11-09", "Amazon EC2", 1)...), http.StatusOK)

	points := f.summary(t).Daily

	require.Len(t, points, 90)
	assert.Equal(t, "2026-08-12", points[0].Day)
}

func Test_CostSummary_OpenAnomalies_CountsTheDaysTheListShows(t *testing.T) {
	f := newFixture(t, "Cost anomaly count")
	for _, back := range []int{5, 60, 89, 90} {
		require.NoError(t, storage.GetDb().Exec(`INSERT INTO cost_anomalies (project_id, connection_id, day,
				sub_account, service, currency, expected, actual, score) VALUES (?, ?, ?, '1', 'S3', 'USD', 1, 100, 9)`,
			f.project, uuid.New(), testNow.AddDate(0, 0, -back).Format(dayLayout)).Error)
	}

	summary, err := f.service.Summary(context.Background(), []uuid.UUID{f.project})
	require.NoError(t, err)
	assert.EqualValues(t, 3, summary.OpenAnomalies)
	var listed []AnomalyDTO
	test_utils.MakeGetRequestAndUnmarshal(t, f.router, "/api/v1/cloud-cost/anomalies?from=2026-08-12", f.auth,
		http.StatusOK, &listed)
	assert.Len(t, listed, 3)
}

// daily is a row of dollars for each day.
func daily(from, to, service string, dollars int64) []spec.CostRow {
	first, _ := parseDay(from)
	last, _ := parseDay(to)
	var rows []spec.CostRow
	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		rows = append(rows, row(day.Format(dayLayout), "111111111111", service, "", "USD",
			dollars*1_000_000, dollars*1_000_000))
	}
	return rows
}

func (f *fixture) summary(t *testing.T) CurrencySummary {
	t.Helper()
	var summary SummaryDTO
	test_utils.MakeGetRequestAndUnmarshal(t, f.router, "/api/v1/cloud-cost/summary", f.auth, http.StatusOK, &summary)
	require.Len(t, summary.Currencies, 1)
	return summary.Currencies[0]
}

func (f *fixture) budget(t *testing.T, filters Filters) BudgetDTO {
	t.Helper()
	var budget BudgetDTO
	test_utils.MakePostRequestAndUnmarshal(t, f.router, fmt.Sprintf("/api/v1/projects/%s/cost-budgets", f.project),
		f.auth, BudgetRequest{Name: "Contoso " + uuid.NewString(), Currency: "USD", Amount: 1000, Filters: filters},
		http.StatusOK, &budget)
	return budget
}
