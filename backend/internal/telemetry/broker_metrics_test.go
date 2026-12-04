package telemetry_test

import (
	"testing"

	"obzly/internal/telemetry"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

// Every pod used to export obzly_broker_memory_limit_bytes as 0, which a
// min() or avg() over it picked up; only a broker exports it now.
func Test_BrokerMetrics_OnlyExportedOnceABrokerSetsThem(t *testing.T) {
	require.Nil(t, gathered(t, "obzly_broker_memory_limit_bytes"), "a pod that isn't a broker")
	require.Nil(t, gathered(t, "obzly_broker_raft_log_bytes"), "no stream measured yet")

	telemetry.SetBrokerMemoryLimit(4 << 30)
	telemetry.SetBrokerMemoryLimit(4 << 30) // registering twice must not panic

	family := gathered(t, "obzly_broker_memory_limit_bytes")
	require.NotNil(t, family)
	require.Len(t, family.GetMetric(), 1)
	require.InDelta(t, float64(4<<30), family.GetMetric()[0].GetGauge().GetValue(), 0)
}

func gathered(t *testing.T, name string) *dto.MetricFamily {
	t.Helper()
	families, err := telemetry.Registry.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == name {
			return family
		}
	}
	return nil
}
