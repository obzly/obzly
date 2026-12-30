package webanalytics_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A v1.3.10 worker storing an hour locks the totals, then the builds. The
// migration runs beside it: in the other order the two deadlock.
func Test_ExtendWebAnalyticsMigration_LocksTablesInTheOrderAWorkerDoes(t *testing.T) {
	migration, err := os.ReadFile("../../../migrations/20261230110000_extend_web_analytics.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")

	totals := strings.Index(up, "ALTER TABLE web_analytics_totals")
	builds := strings.Index(up, "ALTER TABLE web_analytics_builds")

	require.Positive(t, totals)
	require.Greater(t, builds, totals)
}
