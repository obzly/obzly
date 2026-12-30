package inventory

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The value queries that depend on what storage and the engine return, over
// real metric storage.
func Test_ValueQueries_OverStorage_ReadTheNewestScan_TheReads_AndHostsById(t *testing.T) {
	metrics_testsupport.SetupRepository()
	projectID, now := uuid.New(), time.Now().UTC().Truncate(time.Second)
	var samples []*metrics_core.MetricSample
	store := func(name string, value float64, ago time.Duration, labels ...string) {
		l := map[string]string{}
		for i := 0; i < len(labels); i += 2 {
			l[labels[i]] = labels[i+1]
		}
		samples = append(samples, &metrics_core.MetricSample{ID: uuid.New(), ProjectID: projectID, MetricName: name,
			Labels: l, Value: value, Timestamp: now.Add(-ago), Type: metrics_core.MetricTypeGauge})
	}
	targets := func(id, health string, value float64, ago time.Duration) {
		store("cloud_lb_targets", value, ago, "cloud_resource_id", id, "health", health, "cloud_connection_id", "conn-1")
	}
	// An older probe sends only the states it found: the unhealthy ones
	// recovered, then were gone.
	targets("web", "unhealthy", 2, 30*time.Minute)
	targets("web", "healthy", 1, 30*time.Minute)
	targets("web", "healthy", 3, 15*time.Minute)
	// A newer one sends both also at zero: its last target left.
	targets("empty", "healthy", 2, 30*time.Minute)
	targets("empty", "unhealthy", 0, 30*time.Minute)
	targets("empty", "healthy", 0, 15*time.Minute)
	targets("empty", "unhealthy", 0, 15*time.Minute)
	readAt := now.Add(-3 * time.Hour)
	store(cloudReadMetric, float64(readAt.Add(-4*time.Hour).Unix()), 200*time.Minute, "cloud_connection_id", "conn-1",
		"cloud_account_id", "123456789012", "cloud_resource_types", "aws_ec2_instance,aws_rds_instance")
	store(cloudReadMetric, float64(readAt.Unix()), 170*time.Minute, "cloud_connection_id", "conn-1",
		"cloud_account_id", "123456789012", "cloud_resource_types", "aws_ec2_instance,aws_rds_instance")
	store(cloudReadMetric, float64(now.Unix()), 3*time.Minute, "cloud_connection_id", "conn-2",
		"cloud_connection_removed", "true")
	// Arrived while the build was reading, after it listed the resources.
	store(cloudReadMetric, float64(now.Unix()), 5*time.Second, "cloud_connection_id", "conn-1",
		"cloud_account_id", "123456789012", "cloud_resource_types", "aws_ec2_instance,aws_rds_instance")
	for id, used := range map[string]float64{"i-0a": 10, "i-0b": 80} {
		for _, state := range []string{"used", "free"} {
			value := map[string]float64{"used": used, "free": 100 - used}[state]
			store("system_memory_usage", value, time.Minute, "host_name", "web", "host_id", id, "state", state)
			store("system_filesystem_usage", value, time.Minute, "host_name", "web", "host_id", id, "state", state,
				"mountpoint", "/", "type", "ext4")
		}
	}
	repository := metrics_core.GetMetricCoreRepository()
	require.NoError(t, repository.StoreSamplesBatch(map[uuid.UUID][]*metrics_core.MetricSample{projectID: samples}))
	require.NoError(t, repository.ForceFlush())

	collector := &storageCollector{slog.Default(), &valueCache{}}
	values := collector.values(projectID, now, func(expression string) ([]sample, error) {
		return instant(context.Background(), projectID, expression, now)
	})
	require.Len(t, values, len(valueQueries), "every query runs")

	counts := map[string]float64{}
	for _, s := range values["cloud_lb_targets"] {
		counts[s.labels["cloud_resource_id"]+" "+s.labels["health"]] = s.value
	}
	assert.Equal(t, map[string]float64{"web healthy": 3, "empty healthy": 0, "empty unhealthy": 0}, counts)
	assert.Equal(t, cloudReads{
		"conn-1": {{account: "123456789012", types: []string{"aws_ec2_instance", "aws_rds_instance"}, at: readAt}},
		"conn-2": {{at: now, removed: true}},
	}, cloudReadsOf(values))
	byHost := func(query string) map[string]float64 {
		out := map[string]float64{}
		for _, s := range values[query] {
			out[s.labels["host_name"]+" "+s.labels["host_id"]] = s.value
		}
		return out
	}
	assert.Equal(t, map[string]float64{"web i-0a": 10, "web i-0b": 80}, byHost("host_memory_used"))
	assert.Equal(t, map[string]float64{"web i-0a": 100, "web i-0b": 100}, byHost("host_memory_total"))
	assert.Equal(t, map[string]float64{"web i-0a": 0.1, "web i-0b": 0.8}, byHost("host_fs_ratio"))
}

func Test_FailedValueQuery_IsLogged_AndLeavesHealthUnknown_NotZero(t *testing.T) {
	var logged bytes.Buffer
	collector := &storageCollector{slog.New(slog.NewTextHandler(&logged, nil)), &valueCache{}}
	snap := clusterSnapshot()
	snap.values["deployment_available"][0].value = 3
	good := snap.values
	expressions := map[string]string{}
	for name, expression := range valueQueries {
		expressions[expression] = name
	}
	failing := map[string]bool{"deployment_available": true, "node_memory_available": true}
	snap.values = collector.values(uuid.New(), testNow, func(expression string) ([]sample, error) {
		name := expressions[expression]
		if failing[name] {
			return nil, errors.New("out of memory")
		}
		return good[name], nil
	})
	assert.Equal(t, 1, strings.Count(logged.String(), "level=WARN"), "one line per build")
	assert.Contains(t, logged.String(), "deployment_available")
	assert.Contains(t, logged.String(), "node_memory_available")

	assets, _, _ := reconcile(uuid.New(), nil, observe(snap), nil, cloudReadsOf(snap.values), testNow, 30*24*time.Hour)
	byKey := indexByKey(assets)
	deployment := byKey["wl:prd/shop/Deployment/checkout-api"]
	assert.Nil(t, deployment.Metrics.Available)
	assert.Equal(t, 3.0, *deployment.Metrics.Desired)
	assert.NotEqual(t, HealthCritical, deployment.Health, "no made-up outage")
	assert.Nil(t, byKey["node:prd/ip-10-0-1-5.ec2.internal"].Metrics.MemoryPercent, "not 100%")

	// A query that worked and found nothing still means none are available.
	good["deployment_available"], failing = nil, nil
	snap.values = good
	assert.Equal(t, 0.0, *observe(snap)["wl:prd/shop/Deployment/checkout-api"].Metrics.Available)
}
