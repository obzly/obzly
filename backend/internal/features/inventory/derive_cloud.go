package inventory

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	metrics_core "obzly/internal/features/metrics/core"
)

// cloudResourceMetric is what a probe's cloud scan sends per resource
// (internal/cloud/discovery): value 1, its identity and attributes as labels.
const cloudResourceMetric = "cloud_resource_info"

// cloudNotReportingAfter: a resource only the cloud reports is missing
// after three of its connection's health scans (cloud_refresh_seconds;
// every 15 minutes by default), and never sooner than this.
const cloudNotReportingAfter = 50 * time.Minute

// attributeCloudLastSeen is when the cloud last listed a machine whose
// agent went silent; its last seen stays the agent's.
const attributeCloudLastSeen = "cloud_last_seen"

// cloudKinds maps resource types without an agent counterpart to a kind
// and the subtype shown with it.
var cloudKinds = map[string]struct{ kind, subtype string }{
	"aws_load_balancer":         {KindLoadBalancer, "Elastic Load Balancer"},
	"aws_rds_instance":          {KindDatabase, "RDS"},
	"aws_s3_bucket":             {KindBucket, "S3 bucket"},
	"aws_lambda_function":       {KindFunction, "Lambda"},
	"aws_autoscaling_group":     {KindScalingGroup, "Auto Scaling group"},
	"azure_load_balancer":       {KindLoadBalancer, "Azure Load Balancer"},
	"azure_application_gateway": {KindLoadBalancer, "Application Gateway"},
	"azure_sql_database":        {KindDatabase, "Azure SQL"},
	"azure_postgresql_server":   {KindDatabase, "PostgreSQL flexible server"},
	"azure_storage_account":     {KindBucket, "Storage account"},
	"azure_function_app":        {KindFunction, "Function app"},
	"azure_vm_scale_set":        {KindScalingGroup, "VM scale set"},
}

// Cloud states meaning a resource is deliberately not running.
var cloudStopped = map[string]bool{
	"stopped": true, "stopping": true, "shutting-down": true, "terminated": true, "deallocated": true,
	"deallocating": true, "paused": true,
}

// Cloud states meaning all is well; anything in none of these lists is
// worth a look.
var cloudFine = map[string]bool{
	"": true, "running": true, "available": true, "active": true, "online": true, "ready": true,
	"succeeded": true, "provisioning": true,
}

// Cloud states of routine work (a backup window, a resize, an upgrade): the
// resource is healthy, with a note. So is any "configuring-..." state.
var cloudWorking = map[string]bool{
	"backing-up": true, "converting-to-vpc": true, "copying": true, "creating": true, "delete-precheck": true,
	"deleting": true, "maintenance": true, "modifying": true, "moving-to-vpc": true, "pausing": true,
	"pending": true, "rebooting": true, "renaming": true, "resetting-master-credentials": true, "restarting": true,
	"restoring": true, "resuming": true, "scaling": true, "starting": true, "storage-config-upgrade": true,
	"storage-initialization": true, "storage-optimization": true, "updating": true, "upgrading": true,
}

// Cloud states in which a resource can't do its work. So is any
// "incompatible-..." state, and AWS' "failed": on Azure that is the last
// change to the resource, which may still work.
var cloudFailed = map[string]bool{
	"inaccessible": true, "inaccessible-encryption-credentials": true,
	"inaccessible-encryption-credentials-recoverable": true, "restore-error": true, "storage-full": true,
}

// Load balancer target states that say nothing is wrong: targets on their
// way in or out, not in use, or without health checks (AWS' "unavailable",
// the default for Lambda targets).
var targetsNotFailing = map[string]bool{
	"healthy": true, "initial": true, "draining": true, "unused": true, "unavailable": true,
}

// addCloud merges the cloud's resources: a VM joins the agent host with
// its instance ID, also one whose agent went silent, a managed cluster the
// cluster of its name (cloudClusterKeys), the rest are assets of their own.
func (o *observation) addCloud(series []metrics_core.SeriesLifetimeDTO, targets []sample) {
	hostsByID := map[string]*Asset{}
	for _, a := range o.assets {
		id := a.Attributes["host_id"]
		if id == "" || (a.Kind != KindHost && a.Kind != KindNode) {
			continue
		}
		// A renamed machine has two for a while: the cloud's is the one that
		// reports now.
		if other := hostsByID[id]; other == nil || a.LastSeen.After(other.LastSeen) ||
			a.LastSeen.Equal(other.LastSeen) && a.Key < other.Key {
			hostsByID[id] = a
		}
	}
	silent := map[string]*Asset{}
	for key, a := range o.stored {
		id := a.Attributes["host_id"]
		// A terminated one left its cluster, so its machine is on its own now.
		if id == "" || (a.Kind != KindHost && a.Kind != KindNode) || cloudOnly(a) || a.State == StateTerminated ||
			o.assets[key] != nil {
			continue
		}
		if other := silent[id]; other == nil || a.LastSeen.After(other.LastSeen) {
			silent[id] = a
		}
	}
	targetCounts := map[string]map[string]float64{}
	for _, t := range targets {
		id := t.labels["cloud_resource_id"]
		if targetCounts[id] == nil {
			targetCounts[id] = map[string]float64{}
		}
		// Two connections listing one load balancer count its targets once.
		targetCounts[id][t.labels["health"]] = max(targetCounts[id][t.labels["health"]], t.value)
	}
	// Oldest first, so the latest series' state and labels win.
	slices.SortStableFunc(
		series,
		func(a, b metrics_core.SeriesLifetimeDTO) int { return a.LastSeen.Compare(b.LastSeen) },
	)
	clusterKeys := o.cloudClusterKeys(series)
	for _, s := range series {
		l := s.Labels
		typ, id, name := l["cloud_resource_type"], l["cloud_resource_id"], firstNonEmpty(
			l["cloud_resource_name"],
			l["cloud_resource_id"],
		)
		if typ == "" || id == "" {
			continue
		}
		switch typ {
		case "aws_ec2_instance", "azure_virtual_machine":
			host, ok := hostsByID[l["host_id"]]
			if stored := silent[l["host_id"]]; !ok && stored != nil {
				copied := *stored
				copied.Metrics, copied.Attributes = Metrics{}, maps.Clone(stored.Attributes)
				copied.Sources = slices.Clone(stored.Sources)
				host, ok = &copied, true
				hostsByID[l["host_id"]], o.assets[copied.Key] = host, host
			}
			if ok {
				o.joinCloud(host, s)
				continue
			}
			host = o.ensureFrom(s, cloudHostKey(id), KindHost, name, "cloud")
			host.Subtype = map[string]string{"aws_ec2_instance": "EC2 instance", "azure_virtual_machine": "Azure VM"}[typ]
			copyCloudLabels(host, l)
		case "aws_eks_cluster", "azure_aks_cluster":
			clusterName := cloudClusterName(l)
			key := clusterKeys[cloudClusterID(l)]
			if cluster, ok := o.assets[key]; ok && !cloudOnly(cluster) {
				o.joinCloud(cluster, s)
				continue
			}
			cluster := o.ensureFrom(s, key, KindCluster, clusterName, "cloud")
			cluster.Cluster = clusterName
			copyCloudLabels(cluster, l)
		default:
			kind, ok := cloudKinds[typ]
			if !ok {
				continue
			}
			asset := o.ensureFrom(s, "cloud:"+typ+"/"+id, kind.kind, name, "cloud")
			asset.Subtype = kind.subtype
			if lbType := l["lb_type"]; lbType != "" && typ == "aws_load_balancer" {
				asset.Subtype = map[string]string{
					"application": "Application Load Balancer", "network": "Network Load Balancer",
					"gateway": "Gateway Load Balancer",
				}[lbType]
			}
			copyCloudLabels(asset, l)
			if counts, ok := targetCounts[id]; ok {
				unhealthy, total := 0.0, 0.0
				for state, count := range counts {
					total += count
					if !targetsNotFailing[state] {
						unhealthy += count
					}
				}
				// Targets without health checks take traffic like healthy ones.
				asset.Attributes["targets_healthy"] = strconv.Itoa(int(counts["healthy"] + counts["unavailable"]))
				asset.Attributes["targets_unhealthy"] = strconv.Itoa(int(unhealthy))
				asset.Attributes["targets_total"] = strconv.Itoa(int(total))
			}
		}
	}
}

// joinCloud merges the cloud's series of a machine or cluster into the
// asset its agent reports. Its last seen stays the agent's; once the agent
// is silent, the asset also keeps when the cloud last listed it.
func (o *observation) joinCloud(a *Asset, s metrics_core.SeriesLifetimeDTO) {
	addSource(a, "cloud")
	copyCloudLabels(a, s.Labels)
	a.cloudSeen = latest(a.cloudSeen, s.LastSeen)
	if (a.Kind == KindHost || a.Kind == KindNode) && o.now.Sub(a.LastSeen) >= notReportingAfter {
		a.Attributes[attributeCloudLastSeen] = a.cloudSeen.UTC().Format(time.RFC3339)
	}
}

// cloudClusterKeys is each managed cluster's key by cloudClusterID. A
// cluster's key is its name, which its agent's data has too. When clusters
// of several accounts or regions share a name, one keeps the name's key:
// the agent's or stored cluster of that account and region, else the
// oldest. The others get cluster:cloud/<id>, kept from then on.
func (o *observation) cloudClusterKeys(series []metrics_core.SeriesLifetimeDTO) map[string]string {
	type cluster struct {
		id     string
		labels map[string]string
		first  time.Time
	}
	byName := map[string][]*cluster{}
	for _, s := range series {
		if t := s.Labels["cloud_resource_type"]; t != "aws_eks_cluster" && t != "azure_aks_cluster" {
			continue
		}
		name, id := cloudClusterName(s.Labels), cloudClusterID(s.Labels)
		i := slices.IndexFunc(byName[name], func(c *cluster) bool { return c.id == id })
		if i < 0 {
			byName[name] = append(byName[name], &cluster{id, s.Labels, s.FirstSeen})
		} else if s.FirstSeen.Before(byName[name][i].first) {
			byName[name][i].first = s.FirstSeen
		}
	}
	keys := map[string]string{}
	for name, clusters := range byName {
		agent, stored := o.assets[clusterKey(name)], o.stored[clusterKey(name)]
		holder := agent
		if holder == nil {
			holder = stored
		}
		rank := func(c *cluster) int {
			switch {
			case stored != nil && cloudClusterID(stored.Attributes) == c.id:
				return 0
			case o.stored[cloudClusterKey(c.id)] == nil:
				return 1
			default:
				return 2
			}
		}
		slices.SortFunc(clusters, func(a, b *cluster) int {
			return cmp.Or(cmp.Compare(rank(a), rank(b)), a.first.Compare(b.first), strings.Compare(a.id, b.id))
		})
		taken := false
		for _, c := range clusters {
			keys[c.id] = cloudClusterKey(c.id)
			// One with a key of its own only leaves it to join its agent.
			if !taken && (holder == nil || samePlace(holder.Attributes, c.labels)) && (rank(c) < 2 || agent != nil) {
				keys[c.id], taken = clusterKey(name), true
			}
		}
	}
	return keys
}

// cloudAssetsJoined maps the keys of stored assets only the cloud listed to
// the asset an agent now reports for the same machine or cluster.
func cloudAssetsJoined(observed map[string]*Asset, previous map[string]Asset) map[string]string {
	joined := map[string]string{}
	for key, a := range observed {
		if !slices.Contains(a.Sources, "cloud") {
			continue
		}
		var own string
		switch a.Kind {
		case KindHost, KindNode:
			own = cloudHostKey(a.Attributes["cloud_resource_id"])
		case KindCluster:
			own = cloudClusterKey(cloudClusterID(a.Attributes))
		default:
			continue
		}
		if _, ok := previous[own]; ok && own != key && observed[own] == nil {
			joined[own] = key
		}
	}
	return joined
}

// copyCloudLabels takes the cloud's identity and attributes, without
// overwriting what an agent reports. Health comes only from the latest
// series: a resource without status checks now has none.
func copyCloudLabels(a *Asset, labels map[string]string) {
	delete(a.Attributes, "cloud_health")
	for key, value := range labels {
		if value == "" {
			continue
		}
		if _, taken := a.Attributes[key]; taken && !strings.HasPrefix(key, "cloud_") {
			continue
		}
		if len(a.Attributes) >= maxAttributes && a.Attributes[key] == "" {
			continue
		}
		a.Attributes[key] = value
	}
}

// assessSilentAgent is the health of a machine whose agent sends nothing
// while the cloud still lists it: missing for a day as any host is, then
// unknown, as it would never be terminated.
func assessSilentAgent(a *Asset, minutes int, add func(health, format string, args ...any)) {
	state := a.Attributes["cloud_resource_state"]
	switch {
	case cloudStopped[state]:
		add(HealthInactive, "%s in %s", strings.ToUpper(state[:1])+state[1:], cloudProvider(a))
	case minutes >= int(assetGoneAfter.Minutes()):
		add(HealthUnknown, "No data from its agent since %s; %s still lists it",
			a.LastSeen.Format("2006-01-02 15:04 UTC"), cloudProvider(a))
	default:
		add(HealthCritical, "No data for %d min; %s still lists it", minutes, cloudProvider(a))
	}
}

// assessCloud adds reasons from what the cloud says; true when the
// resource is stopped, so its other values don't matter.
func assessCloud(a *Asset, add func(health, format string, args ...any)) bool {
	state, ok := a.Attributes["cloud_resource_state"]
	if !ok {
		return false
	}
	provider := cloudProvider(a)
	if cloudStopped[state] {
		add(HealthInactive, "%s in %s", strings.ToUpper(state[:1])+state[1:], provider)
		return true
	}
	switch {
	case cloudFine[state]:
	case cloudWorking[state], strings.HasPrefix(state, "configuring-"):
		add(HealthHealthy, "%s reports %q", provider, state)
	case cloudFailed[state], strings.HasPrefix(state, "incompatible-"),
		state == "failed" && a.Attributes["cloud_provider"] == "aws":
		add(HealthCritical, "%s reports %q", provider, state)
	default:
		add(HealthWarning, "%s reports %q", provider, state)
	}
	switch a.Attributes["cloud_health"] {
	case "unhealthy":
		add(HealthCritical, "%s reports it unhealthy (failed status checks or unavailable)", provider)
	case "degraded":
		add(HealthWarning, "%s reports it degraded", provider)
	case "unknown":
		// Azure's just means it has no recent signal.
		if a.Kind == KindLoadBalancer && a.Attributes["cloud_provider"] == "aws" {
			add(HealthUnknown, "Its targets' health couldn't be read from %s", provider)
		}
	}
	if total, err := strconv.Atoi(a.Attributes["targets_total"]); err == nil && total > 0 {
		healthy, _ := strconv.Atoi(a.Attributes["targets_healthy"])
		unhealthy, err := strconv.Atoi(a.Attributes["targets_unhealthy"])
		if err != nil {
			// Stored before v1.3.11, until its next scan.
			unhealthy = total - healthy
		}
		switch {
		case unhealthy > 0 && healthy == 0:
			add(HealthCritical, "No healthy targets (%d registered)", total)
		case unhealthy > 0:
			add(HealthWarning, "%d of %d targets unhealthy", unhealthy, total)
		}
	}
	if desired, err := strconv.Atoi(a.Attributes["desired"]); err == nil && a.Kind == KindScalingGroup {
		if healthy, err := strconv.Atoi(a.Attributes["healthy"]); err == nil && healthy < desired {
			add(HealthWarning, "%d of %d desired instances healthy", healthy, desired)
		}
	}
	return false
}

func cloudProvider(a *Asset) string {
	return firstNonEmpty(map[string]string{"aws": "AWS", "azure": "Azure"}[a.Attributes["cloud_provider"]], "The cloud")
}

func cloudHostKey(id string) string { return hostKey("cloud/" + id) }

func cloudClusterKey(id string) string { return clusterKey("cloud/" + id) }

func cloudClusterName(l map[string]string) string {
	return firstNonEmpty(l["k8s_cluster_name"], l["cloud_resource_name"], l["cloud_resource_id"])
}

// cloudClusterID tells managed clusters of one name apart. An EKS cluster's
// name is unique in its account and region (its ARN is missing when the
// probe couldn't describe it); an AKS cluster's is not in its subscription.
func cloudClusterID(l map[string]string) string {
	if l["cloud_provider"] == "aws" {
		return l["cloud_account_id"] + "/" + l["cloud_region"] + "/" + cloudClusterName(l)
	}
	return l["cloud_resource_id"]
}

// samePlace: nothing says a and b are in different clouds, accounts or
// regions.
func samePlace(a, b map[string]string) bool {
	for _, key := range []string{"cloud_provider", "cloud_account_id", "cloud_region"} {
		if a[key] != "" && b[key] != "" && !strings.EqualFold(a[key], b[key]) {
			return false
		}
	}
	return true
}

// cloudScope is the cloud account and region a resource was listed in.
func cloudScope(a *Asset) string {
	return "cloud:" + a.Attributes["cloud_provider"] + "/" + a.Attributes["cloud_account_id"] + "/" +
		a.Attributes["cloud_region"]
}

// cloudOnly: only a cloud scan reports it, so it's seen every scan, not
// every minute.
func cloudOnly(a *Asset) bool {
	return len(a.Sources) == 1 && a.Sources[0] == "cloud"
}

// cloudStaleAfter is how long a cloud-only asset can go unseen before it's
// not reporting: three of its connection's refreshes and a little slack.
func cloudStaleAfter(a *Asset) time.Duration {
	refresh, err := strconv.Atoi(a.Attributes["cloud_refresh_seconds"])
	if err != nil || refresh <= 0 {
		return cloudNotReportingAfter
	}
	return max(cloudNotReportingAfter, 3*time.Duration(refresh)*time.Second+5*time.Minute)
}
