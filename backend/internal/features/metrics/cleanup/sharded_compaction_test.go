package metrics_cleanup

import (
	"context"
	"testing"
	"time"

	"obzly/internal/broker"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// The compaction health check reads these metrics; without them every Site on
// JetStream was reported as stalled.
func Test_RunCompaction_WithIngestShards_RecordsThePass(t *testing.T) {
	// Never started, so it owns no shard and the pass compacts no project.
	runner, err := broker.NewShardRunner(nil, nil, broker.SignalMetrics, time.Minute, nil, logger.GetLogger())
	require.NoError(t, err)
	broker.RegisterRunner(runner)
	finished := telemetry.LeaderTaskRuns.WithLabelValues("metrics-compaction", telemetry.ResultOK)
	before := testutil.ToFloat64(finished)

	GetMetricCleanupBackgroundService().runCompaction(context.Background())

	require.Equal(t, before+1, testutil.ToFloat64(finished))
	require.Greater(t, testutil.ToFloat64(telemetry.LeaderTaskLastSuccess.WithLabelValues("metrics-compaction")), 0.0)
}
