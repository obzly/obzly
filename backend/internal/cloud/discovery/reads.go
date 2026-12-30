package discovery

import (
	"slices"
	"strings"
	"time"

	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

// Read is a scope a discovery listed completely, so what it didn't find
// there is gone. Empty fields mean all the connection covers.
type Read struct {
	AccountID string    `json:"accountId,omitempty"`
	Region    string    `json:"region,omitempty"`
	Types     []string  `json:"types,omitempty"`
	At        time.Time `json:"at"`
}

const (
	readMetric = "cloud_inventory_read_timestamp_seconds"
	// maxReads bounds the series of one connection's reads; past it the
	// Site only learns later what is gone.
	maxReads = 500
	// keepUnreadFor is how long resources a discovery couldn't look for are
	// kept; the Site calls them terminated after as long.
	keepUnreadFor = 24 * time.Hour
	// stateTerminated is sent for a resource that is gone.
	stateTerminated = "terminated"
)

// awsReadCalls are the calls that list each type; any failing leaves the
// type's listing incomplete.
var awsReadCalls = map[string][]string{
	"aws_ec2_instance":      {"ec2:DescribeInstances"},
	"aws_load_balancer":     {"elasticloadbalancing:DescribeLoadBalancers"},
	"aws_eks_cluster":       {"eks:ListClusters", "eks:DescribeCluster"},
	"aws_rds_instance":      {"rds:DescribeDBInstances"},
	"aws_autoscaling_group": {"autoscaling:DescribeAutoScalingGroups"},
	"aws_lambda_function":   {"lambda:ListFunctions"},
}

// ReadGauges tell the Site what connection's last discovery read
// completely, so it can tell a deleted resource from a scan that stopped.
// They are only true along with everything found (Gauges).
func ReadGauges(connection spec.CloudConnection, reads []Read) []report.Gauge {
	if len(reads) == 0 {
		// Nothing was; at 0 it still says that this probe would tell, so the
		// Site doesn't go by what else reports.
		reads = []Read{{At: time.UnixMilli(0)}}
	}
	points := make([]report.Gauge, 0, len(reads))
	for _, read := range reads {
		labels := map[string]string{"cloud_connection_id": connection.ID, "cloud_provider": connection.Provider}
		for key, value := range map[string]string{
			"cloud_account_id": read.AccountID, "cloud_region": read.Region,
			"cloud_resource_types": strings.Join(read.Types, ","),
		} {
			if value != "" {
				labels[key] = value
			}
		}
		points = append(points, report.Gauge{Name: readMetric, Value: unixSeconds(read.At), Labels: labels})
	}
	return points
}

// RemovedGauge tells the Site that connection no longer inventories into
// this project since at.
func RemovedGauge(connection spec.CloudConnection, at time.Time) report.Gauge {
	return report.Gauge{Name: readMetric, Value: unixSeconds(at), Labels: map[string]string{
		"cloud_connection_id": connection.ID, "cloud_provider": connection.Provider, "cloud_connection_removed": "true",
	}}
}

// KeepUnread is what a discovery found plus the previous resources in
// scopes it couldn't read: a failed account, region or page doesn't mean
// they are gone. An account that stays unreadable loses them after
// keepUnreadFor.
func KeepUnread(previous []Resource, result Result) []Resource {
	found := make(map[string]bool, len(result.Resources))
	for _, resource := range result.Resources {
		found[resource.ID] = true
	}
	kept := result.Resources
	for _, resource := range markUnread(previous) {
		if len(kept) >= maxAWSResources {
			break
		}
		if found[resource.ID] || time.Since(resource.UnreadSince) >= keepUnreadFor ||
			slices.ContainsFunc(result.Reads, func(read Read) bool { return read.covers(resource) }) {
			continue
		}
		kept = append(kept, resource)
	}
	return kept
}

// UpgradeIDs renames the EKS clusters a probe before v1.3.11 couldn't
// describe and so knew by name only: they'd look deleted.
func UpgradeIDs(resources []Resource) {
	for i, resource := range resources {
		if resource.Type == "aws_eks_cluster" && !strings.HasPrefix(resource.ID, "arn:") {
			resources[i].ID = eksClusterARN(resource.Region, resource.AccountID, resource.ID)
		}
	}
}

// MarkUnread is resources after a scan that couldn't read any of them.
func MarkUnread(resources []Resource) []Resource { return markUnread(resources) }

// Reporting are the resources to send as they were last read: not those
// that couldn't be for three health scans (every refresh), so the Site
// shows them as not reporting.
func Reporting(resources []Resource, refresh time.Duration) []Resource {
	reporting := make([]Resource, 0, len(resources))
	for _, resource := range resources {
		if resource.UnreadSince.IsZero() || justUnread(resource, refresh) {
			reporting = append(reporting, resource)
		}
	}
	return reporting
}

// AnyJustUnread: some resource stopped being readable so recently that
// looking again soon is worth it.
func AnyJustUnread(resources []Resource, refresh time.Duration) bool {
	return slices.ContainsFunc(resources, func(r Resource) bool {
		return !r.UnreadSince.IsZero() && justUnread(r, refresh)
	})
}

// awsAccountReads are the scopes an account's scan read completely: the
// types every region answered for as one, then what single regions add.
func awsAccountReads(account string, regions map[string][]string, buckets, allRegions bool) []Read {
	var reads []Read
	var everywhere []string
	if allRegions && len(regions) > 0 {
		for kind := range awsReadCalls {
			missing := false
			for _, types := range regions {
				missing = missing || !slices.Contains(types, kind)
			}
			if !missing {
				everywhere = append(everywhere, kind)
			}
		}
	}
	if buckets {
		everywhere = append(everywhere, "aws_s3_bucket")
	}
	if len(everywhere) > 0 {
		slices.Sort(everywhere)
		reads = append(reads, Read{AccountID: account, Types: everywhere})
	}
	for region, types := range regions {
		var more []string
		for _, kind := range types {
			if !slices.Contains(everywhere, kind) {
				more = append(more, kind)
			}
		}
		if len(more) > 0 {
			slices.Sort(more)
			reads = append(reads, Read{AccountID: account, Region: region, Types: more})
		}
	}
	return reads
}

// awsRegionTypes are the types of connection sub listed completely.
func awsRegionTypes(connection spec.CloudConnection, sub *tracker) []string {
	var types []string
	for kind, calls := range awsReadCalls {
		if wants(connection, strings.TrimPrefix(kind, "aws_")) && !sub.failedAny(calls...) {
			types = append(types, kind)
		}
	}
	return types
}

// read notes scopes listed completely.
func (t *tracker) read(reads ...Read) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.reads = append(t.reads, reads...)
}

// cap notes that the listing stopped at a limit.
func (t *tracker) cap() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.capped = true
}

func (r Read) covers(resource Resource) bool {
	return (r.AccountID == "" || r.AccountID == resource.AccountID) &&
		(r.Region == "" || r.Region == resource.Region) &&
		(len(r.Types) == 0 || slices.Contains(r.Types, resource.Type))
}

// justUnread: for less than three scans, and half a one as scans don't
// start on the dot.
func justUnread(resource Resource, refresh time.Duration) bool {
	return time.Since(resource.UnreadSince) < refresh*5/2
}

// markUnread copies resources, noting now on those that were readable.
func markUnread(resources []Resource) []Resource {
	now := time.Now().UTC()
	marked := slices.Clone(resources)
	for i := range marked {
		if marked[i].UnreadSince.IsZero() {
			marked[i].UnreadSince = now
		}
	}
	return marked
}

// restoreUnread takes back what a scan of known noted on resources.
func restoreUnread(known, resources []Resource) {
	before := make(map[string]time.Time, len(known))
	for _, resource := range known {
		before[resource.ID] = resource.UnreadSince
	}
	for i := range resources {
		if !resources[i].UnreadSince.IsZero() {
			resources[i].UnreadSince = before[resources[i].ID]
		}
	}
}

// complete is what a discovery started at started read completely: with
// every call answered, all of an AWS connection. Azure leaves out what the
// identity can't see without an error, so there only the subscriptions
// that answered with something count.
func (t *tracker) complete(provider string, started time.Time) []Read {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal != nil {
		return nil
	}
	reads := t.reads[:min(len(t.reads), maxReads)]
	// Signed in to another account than the connection's, it can't speak for the connection's own.
	if provider == spec.ProviderAWS && len(t.failed) == 0 && len(t.blocked) == 0 && !t.capped &&
		t.wrongAccount == nil {
		reads = []Read{{}}
	}
	for i := range reads {
		reads[i].At = started
	}
	return reads
}

// goneSince are the known resources a health scan no longer found.
func goneSince(known, found []Resource) []Resource {
	still := make(map[string]bool, len(found))
	for _, resource := range found {
		still[resource.ID] = true
	}
	var gone []Resource
	for _, resource := range known {
		if !still[resource.ID] {
			resource.State, resource.Health, resource.Targets = stateTerminated, "", nil
			gone = append(gone, resource)
		}
	}
	return gone
}

func unixSeconds(at time.Time) float64 { return float64(at.UnixMilli()) / 1000 }
