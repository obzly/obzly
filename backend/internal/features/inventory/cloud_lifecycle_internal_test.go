package inventory

import (
	"strings"
	"testing"
	"time"

	metrics_core "obzly/internal/features/metrics/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// timeline runs builds one after another, each on what the last one kept.
type timeline struct {
	project uuid.UUID
	stored  []Asset
}

func Test_LBTargets_CountOnlyTheNewestScan_AndNotTwiceForTwoConnections(t *testing.T) {
	snap := cloudSnapshot(testNow, cloudSeries("aws_load_balancer", "arn:lb/web", testNow, nil))
	target := func(health string, value float64) sample {
		return sample{labels: map[string]string{"cloud_resource_id": "arn:lb/web", "health": health}, value: value}
	}
	key := "cloud:aws_load_balancer/arn:lb/web"
	for name, c := range map[string]struct {
		targets []sample
		health  string
		reason  string
	}{
		"all serve":        {[]sample{target("healthy", 3), target("unhealthy", 0)}, HealthHealthy, ""},
		"some fail":        {[]sample{target("healthy", 1), target("unhealthy", 2)}, HealthWarning, "2 of 3 targets unhealthy"},
		"none serve":       {[]sample{target("unhealthy", 2)}, HealthCritical, "No healthy targets (2 registered)"},
		"failing draining": {[]sample{target("unhealthy.draining", 1)}, HealthCritical, "No healthy targets (1 registered)"},
		// A deployment's targets on their way in and out, and Lambda targets
		// without health checks, aren't failures.
		"deployment": {[]sample{target("healthy", 2), target("draining", 2), target("initial", 1)}, HealthHealthy, ""},
		"starting":   {[]sample{target("initial", 2), target("healthy", 0)}, HealthHealthy, ""},
		"unused":     {[]sample{target("unused", 2)}, HealthHealthy, ""},
		"lambda":     {[]sample{target("unavailable", 1)}, HealthHealthy, ""},
		"lambda and a failing one": {[]sample{target("unavailable", 1), target("unhealthy", 1)}, HealthWarning,
			"1 of 2 targets unhealthy"},
		"two connections": {[]sample{target("healthy", 2), target("healthy", 2), target("unhealthy", 1)},
			HealthWarning, "1 of 3 targets unhealthy"},
	} {
		t.Run(name, func(t *testing.T) {
			snap.values["cloud_lb_targets"] = c.targets
			var line timeline
			byKey, _ := line.build(snap)
			assert.Equal(t, c.health, byKey[key].Health)
			if c.reason == "" {
				assert.Empty(t, byKey[key].Reasons)
			} else {
				assert.Contains(t, texts(byKey[key]), c.reason)
			}
		})
	}
}

func Test_CloudStates_RoutineWorkIsHealthy_FailuresAreCritical(t *testing.T) {
	for state, want := range map[string]string{
		"available": HealthHealthy, "backing-up": HealthHealthy, "modifying": HealthHealthy, "updating": HealthHealthy,
		"creating": HealthHealthy, "pending": HealthHealthy, "deleting": HealthHealthy, "maintenance": HealthHealthy,
		"configuring-enhanced-monitoring": HealthHealthy, "storage-optimization": HealthHealthy,
		"storage-full": HealthCritical, "failed": HealthCritical, "incompatible-network": HealthCritical,
		"inaccessible-encryption-credentials": HealthCritical, "restore-error": HealthCritical,
		"something-new": HealthWarning, "stopped": HealthInactive,
	} {
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, cloudSeries("aws_rds_instance", "arn:db", testNow,
			map[string]string{"cloud_resource_state": state})))
		db := byKey["cloud:aws_rds_instance/arn:db"]
		assert.Equal(t, want, db.Health, state)
		if state == "backing-up" {
			assert.Equal(t, []string{`AWS reports "backing-up"`}, texts(db), "still says so")
		}
	}

	// Azure's failed is the last change to the resource.
	var line timeline
	byKey, _ := line.build(cloudSnapshot(testNow, cloudSeries("azure_postgresql_server", "/pg", testNow,
		map[string]string{"cloud_resource_state": "failed", "cloud_provider": "azure"})))
	assert.Equal(t, HealthWarning, byKey["cloud:azure_postgresql_server//pg"].Health)
}

func Test_SilentAgent_OnAMachineTheCloudStillLists_StaysOneRedAsset(t *testing.T) {
	agent := map[string]string{"host_name": "build-01", "host_id": "i-0build", "cloud_platform": "aws_ec2",
		"state": "used", "os_description": "Ubuntu 24.04"}
	agentSeen := testNow
	var line timeline
	at := func(now time.Time, state string) (map[string]*Asset, []Change) {
		snap := cloudSnapshot(now, cloudSeries("aws_ec2_instance", "i-0build", now.Add(-5*time.Minute),
			map[string]string{"host_id": "i-0build", "cloud_resource_state": state}))
		// The collector reads the series of the last hour.
		if now.Sub(agentSeen) < time.Hour {
			snap.series = append(snap.series, series("system_memory_usage", testNow.Add(-48*time.Hour), agentSeen, agent))
		}
		return line.build(snap)
	}

	byKey, _ := at(testNow.Add(time.Minute), "running")
	require.Equal(t, HealthHealthy, byKey["host:build-01"].Health)

	for _, after := range []time.Duration{30 * time.Minute, 2 * time.Hour, 23 * time.Hour} {
		byKey, _ = at(testNow.Add(after), "running")
		require.Len(t, byKey, 1, "no second, green asset for the same machine after %s", after)
		host := byKey["host:build-01"]
		require.NotNil(t, host)
		assert.Equal(t, StateNotReporting, host.State, "after %s", after)
		assert.Equal(t, HealthCritical, host.Health, "after %s", after)
		assert.Contains(t, texts(host)[0], "AWS still lists it")
		assert.Equal(t, "Ubuntu 24.04", host.Attributes["os_description"], "keeps what the agent knew")
		assert.True(t, host.LastSeen.Equal(agentSeen), "last seen stays the agent's")
	}

	byKey, _ = at(testNow.Add(26*time.Hour), "running")
	host := byKey["host:build-01"]
	require.NotNil(t, host)
	assert.Equal(t, StateNotReporting, host.State, "a machine that runs isn't terminated")
	assert.Equal(t, HealthUnknown, host.Health)

	byKey, _ = at(testNow.Add(27*time.Hour), "stopped")
	assert.Equal(t, HealthInactive, byKey["host:build-01"].Health, "it was stopped")

	byKey, changes := at(testNow.Add(28*time.Hour), "terminated")
	assert.Empty(t, byKey)
	require.Len(t, changes, 1)
	assert.Equal(t, StateTerminated, changes[0].To)
}

func Test_SilentAgent_WhoseCloudScansStopToo_IsTerminatedAfterADay(t *testing.T) {
	agent := map[string]string{"host_name": "build-01", "host_id": "i-0build", "state": "used"}
	var line timeline
	snap := cloudSnapshot(testNow, cloudSeries("aws_ec2_instance", "i-0build", testNow,
		map[string]string{"host_id": "i-0build"}))
	snap.series = append(snap.series, series("system_memory_usage", testNow.Add(-48*time.Hour), testNow, agent))
	line.build(snap)

	byKey, _ := line.build(cloudSnapshot(testNow.Add(25 * time.Hour)))
	assert.Equal(t, StateTerminated, byKey["host:build-01"].State)
}

func Test_AgentStartingOnAListedMachine_ContinuesItsAsset(t *testing.T) {
	var line timeline
	vm := cloudSeries("aws_ec2_instance", "i-0build", testNow, map[string]string{"host_id": "i-0build"})
	byKey, _ := line.build(cloudSnapshot(testNow, vm,
		cloudSeries("aws_s3_bucket", "arn:logs", testNow, nil)))
	require.NotNil(t, byKey["host:cloud/i-0build"])

	later := testNow.Add(10 * time.Minute)
	vm.LastSeen = later
	snap := cloudSnapshot(later, vm, cloudSeries("aws_s3_bucket", "arn:logs", later, nil),
		series("system_memory_usage", later.Add(-time.Minute), later,
			map[string]string{"host_name": "build-01", "host_id": "i-0build", "state": "used"}))
	byKey, changes := line.build(snap)

	assert.Nil(t, byKey["host:cloud/i-0build"], "one asset for the machine")
	require.NotNil(t, byKey["host:build-01"])
	assert.True(t, byKey["host:build-01"].FirstSeen.Equal(vm.FirstSeen), "it was first seen when the cloud listed it")
	assert.Empty(t, changes, "neither terminated nor new")
}

func Test_RenamedMachine_TheCloudJoinsTheNameItReportsNow(t *testing.T) {
	name := func(name string, seen time.Time) metrics_core.SeriesLifetimeDTO {
		return series("system_memory_usage", testNow.Add(-48*time.Hour), seen,
			map[string]string{"host_name": name, "host_id": "i-0build", "state": "used"})
	}
	for range 20 { // Map order must not decide.
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, name("build-old", testNow.Add(-20*time.Minute)),
			name("build-new", testNow), cloudSeries("aws_ec2_instance", "i-0build", testNow,
				map[string]string{"host_id": "i-0build"})))
		require.Contains(t, []string(byKey["host:build-new"].Sources), "cloud")
		require.NotContains(t, []string(byKey["host:build-old"].Sources), "cloud")
	}
}

func Test_LoadBalancer_WithUnknownHealth_IsUnknownOnAWSOnly(t *testing.T) {
	for typ, want := range map[string]string{"aws_load_balancer": HealthUnknown, "azure_load_balancer": HealthHealthy} {
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, cloudSeries(typ, "lb", testNow, map[string]string{
			"cloud_provider": strings.SplitN(typ, "_", 2)[0], "cloud_health": "unknown", "cloud_resource_state": "active"})))
		assert.Equal(t, want, byKey["cloud:"+typ+"/lb"].Health, typ)
	}
}

func Test_DeletedCloudResources_LeaveWithAnEvent_WithoutTurningRed(t *testing.T) {
	db := func(id string, seen time.Time, extra map[string]string) metrics_core.SeriesLifetimeDTO {
		return cloudSeries("aws_rds_instance", id, seen, extra)
	}
	read := func(at time.Time, labels ...string) sample {
		l := map[string]string{"cloud_connection_id": "conn-1"}
		for i := 0; i < len(labels); i += 2 {
			l[labels[i]] = labels[i+1]
		}
		return sample{labels: l, value: float64(at.Unix())}
	}
	key := "cloud:aws_rds_instance/arn:only"
	build := func(after time.Duration, reads []sample, more ...metrics_core.SeriesLifetimeDTO) (*Asset, []Change) {
		var line timeline
		snap := cloudSnapshot(testNow, db("arn:only", testNow, nil))
		snap.values[cloudReadsQuery] = []sample{read(testNow.Add(-time.Minute))}
		line.build(snap)
		now := testNow.Add(after)
		snap = cloudSnapshot(now, more...)
		if reads == nil {
			delete(snap.values, cloudReadsQuery)
		} else {
			snap.values[cloudReadsQuery] = reads
		}
		byKey, changes := line.build(snap)
		return byKey[key], changes
	}

	t.Run("the probe found it deleted", func(t *testing.T) {
		gone, changes := build(15*time.Minute, []sample{read(testNow)}, db("arn:only", testNow.Add(15*time.Minute),
			map[string]string{"cloud_resource_state": "terminated"}))
		assert.Nil(t, gone, "at once")
		require.Len(t, changes, 1)
		assert.Equal(t, "Terminated in AWS", changes[0].Detail)
	})
	t.Run("the last of its account and region", func(t *testing.T) {
		stays, _ := build(45*time.Minute, []sample{read(testNow.Add(30 * time.Minute))})
		require.NotNil(t, stays, "not yet missing")
		assert.Equal(t, HealthHealthy, stays.Health)
		gone, changes := build(50*time.Minute, []sample{read(testNow.Add(30 * time.Minute))})
		assert.Nil(t, gone, "gone when it would have turned red")
		require.Len(t, changes, 1)
		assert.Equal(t, ChangeState, changes[0].Type)
		assert.Equal(t, StateActive, changes[0].From)
		assert.Equal(t, StateTerminated, changes[0].To)
		assert.Equal(t, "AWS no longer lists it", changes[0].Detail)
	})
	t.Run("only what covers it counts", func(t *testing.T) {
		at := testNow.Add(30 * time.Minute)
		for name, reads := range map[string][]sample{
			"scans stopped":    {read(testNow.Add(-time.Minute))},
			"another region":   {read(at, "cloud_account_id", "123456789012", "cloud_region", "eu-west-1")},
			"another type":     {read(at, "cloud_resource_types", "aws_ec2_instance,aws_load_balancer")},
			"the query failed": nil,
		} {
			stays, _ := build(55*time.Minute, reads)
			require.NotNil(t, stays, name)
			assert.Equal(t, StateNotReporting, stays.State, name)
		}
		gone, _ := build(55*time.Minute, []sample{read(at, "cloud_account_id", "123456789012",
			"cloud_region", "us-east-1", "cloud_resource_types", "aws_ec2_instance,aws_rds_instance")})
		assert.Nil(t, gone)
	})
	t.Run("the connection was deleted", func(t *testing.T) {
		removed := []sample{read(testNow.Add(time.Minute), "cloud_connection_removed", "true")}
		stays, _ := build(20*time.Minute, removed)
		require.NotNil(t, stays, "another probe group may list it again")
		assert.Equal(t, HealthHealthy, stays.Health)
		gone, changes := build(32*time.Minute, removed)
		assert.Nil(t, gone)
		require.Len(t, changes, 1)
		assert.Equal(t, "Its cloud connection no longer lists resources here", changes[0].Detail, "AWS still does")
	})
	t.Run("an older probe", func(t *testing.T) {
		stays, _ := build(70*time.Minute, []sample{})
		require.NotNil(t, stays, "nothing else in its account and region")
		sibling := db("arn:other", testNow.Add(65*time.Minute), nil)
		gone, _ := build(70*time.Minute, []sample{}, sibling)
		assert.Nil(t, gone, "as before v1.3.11")
	})
}

func Test_ReportingScopes_GoByTheScans_NotByAgentsOnListedMachines(t *testing.T) {
	scanned := testNow.Add(-70 * time.Minute)
	host := &Asset{Kind: KindHost, Key: "host:build-01", Sources: Strings{"metrics", "cloud"}, LastSeen: testNow,
		cloudSeen: scanned, Attributes: Attributes{"cloud_account_id": "123456789012", "cloud_region": "us-east-1"}}
	reporting := reportingScopes(map[string]*Asset{host.Key: host})
	assert.True(t, reporting[cloudScope(host)].Equal(scanned),
		"else stopped scans would delete what only the cloud lists")
}

func Test_ReplacedNode_LeavesWithAnEvent(t *testing.T) {
	var line timeline
	node := func(name string, seen time.Time) metrics_core.SeriesLifetimeDTO {
		return series("k8s_node_memory_working_set", testNow.Add(-48*time.Hour), seen,
			map[string]string{"k8s_cluster_name": "prd", "k8s_node_name": name, "host_name": name})
	}
	line.build(cloudSnapshot(testNow, node("node-a", testNow), node("node-b", testNow)))
	later := testNow.Add(65 * time.Minute)
	byKey, changes := line.build(cloudSnapshot(later, node("node-b", later)))

	assert.Nil(t, byKey["node:prd/node-a"])
	require.Len(t, changes, 1)
	assert.Equal(t, "node:prd/node-a", changes[0].AssetKey)
	assert.Equal(t, StateTerminated, changes[0].To)
	assert.NotEmpty(t, changes[0].Detail)
}

func Test_ManagedClustersOfOneName_AreAssetsOfTheirOwn(t *testing.T) {
	eks := func(account, region string, first, seen time.Time) metrics_core.SeriesLifetimeDTO {
		s := cloudSeries("aws_eks_cluster", "arn:aws:eks:"+region+":"+account+":cluster/prd", seen, map[string]string{
			"cloud_account_id": account, "cloud_region": region, "cloud_resource_name": "prd", "k8s_cluster_name": "prd",
		})
		s.FirstSeen = first
		return s
	}
	const ours, theirs = "123456789012", "210987654321"
	old, recent := testNow.Add(-90*time.Hour), testNow.Add(-80*time.Hour)
	theirKey := "cluster:cloud/" + theirs + "/us-east-1/prd"

	t.Run("without agents the oldest keeps the name", func(t *testing.T) {
		var line timeline
		byKey, _ := line.build(cloudSnapshot(testNow, eks(ours, "us-east-1", old, testNow)))
		require.Contains(t, byKey, "cluster:prd")
		later := testNow.Add(15 * time.Minute)
		byKey, changes := line.build(cloudSnapshot(later, eks(theirs, "us-east-1", old.Add(-time.Hour), later),
			eks(ours, "us-east-1", old, later)))
		require.Len(t, byKey, 2)
		assert.Equal(t, ours, byKey["cluster:prd"].Attributes["cloud_account_id"], "the stored one keeps its key")
		assert.Equal(t, "prd", byKey[theirKey].Name)
		require.Len(t, changes, 1, "only the hidden one is new")
		assert.Equal(t, theirKey, changes[0].AssetKey)

		// The first one gone, the other keeps its own key.
		again := later.Add(15 * time.Minute)
		byKey, _ = line.build(cloudSnapshot(again, eks(theirs, "us-east-1", recent, again)))
		assert.True(t, byKey[theirKey].LastSeen.Equal(again))
		assert.True(t, byKey["cluster:prd"].LastSeen.Equal(later))
	})
	t.Run("the agent's joins the one of its place", func(t *testing.T) {
		var line timeline
		snap := cloudSnapshot(testNow, eks(theirs, "eu-west-1", old, testNow), eks(ours, "us-east-1", recent, testNow),
			series("k8s_node_memory_working_set", recent, testNow, map[string]string{"k8s_cluster_name": "prd",
				"k8s_node_name": "node-a", "cloud_platform": "aws_eks", "cloud_region": "us-east-1"}))
		byKey, _ := line.build(snap)
		assert.Equal(t, ours, byKey["cluster:prd"].Attributes["cloud_account_id"])
		assert.Contains(t, []string(byKey["cluster:prd"].Sources), "metrics")
		assert.Equal(t, []string{"cloud"}, []string(byKey["cluster:cloud/"+theirs+"/eu-west-1/prd"].Sources))
		alert := map[string]string{"k8s_cluster_name": "prd"}
		assert.True(t, alertMatches(byKey["cluster:prd"], alert))
		assert.False(t, alertMatches(byKey["cluster:cloud/"+theirs+"/eu-west-1/prd"], alert), "no agent reports from it")
	})
	t.Run("a cluster listed without its details is the same one", func(t *testing.T) {
		var line timeline
		line.build(cloudSnapshot(testNow, eks(ours, "us-east-1", old, testNow)))
		undescribed := eks(ours, "us-east-1", old, testNow.Add(15*time.Minute))
		undescribed.Labels["cloud_resource_id"] = "prd"
		byKey, changes := line.build(cloudSnapshot(testNow.Add(15*time.Minute), eks(ours, "us-east-1", old, testNow),
			undescribed))
		assert.Len(t, byKey, 1)
		assert.Empty(t, changes)
	})
}

// Rows as v1.3.10 left them: the upgrade keeps every key and history, and
// says nothing in the change feed.
func Test_Upgrade_KeepsKeysAndHistory_WithoutChanges(t *testing.T) {
	snap := clusterSnapshot()
	for i, s := range snap.series {
		if s.Labels["host_name"] == "build-01" {
			snap.series[i].Labels = with(s.Labels, "host_id", "i-0build01")
		}
	}
	eks := cloudSeries("aws_eks_cluster", "arn:prd", testNow.Add(-time.Minute),
		map[string]string{"k8s_cluster_name": "prd", "cloud_resource_name": "prd"})
	snap.series = append(snap.series, eks,
		cloudSeries("aws_ec2_instance", "i-0build01", testNow.Add(-time.Minute), map[string]string{"host_id": "i-0build01"}),
		cloudSeries("aws_ec2_instance", "i-0spare", testNow.Add(-time.Minute), map[string]string{"host_id": "i-0spare"}),
		cloudSeries("aws_rds_instance", "arn:db", testNow.Add(-time.Minute), nil),
		cloudSeries("aws_load_balancer", "arn:lb", testNow.Add(-time.Minute), nil))
	snap.values[cloudReadsQuery] = []sample{}
	var line timeline
	first, _ := line.build(snap)
	keys := map[string]bool{}
	since := testNow.Add(-20 * 24 * time.Hour)
	for i := range line.stored {
		a := &line.stored[i]
		keys[a.Key] = true
		a.FirstSeen = since
		if a.State == StateNew {
			a.State = StateActive
		}
		for _, added := range []string{"cloud_connection_id", "targets_unhealthy", attributeHostNameShared} {
			delete(a.Attributes, added)
		}
	}
	require.Contains(t, keys, "cluster:prd")
	require.Contains(t, keys, "host:build-01")
	require.Contains(t, keys, "host:cloud/i-0spare")

	second, changes := line.build(snap)
	assert.Empty(t, changes)
	assert.Len(t, second, len(first))
	for key, a := range second {
		assert.True(t, keys[key], key)
		assert.True(t, a.FirstSeen.Equal(since), key)
	}
}

func (l *timeline) build(snap *snapshot) (map[string]*Asset, []Change) {
	snap.stored = l.stored
	assets, changes, _ := reconcile(l.project, l.stored, observe(snap), nil, cloudReadsOf(snap.values), snap.now,
		30*24*time.Hour)
	l.stored = nil
	for _, a := range assets {
		copied := *a
		copied.cloudSeen = time.Time{}
		if copied.ID == uuid.Nil {
			copied.ID = uuid.New()
		}
		l.stored = append(l.stored, copied)
	}
	return indexByKey(assets), changes
}

func cloudSnapshot(now time.Time, all ...metrics_core.SeriesLifetimeDTO) *snapshot {
	return &snapshot{now: now, series: all, values: map[string][]sample{cloudReadsQuery: {}}}
}

func cloudSeries(typ, id string, lastSeen time.Time, extra map[string]string) metrics_core.SeriesLifetimeDTO {
	labels := map[string]string{
		"cloud_provider": "aws", "cloud_account_id": "123456789012", "cloud_region": "us-east-1",
		"cloud_resource_type": typ, "cloud_resource_id": id, "cloud_resource_name": id,
		"cloud_resource_state": "available", "cloud_connection_id": "conn-1", "cloud_refresh_seconds": "900",
	}
	for key, value := range extra {
		labels[key] = value
	}
	return series(cloudResourceMetric, testNow.Add(-72*time.Hour), lastSeen, labels)
}
