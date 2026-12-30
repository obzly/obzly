package cloudcost

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

func Test_CostAnomalies_NewAndStoppedSpend_AreFlaggedOnce(t *testing.T) {
	f := newFixture(t, "Cost new spend")
	yesterday := utcDay(testNow).AddDate(0, 0, -1)
	const weeks = 10 * 7
	day := func(back int) string { return yesterday.AddDate(0, 0, -back).Format(dayLayout) }
	rows := daily(day(weeks), day(0), "Amazon RDS", 1000)
	// Started four days ago, and stays.
	rows = append(rows, daily(day(4), day(0), "Amazon SageMaker", 300)...)
	// Stopped after five days ago.
	rows = append(rows, daily(day(weeks), day(5), "Amazon Redshift", 200)...)
	// Its last day isn't there yet: late, not stopped.
	rows = append(rows, daily(day(weeks), day(1), "Amazon EC2", 100)...)
	// A monthly fee comes again.
	for _, back := range []int{3, 33, 63} {
		rows = append(rows, daily(day(back), day(back), "AWS Support", 400)...)
	}
	// Runs now and then.
	rows = append(rows, daily(day(weeks), day(30), "AWS Glue", 90)...)

	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, day(weeks), day(0), rows...), http.StatusOK)

	flagged := map[string][]string{}
	for _, anomaly := range f.anomalies(t) {
		if anomaly.Service != "" {
			flagged[anomaly.Service] = append(flagged[anomaly.Service], anomaly.Day)
		}
	}
	assert.Equal(t, map[string][]string{"Amazon SageMaker": {day(4)}, "Amazon Redshift": {day(4)}}, flagged)
}

func Test_CostAnomalies_ANewConnection_OrDaysNeverDelivered_AreNotNewSpend(t *testing.T) {
	f := newFixture(t, "Cost first weeks")
	yesterday := utcDay(testNow).AddDate(0, 0, -1)
	day := func(back int) string { return yesterday.AddDate(0, 0, -back).Format(dayLayout) }
	rows := daily(day(20), day(0), "Amazon RDS", 1000)
	rows = append(rows, daily(day(2), day(0), "Amazon SageMaker", 300)...)

	f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, day(20), day(0), rows...), http.StatusOK)

	assert.Empty(t, f.anomalies(t), "three weeks don't say what is usual")
}

func Test_CostHistory_ServiceNamesOfAnotherSource_DontMakeItNew(t *testing.T) {
	day := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	history := costHistory{days: map[string]dayValue{"2026-11-08": {amount: 500}},
		delivered: map[string]deliveredDay{"2026-11-08": {source: spec.CostSourceExport}}, last: "2026-11-08"}
	for week := 1; week <= anomalyWeeks; week++ {
		history.delivered[day.AddDate(0, 0, -7*week).Format(dayLayout)] = deliveredDay{source: spec.CostSourceAPI}
	}

	_, flagged := history.check(day)

	assert.False(t, flagged)
}

func Test_MedianOf_NoValues_IsZero(t *testing.T) {
	assert.Zero(t, medianOf(nil))
	assert.InDelta(t, 2.5, medianOf([]float64{4, 1, 3, 2}), 1e-9)
}

func (f *fixture) anomalies(t *testing.T) []AnomalyDTO {
	t.Helper()
	var anomalies []AnomalyDTO
	test_utils.MakeGetRequestAndUnmarshal(t, f.router, "/api/v1/cloud-cost/anomalies", f.auth, http.StatusOK,
		&anomalies)
	return anomalies
}
