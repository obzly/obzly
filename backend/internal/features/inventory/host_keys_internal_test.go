package inventory

import (
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_HostsOfOneName_AreAssetsOfTheirOwn_OnlyWhenBothReport(t *testing.T) {
	host := func(id string, first, last time.Time, extra ...string) metrics_core.SeriesLifetimeDTO {
		labels := map[string]string{"host_name": "web", "host_id": id, "cloud_platform": "aws_ec2", "state": "used"}
		for i := 0; i < len(extra); i += 2 {
			labels[extra[i]] = extra[i+1]
		}
		return series("system_memory_usage", first, last, labels)
	}
	old := testNow.Add(-72 * time.Hour)

	t.Run("one keeps its asset, the other gets its own values", func(t *testing.T) {
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, host("i-0b", old, testNow)))
		require.Contains(t, byKey, "host:web")
		later := testNow.Add(15 * time.Minute)
		snap := cloudSnapshot(later, host("i-0a", old.Add(-time.Hour), later), host("i-0b", old, later),
			series("container_memory_usage_total", old, later,
				map[string]string{"host_name": "web", "host_id": "i-0a", "container_name": "nginx"}),
			series("container_memory_usage_total", old, later,
				map[string]string{"host_name": "web", "host_id": "i-0b", "container_name": "nginx"}))
		on := func(id string, value float64) sample {
			return sample{labels: map[string]string{"host_name": "web", "host_id": id}, value: value}
		}
		snap.values["host_memory_used"] = []sample{on("i-0a", 10), on("i-0b", 80)}
		snap.values["host_memory_total"] = []sample{on("i-0a", 100), on("i-0b", 100)}
		snap.values["host_fs_ratio"] = []sample{on("i-0a", 0.2), on("i-0b", 0.5)}
		byKey, changes := line.build(snap)

		assert.Equal(t, "i-0b", byKey["host:web"].Attributes["host_id"], "the stored one keeps its key")
		assert.Equal(t, 80.0, *byKey["host:web"].Metrics.MemoryPercent, "not the two added up")
		assert.Equal(t, 50.0, *byKey["host:web"].Metrics.DiskPercent)
		other := byKey["host:web/i-0a"]
		require.NotNil(t, other)
		assert.Equal(t, "web", other.Name)
		assert.Equal(t, 10.0, *other.Metrics.MemoryPercent)
		assert.Equal(t, 20.0, *other.Metrics.DiskPercent)
		assert.Equal(t, "true", other.Attributes[attributeHostNameShared])
		assert.Equal(t, "host:web/i-0a", byKey["dctr:web/i-0a/nginx"].ParentKey)
		assert.Equal(t, "host:web", byKey["dctr:web/nginx"].ParentKey)
		for _, c := range changes {
			assert.NotEqual(t, "host:web", c.AssetKey, "nothing happened to it")
			assert.NotEqual(t, StateTerminated, c.To)
		}

		alert := map[string]string{"host_name": "web", "host_id": "i-0a"}
		assert.True(t, alertMatches(other, alert))
		assert.False(t, alertMatches(byKey["host:web"], alert))

		// It keeps its key once it reports alone.
		alone := later.Add(15 * time.Minute)
		byKey, _ = line.build(cloudSnapshot(alone, host("i-0a", old, alone)))
		assert.True(t, byKey["host:web/i-0a"].LastSeen.Equal(alone))
		assert.True(t, byKey["host:web"].LastSeen.Equal(later))
	})
	t.Run("a replaced machine is the same host", func(t *testing.T) {
		var line timeline
		line.build(cloudSnapshot(testNow, host("i-0old", old, testNow)))
		later := testNow.Add(20 * time.Minute)
		byKey, changes := line.build(cloudSnapshot(later, host("i-0old", old, testNow),
			host("i-0new", testNow.Add(-5*time.Minute), later)))
		assert.Len(t, byKey, 1)
		assert.Empty(t, changes)
	})
	t.Run("one machine with two ids is one host", func(t *testing.T) {
		// Two agents: one read the instance ID, the other the machine ID.
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, host("i-0a", old, testNow),
			host("4c4c4544", old, testNow, "cloud_platform", "")))
		assert.Len(t, byKey, 1)
	})
}
