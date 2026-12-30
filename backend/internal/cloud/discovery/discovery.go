// Package discovery lists the resources of one cloud connection - an AWS
// account or Organization, an Azure subscription or management group -
// for Infrastructure (docs/INFRASTRUCTURE.md "Cloud connections"). It runs
// in obzly-probe with read-only credentials it never stores.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

// Resource is one discovered resource. Type is provider-prefixed, e.g.
// aws_ec2_instance or azure_virtual_machine.
type Resource struct {
	Provider  string
	AccountID string
	Region    string
	Type      string
	ID        string
	Name      string
	State     string
	// Health from a health scan: healthy, degraded, unhealthy or unknown;
	// empty when the cloud has no health for it.
	Health string `json:",omitempty"`
	// Attributes become labels: host_id, k8s_cluster_name, instance_type...
	Attributes map[string]string
	// Targets: a load balancer's targets by health (healthy, unhealthy...);
	// nil when they weren't read.
	Targets map[string]int
	// UnreadSince is when scans stopped being able to read it; zero while they
	// can.
	UnreadSince time.Time `json:",omitzero"`
}

// TokenSource fetches the control plane's federated token.
type TokenSource func(ctx context.Context) (string, error)

type Options struct {
	HTTP  *http.Client
	Token TokenSource
	// Throttle paces calls; share one across a connection's scans.
	Throttle *Throttle
	// AWS keeps sign-ins between a connection's scans; nil signs in each
	// time (Test access).
	AWS *AWSCache
	// Sample is Test access: the first account and at most two regions,
	// so it answers within the wizard's wait.
	Sample bool
	// AWSEndpoint and the Azure ones point at a fake in tests.
	AWSEndpoint     string
	AzureLogin      string
	AzureManagement string
	AzureIMDS       string
	// AzureBlob replaces https://{account}.blob.core.windows.net ({account} is kept).
	AzureBlob        string
	FederatedTokenFS func(path string) ([]byte, error)
	Getenv           func(string) string
}

// Result is what one scan found and how each use went.
type Result struct {
	Resources []Resource
	Scan      spec.CloudScan
	// Reads: what a discovery listed completely.
	Reads []Read
	// Gone: the known resources a health scan found deleted.
	Gone []Resource
}

// A resource's health from a health scan.
const (
	HealthHealthy   = "healthy"
	HealthDegraded  = "degraded"
	HealthUnhealthy = "unhealthy"
	HealthUnknown   = "unknown"
)

const (
	// maxRegionsInParallel and maxAccountsInParallel bound API calls in
	// flight per scan (up to 16 at once for an Organization).
	maxRegionsInParallel  = 4
	maxAccountsInParallel = 4
	sampleRegions         = 2
)

// Discover lists everything connection can see, once.
func Discover(ctx context.Context, connection spec.CloudConnection, options Options) Result {
	started := time.Now().UTC()
	ctx, stats := withStats(ctx)
	options = options.prepared()
	tracker := newTracker()
	var resources []Resource
	switch connection.Provider {
	case spec.ProviderAWS:
		resources = discoverAWS(ctx, connection, options, tracker)
	case spec.ProviderAzure:
		resources = discoverAzure(ctx, connection, options, tracker)
	default:
		tracker.fail(fmt.Errorf("unknown provider %q", connection.Provider))
	}
	result := finish(ctx, spec.ScanInventory, connection, filterTypes(connection, resources), tracker, stats, started)
	if !options.Sample && !result.Scan.Partial {
		result.Reads = tracker.complete(connection.Provider, started)
	}
	return result
}

// CheckHealth re-reads the state and health of known, the resources the
// last discovery found; resources it doesn't know wait for the next one.
// Result.Resources are the known resources still there, updated; those
// that couldn't be read come back as they were, with UnreadSince.
// Result.Gone are the ones that are deleted.
func CheckHealth(ctx context.Context, connection spec.CloudConnection, known []Resource, options Options) Result {
	started := time.Now().UTC()
	ctx, stats := withStats(ctx)
	options = options.prepared()
	tracker := newTracker()
	var resources []Resource
	switch connection.Provider {
	case spec.ProviderAWS:
		resources = healthAWS(ctx, connection, known, options, tracker)
	case spec.ProviderAzure:
		resources = healthAzure(ctx, connection, known, options, tracker)
	default:
		tracker.fail(fmt.Errorf("unknown provider %q", connection.Provider))
	}
	result := finish(ctx, spec.ScanHealth, connection, resources, tracker, stats, started)
	if result.Scan.Partial && tracker.answered() {
		// It ran out of time; that isn't lost access.
		restoreUnread(known, result.Resources)
	}
	result.Gone = goneSince(known, resources)
	if connection.Provider == spec.ProviderAzure {
		// Azure leaves out a subscription the identity lost access to.
		answered := map[string]bool{}
		for _, resource := range resources {
			answered[resource.AccountID] = true
		}
		result.Gone = slices.DeleteFunc(result.Gone, func(r Resource) bool { return !answered[r.AccountID] })
	}
	return result
}

// Merge is updates followed by the resources of base not among them.
func Merge(base, updates []Resource) []Resource {
	seen := make(map[string]bool, len(updates))
	merged := make([]Resource, 0, max(len(base), len(updates)))
	for _, resource := range updates {
		seen[resource.ID] = true
		merged = append(merged, resource)
	}
	for _, resource := range base {
		if !seen[resource.ID] {
			merged = append(merged, resource)
		}
	}
	return merged
}

// CarryHealth gives found the health previous had for the same resources,
// until the next health scan reads it again, and load balancers whose
// targets weren't read their last ones.
func CarryHealth(previous, found []Resource) []Resource {
	last := make(map[string]Resource, len(previous))
	for _, resource := range previous {
		last[resource.ID] = resource
	}
	for i := range found {
		switch {
		case found[i].Type == awsLoadBalancerType:
			found[i] = keepTargets(found[i], last[found[i].ID])
		case found[i].Health == "":
			found[i].Health = last[found[i].ID].Health
		}
	}
	return found
}

// finish summarizes a scan: counts, regions, how each use went, and
// whether it stopped at its time limit.
func finish(
	ctx context.Context,
	kind string,
	connection spec.CloudConnection,
	resources []Resource,
	tracker *tracker,
	stats *scanStats,
	started time.Time,
) Result {
	scan := spec.CloudScan{
		Kind: kind, Uses: map[string]spec.UseResult{}, Resources: len(resources), Types: map[string]int{},
		StartedAt: started, Duration: time.Since(started).Seconds(),
		Throttled: int(stats.throttled.Load()), StoodDown: time.Duration(stats.stoodDown.Load()).Seconds(),
		Partial: errors.Is(ctx.Err(), context.DeadlineExceeded),
	}
	regions := map[string]bool{}
	for _, resource := range resources {
		scan.Types[resource.Type]++
		if resource.Region != "" {
			regions[resource.Region] = true
		}
	}
	for region := range regions {
		scan.Regions = append(scan.Regions, region)
	}
	sort.Strings(scan.Regions)
	use := tracker.result()
	if note := tracker.blockedNote(); note != "" && use.Message == "" {
		use.Message = note
	}
	scan.Errors = tracker.errorList()
	scan.Incomplete = tracker.incomplete()
	if scan.Partial {
		use = spec.UseResult{
			State: spec.UseError, Missing: use.Missing,
			Message: fmt.Sprintf("stopped at its %.0f-minute time limit; the %d resources found were still sent "+
				"(scan less often or narrow the regions and types)", scan.Duration/60, len(resources)),
		}
	}
	// Discovery and health scans grade inventory only; cost reports on its own (CollectCost).
	scan.Uses[spec.UseInventory] = use
	return Result{Resources: resources, Scan: scan}
}

// Gauges turns resources into cloud_resource_info (1 per resource, its
// identity, state, health and attributes as labels) and cloud_lb_targets
// (per target health; healthy and unhealthy also at 0, so a load balancer
// whose last target left doesn't keep its old counts). refresh is how
// often they're resent, in seconds.
func Gauges(connection spec.CloudConnection, resources []Resource, refresh int) []report.Gauge {
	points := make([]report.Gauge, 0, len(resources))
	for _, resource := range resources {
		labels := map[string]string{}
		for key, value := range resource.Attributes {
			if value != "" {
				labels[key] = value
			}
		}
		identity := map[string]string{
			"cloud_connection_id": connection.ID,
			"cloud_provider":      resource.Provider,
			"cloud_account_id":    resource.AccountID,
			"cloud_region":        resource.Region,
			"cloud_resource_type": resource.Type,
			"cloud_resource_id":   resource.ID,
		}
		for key, value := range identity {
			labels[key] = value
		}
		labels["cloud_resource_name"] = resource.Name
		labels["cloud_resource_state"] = resource.State
		if resource.Health != "" {
			labels["cloud_health"] = resource.Health
		}
		if refresh > 0 {
			labels["cloud_refresh_seconds"] = strconv.Itoa(refresh)
		}
		points = append(points, report.Gauge{Name: "cloud_resource_info", Value: 1, Labels: labels})
		targets := resource.Targets
		if targets != nil {
			targets = map[string]int{"healthy": 0, "unhealthy": 0}
			maps.Copy(targets, resource.Targets)
		}
		for health, count := range targets {
			targetLabels := map[string]string{"health": health}
			for key, value := range identity {
				targetLabels[key] = value
			}
			points = append(points, report.Gauge{Name: "cloud_lb_targets", Value: float64(count), Labels: targetLabels})
		}
	}
	return points
}

func (o Options) prepared() Options {
	if o.Throttle == nil {
		o.Throttle = NewThrottle()
	}
	o.HTTP = o.Throttle.client(o.HTTP)
	return o
}

func filterTypes(connection spec.CloudConnection, resources []Resource) []Resource {
	if len(connection.ResourceTypes) == 0 {
		return resources
	}
	kept := resources[:0]
	for _, resource := range resources {
		if slices.Contains(connection.ResourceTypes, strings.TrimPrefix(resource.Type, connection.Provider+"_")) {
			kept = append(kept, resource)
		}
	}
	return kept
}

func wants(connection spec.CloudConnection, kind string) bool {
	return len(connection.ResourceTypes) == 0 || slices.Contains(connection.ResourceTypes, kind)
}

// tracker collects, across concurrent calls, which were denied and which
// failed, to grade the use: ok, needs_permission (with what), or error.
type tracker struct {
	mu        sync.Mutex
	calls     int
	succeeded bool
	missing   map[string]bool
	failed    map[string]bool
	errors    []string
	fatal     error
	fatalPerm bool
	// wrongAccount: it signed in to another account than the connection's.
	wrongAccount error
	// reads are the scopes listed completely; capped: the listing stopped
	// at a limit.
	reads  []Read
	capped bool
	// blocked: regions an Organization's policy keeps the account out of.
	blocked  map[string]bool
	accounts coveredAccounts
}

func newTracker() *tracker {
	return &tracker{missing: map[string]bool{}, failed: map[string]bool{}, blocked: map[string]bool{}}
}

// call records one API call: denied adds action to the missing ones.
func (t *tracker) call(action string, err error, denied bool) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	if err != nil {
		t.failed[action] = true
	} else {
		t.succeeded = true
	}
	switch {
	case err == nil:
		return true
	case denied:
		t.missing[action] = true
	case len(t.errors) < 20:
		t.errors = append(t.errors, fmt.Sprintf("%s: %v", action, err))
	}
	return false
}

// fail ends the scan: signing in or listing accounts didn't work.
func (t *tracker) fail(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal == nil {
		t.fatal = err
	}
}

// failPermission is fail for a denial (e.g. the role doesn't trust the probe).
func (t *tracker) failPermission(err error, missing ...string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal == nil {
		t.fatal, t.fatalPerm = err, true
		for _, action := range missing {
			t.missing[action] = true
		}
	}
}

// result grades the use. A connection that reads another account than it
// says still sends what it finds, but as an error.
func (t *tracker) result() spec.UseResult {
	use := t.callsResult()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fatal == nil && t.wrongAccount != nil {
		use.State, use.Message = spec.UseError, t.wrongAccount.Error()
	}
	return use
}

func (t *tracker) callsResult() spec.UseResult {
	t.mu.Lock()
	defer t.mu.Unlock()
	missing := make([]string, 0, len(t.missing))
	for action := range t.missing {
		missing = append(missing, action)
	}
	sort.Strings(missing)
	switch {
	case t.fatal != nil && t.fatalPerm:
		return spec.UseResult{State: spec.UseNeedsPermission, Message: t.fatal.Error(), Missing: missing}
	case t.fatal != nil:
		return spec.UseResult{State: spec.UseError, Message: t.fatal.Error()}
	case len(missing) > 0:
		return spec.UseResult{
			State: spec.UseNeedsPermission, Missing: missing,
			Message: "some calls were denied; everything else was scanned",
		}
	case len(t.errors) > 0 && len(t.errors) == t.calls:
		return spec.UseResult{State: spec.UseError, Message: t.errors[0]}
	case len(t.errors) > 0:
		return spec.UseResult{
			State: spec.UseOK, Message: fmt.Sprintf("not everything could be read: %d errors", len(t.errors)),
		}
	default:
		return spec.UseResult{State: spec.UseOK}
	}
}

// answered: some call worked.
func (t *tracker) answered() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.succeeded
}

// incomplete: something the connection covers wasn't read.
func (t *tracker) incomplete() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fatal != nil || t.capped || len(t.failed) > 0
}

// failedAny: some call of these actions failed, so what they list is
// incomplete.
func (t *tracker) failedAny(actions ...string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, action := range actions {
		if t.failed[action] {
			return true
		}
	}
	return false
}

// merge adds a sub-scan's calls to t.
func (t *tracker) merge(sub *tracker) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls += sub.calls
	t.succeeded = t.succeeded || sub.succeeded
	for action := range sub.missing {
		t.missing[action] = true
	}
	for action := range sub.failed {
		t.failed[action] = true
	}
	for region := range sub.blocked {
		t.blocked[region] = true
	}
	for _, message := range sub.errors {
		if len(t.errors) < 20 {
			t.errors = append(t.errors, message)
		}
	}
}

func (t *tracker) errorList() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string{}, t.errors...)
}

// inParallel runs work for each item, at most limit at once.
func inParallel[T any](items []T, limit int, work func(T)) {
	slots := make(chan struct{}, limit)
	var group sync.WaitGroup
	for _, item := range items {
		group.Add(1)
		slots <- struct{}{}
		go func() {
			defer group.Done()
			defer func() { <-slots }()
			work(item)
		}()
	}
	group.Wait()
}
