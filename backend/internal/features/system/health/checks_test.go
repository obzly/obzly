package system_health

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With ingest shards a worker compacts only its own projects, so a healthy worker
// mustn't hide one whose passes fail; without them passes move between workers.
func Test_CompactionCheck_WhenOneOfTwoWorkersStalls_ReportsItOnlyWithShards(t *testing.T) {
	twoWorkers := func(sharded bool) *facts {
		f := healthyFacts()
		stalled := f.replicas[1]
		stalled.Instance = "worker-1"
		stalled.Stats.Compaction = map[string]time.Time{
			"logs-compaction": testNow.Add(-2 * time.Hour), "metrics-compaction": testNow.Add(-time.Minute),
			"spans-compaction": testNow.Add(-time.Minute),
		}
		f.replicas = append(f.replicas, stalled)
		f.replicas[1].Stats.CompactionSharded, f.replicas[2].Stats.CompactionSharded = sharded, sharded
		return f
	}

	check := checkByID(t, twoWorkers(true), "compaction")
	assert.Equal(t, StatusWarning, check.Status)
	assert.Equal(t, "No finished logs pass on worker-1 for 2 hours", check.Detail)

	assert.Equal(t, StatusOK, checkByID(t, twoWorkers(false), "compaction").Status)
}

var testNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// healthyFacts is a Site with an api and a worker replica and nothing wrong.
func healthyFacts() *facts {
	replica := func(instance, mode string) Replica {
		return Replica{
			Instance: instance, ServiceMode: mode, StartedAt: testNow.Add(-24 * time.Hour), ReportedAt: testNow,
			Stats: ReplicaStats{
				DiskUsedBytes: 20, DiskTotalBytes: 100, MemoryUsedBytes: 30, MemoryLimitBytes: 100,
				DBConnections: 2, DBConnectionsMax: 20, Recent: Counters{Queries: 100, IngestRequests: 1000},
			},
		}
	}
	worker := replica("worker-0", "worker")
	worker.Stats.Compaction = map[string]time.Time{
		"logs-compaction": testNow.Add(-time.Minute), "metrics-compaction": testNow.Add(-time.Minute),
		"spans-compaction": testNow.Add(-time.Minute),
	}
	worker.Stats.Buffer = map[string]BufferStats{"INGEST_LOGS": {Bytes: 10, MaxBytes: 100}}
	return &facts{
		now: testNow, objectStorage: true, jetStream: true, bufferMaxAge: 10 * time.Minute, replicas: []Replica{replica("api-0", "api"), worker},
	}
}

func checkByID(t *testing.T, f *facts, id string) Check {
	t.Helper()
	for _, check := range evaluate(f) {
		if check.ID == id {
			return check
		}
	}
	require.Fail(t, "no check "+id)
	return Check{}
}

func Test_Evaluate_WhenHealthy_EveryCheckIsOKWithoutAHint(t *testing.T) {
	checks := evaluate(healthyFacts())
	assert.Equal(t, StatusOK, worst(checks))
	for _, check := range checks {
		assert.Equal(t, StatusOK, check.Status, check.ID)
		assert.NotEmpty(t, check.Detail, check.ID)
		assert.Empty(t, check.Hint, check.ID)
	}
}

func Test_MemoryCheck_ReplicaRunningOutNextToOneOverItsMachine_KeepsBothHints(t *testing.T) {
	f := healthyFacts()
	f.replicas[0].Stats.MemoryUsedBytes = f.replicas[0].Stats.MemoryLimitBytes * 97 / 100
	f.replicas[1].Stats.ContainerLimitBytes = 8_000_000_000
	f.replicas[1].Stats.MachineMemoryBytes = 4_000_000_000

	check := memoryCheck(f)

	assert.Equal(t, StatusWarning, check.Status)
	assert.Contains(t, check.Hint, "Raise the memory limit")
	assert.Contains(t, check.Hint, "lower the limit")
}

func Test_Evaluate_OnAControlPlane_ChecksOnlyItsOwnProcesses(t *testing.T) {
	f := &facts{now: testNow, controlPlane: true, replicas: []Replica{{
		Instance: "cp-0", ServiceMode: "control-plane", ReportedAt: testNow,
	}}}
	checks := evaluate(f)
	assert.Len(t, checks, 4)
	assert.Equal(t, StatusOK, worst(checks))
}

func Test_Evaluate_EachProblem_IsReportedByItsCheck(t *testing.T) {
	tests := []struct {
		name, check, status, detail string
		change                      func(f *facts)
	}{
		{
			"no worker",
			"replicas",
			StatusCritical,
			"No worker is reporting",
			func(f *facts) { f.replicas = f.replicas[:1] },
		},
		{"a replica went silent", "replicas", StatusWarning, "api-0 stopped reporting", func(f *facts) {
			f.replicas[0].ReportedAt = testNow.Add(-5 * time.Minute)
		}},
		{"killed once", "replicas", StatusWarning, "worker-0 killed and restarted once", func(f *facts) {
			f.replicas[1].Crashes = Times{testNow.Add(-10 * time.Minute)}
		}},
		{"killed repeatedly", "replicas", StatusCritical, "3 times", func(f *facts) {
			f.replicas[1].Crashes = Times{
				testNow.Add(-time.Minute),
				testNow.Add(-2 * time.Minute),
				testNow.Add(-3 * time.Minute),
			}
		}},
		{"killed yesterday", "replicas", StatusOK, "2 replicas", func(f *facts) {
			f.replicas[1].Crashes = Times{testNow.Add(-5 * time.Hour)}
		}},
		{"connections used up", "database", StatusWarning, "api-0", func(f *facts) {
			f.replicas[0].Stats.DBConnections = 20
		}},
		{"Valkey away", "valkey", StatusWarning, "2 times", func(f *facts) {
			f.replicas[0].Stats.Recent.ValkeyUnreachable = 2
		}},
		{"X-Forwarded-For from an untrusted proxy", "proxies", StatusWarning, "7 requests", func(f *facts) {
			f.replicas[0].Stats.Recent.UntrustedForwarded = 7
		}},
		{"limit over the machine's memory", "memory", StatusWarning,
			"30% used at most; api-0 may use 8.0 GB but its machine has 4.0 GB", func(f *facts) {
				f.replicas[0].Stats.ContainerLimitBytes = 8_000_000_000
				f.replicas[0].Stats.MachineMemoryBytes = 4_000_000_000
			}},
		{"rows lost", "ingest", StatusCritical, "12 rows lost", func(f *facts) {
			f.replicas[1].Stats.Recent.RowsLost = 12
		}},
		{"ingest errors", "ingest", StatusWarning, "2.5% of ingest requests", func(f *facts) {
			f.replicas[0].Stats.Recent.IngestErrors = 50
		}},
		{"query errors", "queries", StatusCritical, "50% of 200 queries", func(f *facts) {
			f.replicas[0].Stats.Recent.QueryErrors = 100
		}},
		{"two failed queries of few", "queries", StatusOK, "2 failed", func(f *facts) {
			f.replicas[0].Stats.Recent = Counters{Queries: 3, QueryErrors: 2}
			f.replicas[1].Stats.Recent = Counters{}
		}},
		{"buffer filling", "ingest-buffer", StatusCritical, "INGEST_LOGS is 95% full", func(f *facts) {
			f.replicas[1].Stats.Buffer["INGEST_LOGS"] = BufferStats{Bytes: 95, MaxBytes: 100}
		}},
		{"batches waiting in a nearly empty buffer", "ingest-buffer", StatusWarning,
			"oldest batch in INGEST_SPANS has waited 45 minutes", func(f *facts) {
				f.replicas[1].Stats.Buffer["INGEST_SPANS"] = BufferStats{Bytes: 5, MaxBytes: 100, OldestSeconds: 45 * 60}
			}},
		{"batches waiting for hours", "ingest-buffer", StatusCritical, "has waited 3 hours", func(f *facts) {
			f.replicas[1].Stats.Buffer["INGEST_LOGS"] = BufferStats{Bytes: 5, MaxBytes: 100, OldestSeconds: 3 * 3600}
		}},
		{"batches waiting for their file to fill", "ingest-buffer", StatusOK, "10% full", func(f *facts) {
			f.replicas[1].Stats.Buffer["INGEST_LOGS"] = BufferStats{Bytes: 10, MaxBytes: 100, OldestSeconds: 25 * 60}
		}},
		{"broker copy behind", "ingest-buffer", StatusWarning, "1 broker copy behind", func(f *facts) {
			f.replicas[1].Stats.Buffer["INGEST_LOGS"] = BufferStats{MaxBytes: 100, LaggingReplicas: 1}
		}},
		{"uploads stuck", "uploads", StatusCritical, "40 segments waiting, the oldest for 3 hours", func(f *facts) {
			oldest := testNow.Add(-3 * time.Hour)
			f.pendingUploads, f.oldestPendingUpload = 40, &oldest
		}},
		{"uploads in progress", "uploads", StatusOK, "1 segment waiting", func(f *facts) {
			oldest := testNow.Add(-time.Minute)
			f.pendingUploads, f.oldestPendingUpload = 1, &oldest
		}},
		{"object storage refusing", "object-storage", StatusCritical, "80% of requests", func(f *facts) {
			f.replicas[1].Stats.Recent.ObjectStoreRequests, f.replicas[1].Stats.Recent.ObjectStoreErrors = 100, 80
		}},
		{"segments missing", "integrity", StatusCritical, "2 of 100 segments", func(f *facts) {
			f.auditFinished, f.auditSampled, f.auditMissing = &testNow, 100, 2
		}},
		{"disk nearly full", "disk", StatusCritical, "worker-0 uses 96% of its disk", func(f *facts) {
			f.replicas[1].Stats.DiskUsedBytes = 96
		}},
		{"memory nearly used up", "memory", StatusWarning, "api-0 uses 97% of its memory", func(f *facts) {
			f.replicas[0].Stats.MemoryUsedBytes = 97
		}},
		{"compaction stalled", "compaction", StatusWarning, "No finished metrics pass for 2 hours", func(f *facts) {
			f.replicas[1].Stats.Compaction["metrics-compaction"] = testNow.Add(-2 * time.Hour)
		}},
		{"compaction never finished since the start", "compaction", StatusCritical, "spans", func(f *facts) {
			f.replicas[1].Stats.Compaction["spans-compaction"] = time.Time{}
		}},
		{"label index full", "label-index", StatusWarning, "1 project at the limit", func(f *facts) {
			f.labelIndexShare, f.labelIndexFull = 1, 1
		}},
		{"notifications failing", "notifications", StatusWarning, "3 notifications", func(f *facts) {
			f.failedNotifications = 3
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := healthyFacts()
			test.change(f)
			check := checkByID(t, f, test.check)
			assert.Equal(t, test.status, check.Status, check.Detail)
			assert.Contains(t, check.Detail, test.detail)
			assert.Equal(t, test.status != StatusOK, check.Hint != "")
		})
	}
}

// A worker that just took over hasn't finished a pass; that isn't a stall.
func Test_CompactionCheck_WhenTheWorkerJustStarted_IsOK(t *testing.T) {
	f := healthyFacts()
	f.replicas[1].StartedAt = testNow.Add(-5 * time.Minute)
	f.replicas[1].Stats.Compaction = nil
	assert.Equal(t, StatusOK, checkByID(t, f, "compaction").Status)
}

// What a Spot instance taken away or a short blip looks like shows but doesn't alert; what
// lasts, repeats or loses data does.
func Test_Evaluate_OnlyLastingProblems_Alert(t *testing.T) {
	minutes := func(count int) []int64 {
		var list []int64
		for i := range count {
			list = append(list, testNow.Unix()/60-int64(i))
		}
		return list
	}
	gone := func(f *facts, ago time.Duration) {
		f.replicas = append(f.replicas, Replica{
			Instance: "api-gone", ServiceMode: "api",
			StartedAt: testNow.Add(-12 * time.Hour), ReportedAt: testNow.Add(-ago),
		})
	}
	started := func(f *facts, instance, mode string, ago time.Duration) {
		f.replicas = append(f.replicas, Replica{
			Instance: instance, ServiceMode: mode, StartedAt: testNow.Add(-ago), ReportedAt: testNow,
		})
	}
	tests := []struct {
		name, check, status string
		quiet               bool
		change              func(f *facts)
	}{
		{"lost and replaced", "replicas", StatusWarning, true, func(f *facts) {
			gone(f, 12*time.Minute)
			started(f, "api-new", "api", 10*time.Minute)
		}},
		{"replacement started during the shutdown", "replicas", StatusWarning, true, func(f *facts) {
			gone(f, 12*time.Minute)
			started(f, "api-new", "api", 14*time.Minute)
		}},
		{"lost a moment ago", "replicas", StatusWarning, true, func(f *facts) { gone(f, 4*time.Minute) }},
		{"lost and not replaced", "replicas", StatusWarning, false, func(f *facts) { gone(f, 12*time.Minute) }},
		{"only another role started", "replicas", StatusWarning, false, func(f *facts) {
			gone(f, 12*time.Minute)
			started(f, "worker-new", "worker", 10*time.Minute)
		}},
		{"two lost, one replaced", "replicas", StatusWarning, false, func(f *facts) {
			gone(f, 12*time.Minute)
			gone(f, 11*time.Minute)
			started(f, "api-new", "api", 10*time.Minute)
		}},
		{"restarted once", "replicas", StatusWarning, true, func(f *facts) {
			f.replicas[1].Crashes = Times{testNow.Add(-10 * time.Minute)}
		}},
		{"one replica restarted twice", "replicas", StatusWarning, false, func(f *facts) {
			f.replicas[1].Crashes = Times{testNow.Add(-10 * time.Minute), testNow.Add(-5 * time.Minute)}
		}},
		{"three restarts over the replicas", "replicas", StatusCritical, false, func(f *facts) {
			started(f, "worker-1", "worker", time.Hour)
			for i := range f.replicas {
				f.replicas[i].Crashes = Times{testNow.Add(-10 * time.Minute)}
			}
		}},
		{"limit over the machine's memory", "memory", StatusWarning, true, func(f *facts) {
			f.replicas[0].Stats.MachineMemoryBytes = 4_000_000_000
		}},
		{"memory nearly used up on such a machine", "memory", StatusWarning, false, func(f *facts) {
			f.replicas[0].Stats.MachineMemoryBytes = 4_000_000_000
			f.replicas[0].Stats.MemoryUsedBytes = 97
		}},
		{"no worker", "replicas", StatusCritical, false, func(f *facts) { f.replicas = f.replicas[:1] }},
		{"a Valkey blip", "valkey", StatusWarning, true, func(f *facts) {
			// Both replicas saw the same two minutes.
			for i := range f.replicas {
				f.replicas[i].Stats.Recent.ValkeyUnreachable = 5
				f.replicas[i].Stats.FailedMinutes = map[string][]int64{failureValkey: minutes(2)}
			}
		}},
		{"Valkey down", "valkey", StatusWarning, false, func(f *facts) {
			f.replicas[0].Stats.Recent.ValkeyUnreachable = 50
			f.replicas[0].Stats.FailedMinutes = map[string][]int64{failureValkey: minutes(3)}
		}},
		{"a burst of failed queries", "queries", StatusCritical, true, func(f *facts) {
			f.replicas[0].Stats.Recent.QueryErrors = 100
			f.replicas[0].Stats.FailedMinutes = map[string][]int64{failureQueries: minutes(1)}
		}},
		{"queries keep failing", "queries", StatusCritical, false, func(f *facts) {
			f.replicas[0].Stats.Recent.QueryErrors = 100
			f.replicas[0].Stats.FailedMinutes = map[string][]int64{failureQueries: minutes(4)}
		}},
		{"a burst of refused ingest", "ingest", StatusWarning, true, func(f *facts) {
			f.replicas[0].Stats.Recent.IngestErrors = 50
		}},
		{"rows lost in a burst", "ingest", StatusCritical, false, func(f *facts) {
			f.replicas[0].Stats.Recent.IngestErrors, f.replicas[1].Stats.Recent.RowsLost = 50, 1
		}},
		{"a burst of storage errors", "object-storage", StatusCritical, true, func(f *facts) {
			f.replicas[1].Stats.Recent.ObjectStoreRequests, f.replicas[1].Stats.Recent.ObjectStoreErrors = 100, 80
		}},
		{"uploads stuck", "uploads", StatusCritical, false, func(f *facts) {
			oldest := testNow.Add(-64 * time.Minute)
			f.pendingUploads, f.oldestPendingUpload = 1, &oldest
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := healthyFacts()
			test.change(f)
			check := checkByID(t, f, test.check)
			assert.Equal(t, test.status, check.Status, check.Detail)
			assert.Equal(t, test.quiet, check.Quiet, check.Detail)
		})
	}
}
