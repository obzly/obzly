package system_health

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"obzly/internal/broker"
	"obzly/internal/config"
	"obzly/internal/storage"
	"obzly/internal/storage/segments"
	"obzly/internal/telemetry"
	"obzly/internal/util/recovery"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/process"
	"gorm.io/gorm/clause"
)

const (
	reportEvery = 30 * time.Second
	// counterWindow: what ReplicaStats.Recent covers.
	counterWindow = 10 * time.Minute
	// replicaMissingAfter: a replica this long without a report is counted as gone.
	replicaMissingAfter = 3 * time.Minute
	// replicaForgottenAfter: a gone replica is dropped (its replacement has another name).
	replicaForgottenAfter = 20 * time.Minute
	crashesKept           = 24 * time.Hour
	maxCrashes            = 50
)

var (
	queryRoutes = regexp.MustCompile(
		`^/api/v1/(logs/query|traces/query|metrics/query|metrics/:projectId/api/v1/query|service-map|dashboards)`)
	ingestRoutes = regexp.MustCompile(
		`^(/api/v1/logs/receiving/:projectId|/v1/(logs|traces|metrics)|/api/v1/write)$`)
	// grpcServerErrors are the codes an OTLP exporter sees when the receiver is at fault.
	grpcServerErrors = map[string]bool{"Internal": true, "Unavailable": true, "Unknown": true, "DataLoss": true}
)

type reading struct {
	at       time.Time
	counters Counters
}

// Reporter writes this process's row in system_replicas.
type Reporter struct {
	log      *slog.Logger
	replica  Replica
	readings []reading
	failed   map[string][]int64
	process  *process.Process

	mu      sync.Mutex
	stopped bool
}

var reporter *Reporter

// StartReporter reports this replica every reportEvery until ctx ends or StopReporter.
func StartReporter(ctx context.Context, log *slog.Logger) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		log.Warn("Site health: this replica isn't reported, its hostname is unknown", "error", err)
		return
	}
	env := config.GetEnv()
	reporter = newReporter(host, string(env.ServiceMode), env.AppVersion, log)
	if err := reporter.start(time.Now().UTC()); err != nil {
		log.Warn("Site health: failed to register this replica", "error", err)
	}
	go func() {
		ticker := time.NewTicker(reportEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			err := recovery.Error(log, "site-health-report", func() error { return reporter.report(time.Now().UTC()) })
			if err != nil {
				log.Warn("Site health: failed to report this replica", "error", err)
			}
		}
	}()
}

// StopReporter removes this replica's row: the last step of a clean shutdown, so a replica
// killed before finishing one counts as a crash.
func StopReporter() {
	if reporter == nil {
		return
	}
	if err := reporter.stop(); err != nil {
		reporter.log.Warn("Site health: failed to remove this replica's report", "error", err)
	}
}

// EveryReplicaReadsCompressed: no replica that is still running is of a version that can't
// read compressed ingest batches (broker.CompressionGate).
func EveryReplicaReadsCompressed(ctx context.Context) (bool, error) {
	var unable int64
	err := storage.GetDb().WithContext(ctx).Model(&Replica{}).
		Where("reported_at > ? AND NOT COALESCE((stats->>'readsCompressed')::boolean, FALSE)",
			time.Now().UTC().Add(-replicaMissingAfter)).
		Count(&unable).Error
	return err == nil && unable == 0, err
}

func newReporter(instance, mode, version string, log *slog.Logger) *Reporter {
	self, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		self = nil
	}
	return &Reporter{
		log: log, process: self, replica: Replica{Instance: instance, ServiceMode: mode, Version: version},
	}
}

// start registers the replica. A row already there was never removed, so the last run was
// killed (out of memory, a crash, a lost node) at about its last report.
func (r *Reporter) start(now time.Time) error {
	var previous []Replica
	err := storage.GetDb().Where("instance = ? AND service_mode = ?", r.replica.Instance, r.replica.ServiceMode).
		Find(&previous).Error
	r.replica.StartedAt = now
	if err == nil && len(previous) > 0 {
		for _, crash := range append(previous[0].Crashes, previous[0].ReportedAt) {
			if now.Sub(crash) < crashesKept {
				r.replica.Crashes = append(r.replica.Crashes, crash)
			}
		}
		if extra := len(r.replica.Crashes) - maxCrashes; extra > 0 {
			r.replica.Crashes = r.replica.Crashes[extra:]
		}
	}
	if err != nil {
		return err
	}
	return r.report(now)
}

func (r *Reporter) report(now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return nil
	}
	r.replica.ReportedAt = now
	r.replica.Stats = r.measure(now)
	return storage.GetDb().Clauses(clause.OnConflict{UpdateAll: true}).Create(&r.replica).Error
}

func (r *Reporter) stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	return storage.GetDb().Delete(&Replica{},
		"instance = ? AND service_mode = ?", r.replica.Instance, r.replica.ServiceMode).Error
}

func (r *Reporter) measure(now time.Time) ReplicaStats {
	var stats ReplicaStats
	if usage, err := diskUsage(config.GetEnv().LogsDataDir); err == nil {
		stats.DiskUsedBytes, stats.DiskTotalBytes = usage.Used, usage.Used+usage.Free
	}
	if r.process != nil {
		if memory, err := r.process.MemoryInfo(); err == nil {
			stats.MemoryUsedBytes = memory.RSS
		}
	}
	stats.MemoryLimitBytes = uint64(max(segments.ContainerMemoryLimit(), 0))
	if limit, machine, over := segments.LimitOverMachine(); over {
		stats.ContainerLimitBytes, stats.MachineMemoryBytes = uint64(limit), uint64(machine)
	}
	if sqlDB, err := storage.GetDb().DB(); err == nil {
		pool := sqlDB.Stats()
		stats.DBConnections, stats.DBConnectionsMax = pool.InUse, pool.MaxOpenConnections
	}
	stats.Compaction, stats.Buffer = compactionRuns(), bufferStats()
	_, stats.CompactionSharded = broker.OwnsProject(broker.SignalLogs, uuid.Nil)
	stats.ReadsCompressed = true

	current := reading{at: now, counters: readCounters()}
	previous := Counters{}
	if len(r.readings) > 0 {
		previous = r.readings[len(r.readings)-1].counters
	}
	stats.FailedMinutes = r.failedMinutes(now, current.counters.minus(previous))
	r.readings = append(r.readings, current)
	for len(r.readings) > 2 && now.Sub(r.readings[1].at) >= counterWindow {
		r.readings = r.readings[1:]
	}
	// A process younger than the window counts from its start.
	base := Counters{}
	if now.Sub(r.replica.StartedAt) >= counterWindow {
		base = r.readings[0].counters
	}
	stats.Recent = current.counters.minus(base)
	return stats
}

// failedMinutes adds now to each kind of failure in since, what happened after the last
// reading, and drops the minutes older than counterWindow.
func (r *Reporter) failedMinutes(now time.Time, since Counters) map[string][]int64 {
	minute, oldest := now.Unix()/60, now.Add(-counterWindow).Unix()/60
	minutes := map[string][]int64{}
	for failure, count := range map[string]float64{
		failureValkey: since.ValkeyUnreachable, failureIngest: since.IngestErrors,
		failureQueries: since.QueryErrors, failureObjectStorage: since.ObjectStoreErrors,
	} {
		kept := []int64{}
		for _, at := range r.failed[failure] {
			if at > oldest && at != minute {
				kept = append(kept, at)
			}
		}
		if count > 0 || slices.Contains(r.failed[failure], minute) {
			kept = append(kept, minute)
		}
		if len(kept) > 0 {
			minutes[failure] = kept
		}
	}
	r.failed = minutes
	return minutes
}

// diskUsage is the volume holding dir, or its nearest existing parent.
func diskUsage(dir string) (*disk.UsageStat, error) {
	for {
		usage, err := disk.Usage(dir)
		if err == nil {
			return usage, nil
		}
		parent := dir[:max(strings.LastIndex(strings.TrimRight(dir, "/"), "/"), 0)]
		if parent == "" {
			return disk.Usage("/")
		}
		dir = parent
	}
}

func readCounters() Counters {
	var c Counters
	telemetry.Each(telemetry.HTTPRequestDuration, func(labels map[string]string, count float64) {
		failed := strings.HasPrefix(labels["status"], "5")
		switch {
		case ingestRoutes.MatchString(labels["route"]):
			c.IngestRequests += count
			if failed {
				c.IngestErrors += count
			}
		case queryRoutes.MatchString(labels["route"]):
			c.Queries += count
			if failed {
				c.QueryErrors += count
			}
		}
	})
	telemetry.Each(telemetry.GRPCRequestDuration, func(labels map[string]string, count float64) {
		c.IngestRequests += count
		if grpcServerErrors[labels["code"]] {
			c.IngestErrors += count
		}
	})
	failed := func(labels map[string]string) bool { return labels["result"] == telemetry.ResultError }
	c.RowsLost = telemetry.Sum(telemetry.SegmentFlushedRows, failed) +
		telemetry.Sum(telemetry.WriterDroppedRows, nil)
	c.ObjectStoreRequests = telemetry.Sum(telemetry.ObjectStoreRequests, nil)
	c.ObjectStoreErrors = telemetry.Sum(telemetry.ObjectStoreRequests, failed)
	c.ValkeyUnreachable = telemetry.Sum(telemetry.ValkeyUnreachable, nil)
	c.UntrustedForwarded = telemetry.Sum(telemetry.UntrustedForwardedFor, nil)
	return c
}

func bufferStats() map[string]BufferStats {
	buffer := map[string]BufferStats{}
	read := func(gauge prometheus.Collector, set func(stats *BufferStats, value float64)) {
		telemetry.Each(gauge, func(labels map[string]string, value float64) {
			stats := buffer[labels["stream"]]
			set(&stats, value)
			buffer[labels["stream"]] = stats
		})
	}
	read(telemetry.JetStreamStreamBytes, func(stats *BufferStats, v float64) { stats.Bytes = v })
	read(telemetry.JetStreamStreamMaxBytes, func(stats *BufferStats, v float64) { stats.MaxBytes = v })
	read(telemetry.JetStreamStreamMessages, func(stats *BufferStats, v float64) { stats.Messages = v })
	read(telemetry.JetStreamOldestBatchAge, func(stats *BufferStats, v float64) { stats.OldestSeconds = v })
	read(telemetry.JetStreamReplicasLagging, func(stats *BufferStats, v float64) { stats.LaggingReplicas = v })
	return buffer
}

func compactionRuns() map[string]time.Time {
	runs := map[string]time.Time{}
	telemetry.Each(telemetry.LeaderTaskRuns, func(labels map[string]string, count float64) {
		if strings.HasSuffix(labels["task"], "-compaction") && labels["result"] == telemetry.ResultError && count > 0 {
			runs[labels["task"]] = time.Time{}
		}
	})
	telemetry.Each(telemetry.LeaderTaskLastSuccess, func(labels map[string]string, seconds float64) {
		if strings.HasSuffix(labels["task"], "-compaction") {
			runs[labels["task"]] = time.Unix(int64(seconds), 0).UTC()
		}
	})
	return runs
}

func (c Counters) minus(base Counters) Counters {
	return Counters{
		Queries: c.Queries - base.Queries, QueryErrors: c.QueryErrors - base.QueryErrors,
		IngestRequests: c.IngestRequests - base.IngestRequests, IngestErrors: c.IngestErrors - base.IngestErrors,
		RowsLost:            c.RowsLost - base.RowsLost,
		ObjectStoreRequests: c.ObjectStoreRequests - base.ObjectStoreRequests,
		ObjectStoreErrors:   c.ObjectStoreErrors - base.ObjectStoreErrors,
		ValkeyUnreachable:   c.ValkeyUnreachable - base.ValkeyUnreachable,
		UntrustedForwarded:  c.UntrustedForwarded - base.UntrustedForwarded,
	}
}

func (c Counters) plus(other Counters) Counters {
	return c.minus(Counters{}.minus(other))
}
