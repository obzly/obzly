package system_health

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"obzly/internal/storage/segments"
)

// Minimum events before an error ratio means anything.
const minEvents = 20

const (
	// lastingMinutes: failures in fewer of the last 10 minutes are a blip and don't alert.
	lastingMinutes = 3
	// replacementWait: how long a lost replica may take to be replaced before it alerts.
	replacementWait = 5 * time.Minute
)

// facts is everything the checks look at.
type facts struct {
	now                        time.Time
	controlPlane               bool
	objectStorage, jetStream   bool
	replicas                   []Replica
	pendingUploads             int64
	oldestPendingUpload        *time.Time
	labelIndexShare            float64
	labelIndexFull             int
	failedNotifications        int64
	auditFinished              *time.Time
	auditSampled, auditMissing int
	// bufferMaxAge: a batch normally waits this long to be written (INGEST_L0_MAX_AGE).
	bufferMaxAge time.Duration
}

// How much longer than usual a batch may wait in the ingest buffer. A worker lost
// with its node adds about 15 minutes: AckWait, then the time to fill a file again.
const (
	bufferLateWarning  = 30 * time.Minute
	bufferLateCritical = 2 * time.Hour
)

type checkFunc func(f *facts) Check

func evaluate(f *facts) []Check {
	run := []checkFunc{replicasCheck, databaseCheck, valkeyCheck, proxiesCheck}
	if !f.controlPlane {
		run = append(run, ingestCheck, queriesCheck)
		if f.jetStream {
			run = append(run, bufferCheck)
		}
		if f.objectStorage {
			run = append(run, uploadsCheck, objectStorageCheck, integrityCheck)
		}
		run = append(run, diskCheck, memoryCheck, compactionCheck, labelIndexCheck, notificationsCheck)
	}
	checks := make([]Check, 0, len(run))
	for _, check := range run {
		result := check(f)
		if result.Status == StatusOK {
			result.Hint = ""
		}
		checks = append(checks, result)
	}
	return checks
}

// worst is the overall status: that of the worst check.
func worst(checks []Check) string {
	status := StatusOK
	for _, check := range checks {
		if statusRank(check.Status) > statusRank(status) {
			status = check.Status
		}
	}
	return status
}

func replicasCheck(f *facts) Check {
	check := Check{ID: "replicas", Title: "Replicas", Hint: "Look at the killed replica's last state: out of " +
		"memory, failed liveness probes and a lost node, such as a reclaimed Spot instance, are the usual causes."}
	var missing []Replica
	var crashed []string
	crashedAgain := false
	crashes, live, workers := 0, 0, 0
	for _, replica := range f.replicas {
		if f.now.Sub(replica.ReportedAt) > replicaMissingAfter {
			missing = append(missing, replica)
			continue
		}
		live++
		if replica.ServiceMode == "worker" || replica.ServiceMode == "all" {
			workers++
		}
		recent := 0
		for _, crash := range replica.Crashes {
			if f.now.Sub(crash) < time.Hour {
				recent++
			}
		}
		if recent > 0 {
			crashed = append(crashed, replica.Instance)
			crashes += recent
			crashedAgain = crashedAgain || recent > 1
		}
	}
	var found []string
	if !f.controlPlane && workers == 0 {
		check.escalate(StatusCritical)
		found = append(found, "No worker is reporting, so nothing is compacted, uploaded or alerted on")
	}
	replaced, lost := f.splitReplaced(missing)
	if len(lost) > 0 {
		// Its replacement may still be starting.
		check.escalateIf(StatusWarning, slices.ContainsFunc(lost, func(replica Replica) bool {
			return f.now.Sub(replica.ReportedAt) > replacementWait
		}))
		found = append(found, instances(lost)+" stopped reporting without shutting down")
	}
	if len(replaced) > 0 {
		check.escalateIf(StatusWarning, false)
		found = append(found, instances(replaced)+" stopped reporting without shutting down, since replaced")
	}
	if crashes > 0 {
		// One restart each is what losing a node looks like for replicas that keep their name.
		check.escalateIf(StatusWarning, crashedAgain)
		if crashes >= 3 {
			check.escalate(StatusCritical)
		}
		found = append(
			found,
			fmt.Sprintf("%s killed and restarted %s in the last hour", names(crashed), times(crashes)),
		)
	}
	return check.finish(found, fmt.Sprintf("%s reporting", plural(live, "replica")))
}

func databaseCheck(f *facts) Check {
	check := Check{ID: "database", Title: "Database connections", Hint: "Requests are waiting for a Postgres " +
		"connection: look for slow statements or locks in Postgres."}
	var full []string
	for _, replica := range f.live() {
		if replica.Stats.DBConnectionsMax > 0 && replica.Stats.DBConnections >= replica.Stats.DBConnectionsMax {
			full = append(full, replica.Instance)
		}
	}
	if len(full) == 0 {
		return check.finish(nil, "Every replica has free connections")
	}
	check.escalate(StatusWarning)
	return check.finish([]string{names(full) + " using every Postgres connection allowed"}, "")
}

func valkeyCheck(f *facts) Check {
	check := Check{ID: "valkey", Title: "Valkey", Hint: "Check that Valkey is running and reachable: locks, " +
		"sessions and shared rate limits depend on it."}
	if count := f.recent().ValkeyUnreachable; count > 0 {
		check.escalateIf(StatusWarning, f.lasting(failureValkey))
		return check.finish([]string{fmt.Sprintf("Unreachable %s in the last 10 minutes", times(int(count)))}, "")
	}
	return check.finish(nil, "Reachable")
}

// proxiesCheck: with a load balancer in front but TRUSTED_PROXIES unset, every
// client has the balancer's IP, so one client's failed sign-ins throttle everyone.
// Shown without alerting: it is a setting to fix, not an outage.
func proxiesCheck(f *facts) Check {
	check := Check{ID: "proxies", Title: "Client IPs", Hint: "Set TRUSTED_PROXIES to the load balancer or " +
		"ingress addresses (CIDRs) so client IPs come from X-Forwarded-For; until then sign-in limits and " +
		"IP allow-lists see the proxy's IP for every client."}
	if count := f.recent().UntrustedForwarded; count > 0 {
		check.escalateIf(StatusWarning, false)
		return check.finish([]string{fmt.Sprintf(
			"%.0f requests in the last 10 minutes sent X-Forwarded-For from a proxy not in TRUSTED_PROXIES", count,
		)}, "")
	}
	return check.finish(nil, "No requests through an untrusted proxy")
}

func ingestCheck(f *facts) Check {
	check := Check{ID: "ingest", Title: "Ingest", Hint: "Look for the reason in the api and worker logs."}
	recent := f.recent()
	var found []string
	if recent.RowsLost > 0 {
		check.escalate(StatusCritical)
		found = append(found, fmt.Sprintf("%.0f rows lost in the last 10 minutes", recent.RowsLost))
	}
	if share, ok := ratio(recent.IngestErrors, recent.IngestRequests); ok && share >= 0.01 {
		lasting := f.lasting(failureIngest)
		check.escalateIf(StatusWarning, lasting)
		if share >= 0.1 {
			check.escalateIf(StatusCritical, lasting)
		}
		found = append(found, fmt.Sprintf("%s of ingest requests failed in the last 10 minutes", percent(share)))
	}
	return check.finish(found, fmt.Sprintf("%.0f requests in the last 10 minutes, none lost", recent.IngestRequests))
}

func queriesCheck(f *facts) Check {
	check := Check{ID: "queries", Title: "Queries", Hint: "Look for the failing requests in the system project's " +
		"traces or the api logs."}
	recent := f.recent()
	share, ok := ratio(recent.QueryErrors, recent.Queries)
	if !ok || share < 0.05 {
		return check.finish(
			nil,
			fmt.Sprintf("%.0f in the last 10 minutes, %.0f failed", recent.Queries, recent.QueryErrors),
		)
	}
	lasting := f.lasting(failureQueries)
	check.escalateIf(StatusWarning, lasting)
	if share >= 0.25 {
		check.escalateIf(StatusCritical, lasting)
	}
	return check.finish([]string{
		fmt.Sprintf("%s of %.0f queries failed in the last 10 minutes", percent(share), recent.Queries),
	}, "")
}

func bufferCheck(f *facts) Check {
	check := Check{ID: "ingest-buffer", Title: "Ingest buffer", Hint: "A full buffer refuses new data. Add workers " +
		"or CPU if it keeps growing; check the brokers if a copy is behind."}
	streams := map[string]BufferStats{}
	for _, replica := range f.live() {
		for name, stats := range replica.Stats.Buffer {
			streams[name] = stats
		}
	}
	fullest, share := "", 0.0
	oldest, waited := "", time.Duration(0)
	var found []string
	for _, name := range sortedKeys(streams) {
		stats := streams[name]
		if stats.MaxBytes > 0 && stats.Bytes/stats.MaxBytes >= share {
			fullest, share = name, stats.Bytes/stats.MaxBytes
		}
		if age := time.Duration(stats.OldestSeconds * float64(time.Second)); age > waited {
			oldest, waited = name, age
		}
		if stats.LaggingReplicas > 0 {
			check.escalate(StatusWarning)
			found = append(found, fmt.Sprintf("%s has %s behind or offline",
				name, plural(int(stats.LaggingReplicas), "broker copy")))
		}
	}
	if share >= 0.7 {
		check.escalate(StatusWarning)
		if share >= 0.9 {
			check.escalate(StatusCritical)
		}
		found = append(found, fmt.Sprintf("%s is %s full", fullest, percent(share)))
	}
	// Time, not only bytes: compressed batches (v1.3.9) fill the buffer several
	// times slower, so workers can be hours behind before it looks full.
	if late := waited - f.bufferMaxAge; late >= bufferLateWarning {
		check.escalate(StatusWarning)
		if late >= bufferLateCritical {
			check.escalate(StatusCritical)
		}
		found = append(found, fmt.Sprintf("the oldest batch in %s has waited %s", oldest, duration(waited)))
	}
	if len(streams) == 0 {
		return check.finish(nil, "Not measured yet")
	}
	return check.finish(found, fmt.Sprintf("%s full at most", percent(share)))
}

func uploadsCheck(f *facts) Check {
	check := Check{ID: "uploads", Title: "Uploads to object storage", Hint: "Until a segment is uploaded its only " +
		"copy is on a worker's disk. Check the bucket's permissions and the worker logs."}
	if f.pendingUploads == 0 || f.oldestPendingUpload == nil {
		return check.finish(nil, "Nothing waiting")
	}
	age := f.now.Sub(*f.oldestPendingUpload)
	detail := fmt.Sprintf("%s waiting, the oldest for %s", plural(int(f.pendingUploads), "segment"), duration(age))
	if age < 15*time.Minute {
		return check.finish(nil, detail)
	}
	check.escalate(StatusWarning)
	if age >= time.Hour {
		check.escalate(StatusCritical)
	}
	return check.finish([]string{detail}, "")
}

func objectStorageCheck(f *facts) Check {
	check := Check{ID: "object-storage", Title: "Object storage", Hint: "Check the bucket's permissions, " +
		"credentials and network path."}
	recent := f.recent()
	share, ok := ratio(recent.ObjectStoreErrors, recent.ObjectStoreRequests)
	if !ok || share < 0.05 {
		return check.finish(nil, fmt.Sprintf("%.0f requests in the last 10 minutes, %.0f failed",
			recent.ObjectStoreRequests, recent.ObjectStoreErrors))
	}
	lasting := f.lasting(failureObjectStorage)
	check.escalateIf(StatusWarning, lasting)
	if share >= 0.5 {
		check.escalateIf(StatusCritical, lasting)
	}
	return check.finish([]string{fmt.Sprintf("%s of requests failed in the last 10 minutes", percent(share))}, "")
}

func integrityCheck(f *facts) Check {
	check := Check{ID: "integrity", Title: "Stored data", Hint: "Sampled segments are missing or damaged in the " +
		"bucket. Check for a lifecycle rule or anything else deleting objects."}
	if f.auditFinished == nil || f.auditSampled == 0 {
		return check.finish(nil, "Nothing checked yet")
	}
	if f.auditMissing == 0 {
		return check.finish(nil, fmt.Sprintf("%s checked %s ago, all good",
			plural(f.auditSampled, "segment"), duration(f.now.Sub(*f.auditFinished))))
	}
	check.escalate(StatusCritical)
	return check.finish([]string{
		fmt.Sprintf("%d of %s checked failed", f.auditMissing, plural(f.auditSampled, "segment")),
	}, "")
}

// diskCheck warns above 85%: a Kubernetes node's disk sits just below it, where the kubelet
// starts deleting unused images.
func diskCheck(f *facts) Check {
	return f.fullestReplica(Check{
		ID: "disk", Title: "Disk", Hint: "Grow the volume, or find what keeps segments from being uploaded.",
	}, "disk", 0.85, 0.95, func(s ReplicaStats) (uint64, uint64) { return s.DiskUsedBytes, s.DiskTotalBytes })
}

// memoryCheck also shows replicas whose limit is over their machine's memory, without
// alerting: a setting to fix, not an outage.
func memoryCheck(f *facts) Check {
	check := f.fullestReplica(Check{
		ID: "memory", Title: "Memory", Hint: "Raise the memory limit before the replica is killed for using it all.",
	}, "memory", 0.9, 0, func(s ReplicaStats) (uint64, uint64) { return s.MemoryUsedBytes, s.MemoryLimitBytes })
	found := []string{check.Detail}
	for _, replica := range f.live() {
		if machine := replica.Stats.MachineMemoryBytes; machine > 0 {
			found = append(found, fmt.Sprintf("%s may use %s but its machine has %s", replica.Instance,
				segments.FormatBytes(int64(replica.Stats.ContainerLimitBytes)), segments.FormatBytes(int64(machine))))
		}
	}
	if len(found) == 1 {
		return check
	}
	advice := "Set the memory request equal to the limit, so the replica only runs on a machine that has it, or " +
		"lower the limit: a machine that runs out of memory evicts it."
	if check.Status == StatusOK {
		check.Hint = advice
	} else {
		check.Hint += " " + advice
	}
	check.escalateIf(StatusWarning, false)
	return check.finish(found, "")
}

func compactionCheck(f *facts) Check {
	check := Check{ID: "compaction", Title: "Compaction", Hint: "Queries slow down as small segments pile up. Look " +
		"for compaction errors in the worker logs."}
	var workers, shared []Replica
	for _, replica := range f.live() {
		if replica.ServiceMode != "worker" && replica.ServiceMode != "all" {
			continue
		}
		workers = append(workers, replica)
		if !replica.Stats.CompactionSharded {
			shared = append(shared, replica)
		}
	}
	if len(workers) == 0 {
		return check.finish(nil, "No worker is reporting")
	}
	found := f.stalledCompaction(&check, shared, "")
	for _, replica := range workers {
		if replica.Stats.CompactionSharded {
			found = append(found, f.stalledCompaction(&check, []Replica{replica}, " on "+replica.Instance)...)
		}
	}
	return check.finish(found, "Running")
}

// stalledCompaction escalates check for each signal that none of workers finished a
// pass of lately, and describes them. Passes move between workers that share the work,
// and a new worker hasn't finished one yet: the clock starts when the longest-running
// worker did.
func (f *facts) stalledCompaction(check *Check, workers []Replica, where string) []string {
	if len(workers) == 0 {
		return nil
	}
	since := workers[0].StartedAt
	last := map[string]time.Time{}
	for _, replica := range workers {
		if replica.StartedAt.Before(since) {
			since = replica.StartedAt
		}
		for task, at := range replica.Stats.Compaction {
			if at.After(last[task]) {
				last[task] = at
			}
		}
	}
	var found []string
	for _, task := range []string{"logs-compaction", "metrics-compaction", "spans-compaction"} {
		at := last[task]
		if at.Before(since) {
			at = since
		}
		if age := f.now.Sub(at); age >= time.Hour {
			check.escalate(StatusWarning)
			if age >= 6*time.Hour {
				check.escalate(StatusCritical)
			}
			found = append(found, fmt.Sprintf("No finished %s pass%s for %s",
				strings.TrimSuffix(task, "-compaction"), where, duration(age)))
		}
	}
	return found
}

func labelIndexCheck(f *facts) Check {
	check := Check{ID: "label-index", Title: "Metric label index", Hint: "New label values stop showing in pickers, " +
		"and lookups get slower. Drop labels with unique values, such as ids, before sending."}
	if f.labelIndexShare < 0.8 {
		return check.finish(nil, fmt.Sprintf("%s of the limit at most", percent(f.labelIndexShare)))
	}
	check.escalate(StatusWarning)
	if f.labelIndexFull > 0 {
		return check.finish([]string{plural(f.labelIndexFull, "project") + " at the limit"}, "")
	}
	return check.finish([]string{fmt.Sprintf("A project is at %s of the limit", percent(f.labelIndexShare))}, "")
}

func notificationsCheck(f *facts) Check {
	check := Check{ID: "notifications", Title: "Alert delivery", Hint: "Test the channels in Settings → Notifications."}
	if f.failedNotifications == 0 {
		return check.finish(nil, "No failures in the last hour")
	}
	check.escalate(StatusWarning)
	return check.finish([]string{
		plural(int(f.failedNotifications), "notification") + " given up on in the last hour",
	}, "")
}

func (f *facts) live() []Replica {
	var live []Replica
	for _, replica := range f.replicas {
		if f.now.Sub(replica.ReportedAt) <= replicaMissingAfter {
			live = append(live, replica)
		}
	}
	return live
}

func (f *facts) recent() Counters {
	var total Counters
	for _, replica := range f.live() {
		total = total.plus(replica.Stats.Recent)
	}
	return total
}

// lasting: failure happened in enough of the last 10 minutes, on any replica, to be more
// than a blip.
func (f *facts) lasting(failure string) bool {
	minutes := map[int64]bool{}
	for _, replica := range f.live() {
		for _, minute := range replica.Stats.FailedMinutes[failure] {
			minutes[minute] = true
		}
	}
	return len(minutes) >= lastingMinutes
}

// splitReplaced tells the missing replicas another of the same mode took over from. Each
// replacement counts once, and may have started while the old one was shutting down.
func (f *facts) splitReplaced(missing []Replica) (replaced, lost []Replica) {
	missing = slices.Clone(missing)
	// Last gone first: it has the fewest candidates.
	slices.SortFunc(missing, func(a, b Replica) int { return b.ReportedAt.Compare(a.ReportedAt) })
	candidates := f.live()
	for _, gone := range missing {
		index := slices.IndexFunc(candidates, func(replica Replica) bool {
			return replica.ServiceMode == gone.ServiceMode &&
				replica.StartedAt.After(gone.StartedAt) &&
				replica.StartedAt.After(gone.ReportedAt.Add(-replacementWait))
		})
		if index < 0 {
			lost = append(lost, gone)
			continue
		}
		candidates = slices.Delete(candidates, index, index+1)
		replaced = append(replaced, gone)
	}
	return replaced, lost
}

// fullestReplica compares the replica using the largest share of what to warn and
// critical (0: never).
func (f *facts) fullestReplica(
	check Check, what string, warn, critical float64, use func(ReplicaStats) (used, total uint64),
) Check {
	fullest, share := "", 0.0
	for _, replica := range f.live() {
		used, total := use(replica.Stats)
		if total > 0 && float64(used)/float64(total) >= share {
			fullest, share = replica.Instance, float64(used)/float64(total)
		}
	}
	if fullest == "" {
		return check.finish(nil, "No limit set")
	}
	if share < warn {
		return check.finish(nil, fmt.Sprintf("%s used at most", percent(share)))
	}
	check.escalate(StatusWarning)
	if critical > 0 && share >= critical {
		check.escalate(StatusCritical)
	}
	return check.finish([]string{fmt.Sprintf("%s uses %s of its %s", fullest, percent(share), what)}, "")
}

// escalate raises the check to at least status, and alerts.
func (c *Check) escalate(status string) {
	c.escalateIf(status, true)
}

// escalateIf raises the check to at least status, and alerts only if loud.
func (c *Check) escalateIf(status string, loud bool) {
	c.loud = c.loud || loud
	if statusRank(status) > statusRank(c.Status) {
		c.Status = status
	}
}

// finish sets the detail: what was found, or fine when nothing was.
func (c Check) finish(found []string, fine string) Check {
	if c.Status == "" {
		c.Status = StatusOK
	}
	c.Quiet = c.Status != StatusOK && !c.loud
	c.Detail = fine
	if len(found) > 0 {
		c.Detail = strings.Join(found, "; ")
	}
	return c
}

func statusRank(status string) int {
	return slices.Index([]string{StatusOK, StatusWarning, StatusCritical}, status)
}

func ratio(part, total float64) (float64, bool) {
	if total < minEvents {
		return 0, false
	}
	return part / total, true
}

func percent(share float64) string {
	if share > 0 && share < 0.1 {
		return fmt.Sprintf("%.1f%%", share*100)
	}
	return fmt.Sprintf("%.0f%%", share*100)
}

func plural(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	if stem, ok := strings.CutSuffix(noun, "y"); ok {
		return fmt.Sprintf("%d %sies", count, stem)
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

func times(count int) string {
	if count == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", count)
}

func duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < 2*time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	}
	return plural(int(d/(24*time.Hour)), "day")
}

func instances(replicas []Replica) string {
	list := make([]string, 0, len(replicas))
	for _, replica := range replicas {
		list = append(list, replica.Instance)
	}
	return names(list)
}

// names lists up to three instances.
func names(instances []string) string {
	slices.Sort(instances)
	if len(instances) > 3 {
		return fmt.Sprintf("%s and %d more", strings.Join(instances[:3], ", "), len(instances)-3)
	}
	return strings.Join(instances, ", ")
}

func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
