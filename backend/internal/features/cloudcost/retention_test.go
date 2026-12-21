package cloudcost

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

// Cost days and anomalies past their retention go; newer ones stay, and 0
// keeps everything.
func Test_DeleteExpired_DropsCostDaysAndAnomaliesPastTheirRetention(t *testing.T) {
	f := newFixture(t, "Cost retention")
	connection := uuid.New()
	f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-08-01", "2026-11-08",
		row("2026-08-01", "111111111111", "Amazon EC2", "us-east-1", "USD", 7_000_000, 7_000_000),
		row("2026-11-08", "111111111111", "Amazon EC2", "us-east-1", "USD", 4_000_000, 4_000_000)), http.StatusOK)
	for _, day := range []string{"2026-08-01", "2026-11-08"} {
		require.NoError(t, storage.GetDb().Create(&Anomaly{ID: uuid.New(), ProjectID: f.project,
			ConnectionID: connection, Day: day, Currency: "USD", Status: "open", DetectedAt: testNow}).Error)
	}
	days := func() []string {
		var list []string
		require.NoError(t, storage.GetDb().Raw(`SELECT to_char(day, 'YYYY-MM-DD') FROM cloud_cost_daily
			WHERE project_id = ? ORDER BY day`, f.project).Scan(&list).Error)
		return list
	}
	anomalyDays := func() []string {
		var list []string
		require.NoError(t, storage.GetDb().Raw(`SELECT to_char(day, 'YYYY-MM-DD') FROM cost_anomalies
			WHERE project_id = ? ORDER BY day`, f.project).Scan(&list).Error)
		return list
	}

	require.NoError(t, deleteExpired(context.Background(), f.project, testNow, 0, 0))
	assert.Equal(t, []string{"2026-08-01", "2026-11-08"}, days(), "0 keeps forever")

	require.NoError(t, deleteExpired(context.Background(), f.project, testNow, 30, 0))
	assert.Equal(t, []string{"2026-11-08"}, days())
	assert.Equal(t, []string{"2026-08-01", "2026-11-08"}, anomalyDays())

	require.NoError(t, deleteExpired(context.Background(), f.project, testNow.Add(24*time.Hour), 30, 90))
	assert.Equal(t, []string{"2026-11-08"}, anomalyDays())
}
