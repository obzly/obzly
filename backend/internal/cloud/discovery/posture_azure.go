package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"obzly/internal/posture/baseline"
	"obzly/internal/synthetics/spec"
)

// Defender for Cloud's assessments: its recommendations per resource, under the Microsoft cloud
// security benchmark it assesses by default. This one counts them per recommendation.
const azureAssessedQuery = `securityresources
| where type == 'microsoft.security/assessments'
| extend code = tostring(properties.status.code)
| where code in~ ('Healthy', 'Unhealthy')
| summarize unhealthy = countif(code =~ 'Unhealthy') by assessment = name`

// azureUnhealthyQuery has a row per failing resource. Resource Graph only pages a query whose
// result has the id column. Resources outside Azure (AWS, GCP, on-premises) have no
// resourceDetails.Id: they're named by AzureResourceId, else by the assessment's own ID.
const azureUnhealthyQuery = `securityresources
| where type == 'microsoft.security/assessments'
| where tostring(properties.status.code) =~ 'Unhealthy'
| order by id asc
| project id, assessment = name,
  resourceId = tolower(coalesce(tostring(properties.resourceDetails.Id),
    tostring(properties.resourceDetails.AzureResourceId),
    tostring(split(tolower(id), '/providers/microsoft.security/assessments/')[0]))),
  title = tostring(properties.displayName),
  severity = tolower(tostring(properties.metadata.severity)),
  portal = tostring(properties.links.azurePortal),
  cause = tostring(properties.status.cause)`

const azureSubscriptionsQuery = `resourcecontainers
| where type == 'microsoft.resources/subscriptions'
| project id, subscriptionId, name`

const azurePostureResourcesQuery = `resources
| where type in~ ('microsoft.storage/storageaccounts', 'microsoft.network/networksecuritygroups',
  'microsoft.keyvault/vaults', 'microsoft.sql/servers')
| project id = tolower(id), name, type = tolower(type), location, subscriptionId, resourceGroup, properties`

var (
	azureFactTypes = map[string]string{
		"microsoft.storage/storageaccounts":       "azure_storage_account",
		"microsoft.network/networksecuritygroups": "azure_network_security_group",
		"microsoft.keyvault/vaults":               "azure_key_vault",
		"microsoft.sql/servers":                   "azure_sql_server",
	}
	azureNativeStandards = []string{"mcsb"}
	// Sources an NSG rule treats as the whole internet.
	azureWorldSources = []string{"*", "internet", "any", "0.0.0.0/0", "::/0"}
)

type azureAssessedRow struct {
	Assessment string `json:"assessment"`
	Unhealthy  int    `json:"unhealthy"`
}

type azureUnhealthyRow struct {
	Assessment string `json:"assessment"`
	ResourceID string `json:"resourceId"`
	Title      string `json:"title"`
	Severity   string `json:"severity"`
	Portal     string `json:"portal"`
	Cause      string `json:"cause"`
}

type azureSubscriptionRow struct {
	SubscriptionID string `json:"subscriptionId"`
	Name           string `json:"name"`
}

type azurePostureRow struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Type           string          `json:"type"`
	Location       string          `json:"location"`
	SubscriptionID string          `json:"subscriptionId"`
	ResourceGroup  string          `json:"resourceGroup"`
	Properties     json.RawMessage `json:"properties"`
}

// collectAzurePosture: Defender for Cloud per subscription where it has assessments, the
// baseline for the rest. Azure's scopes are whole subscriptions (region "global").
func collectAzurePosture(
	ctx context.Context,
	connection spec.CloudConnection,
	options Options,
	t *tracker,
	c *postureCollector,
	source string,
) {
	token, err := azureToken(ctx, connection, options, options.HTTP)
	if err != nil {
		t.fail(fmt.Errorf("couldn't sign in to Microsoft Entra: %w", err))
		return
	}
	subscriptions := []string{connection.ScopeID}
	if connection.Scope == "management_group" {
		listed, ok := azureSubscriptions(ctx, connection, options, token, t)
		if !ok {
			return
		}
		subscriptions = listed
	}
	// Resource Graph leaves out a subscription the identity lost access to without an error, so a
	// management group's list doesn't say which ones are gone.
	t.listed(subscriptions, connection.Scope != "management_group")
	if options.Sample {
		subscriptions = subscriptions[:min(len(subscriptions), 1)]
	}

	needBaseline := subscriptions
	var recheck []string
	if source != spec.PostureSourceBaseline {
		needBaseline = nil
		var mu sync.Mutex
		inParallel(subscriptions, maxRegionsInParallel, func(subscription string) {
			runs, findings, problem := azureAssessments(ctx, connection, options, token, subscription, t)
			if problem == nil {
				c.add(runs, findings)
				c.cover(subscription, spec.GlobalRegion, spec.PostureSourceNative)
				if source == spec.PostureSourceAuto && !options.Sample {
					mu.Lock()
					defer mu.Unlock()
					recheck = append(recheck, subscription)
				}
				return
			}
			c.add(unreadRuns(subscription, spec.GlobalRegion, spec.PostureSourceNative, azureNativeStandards,
				*problem), nil)
			if source == spec.PostureSourceNative {
				c.cover(subscription, spec.GlobalRegion, "")
				return
			}
			mu.Lock()
			defer mu.Unlock()
			needBaseline = append(needBaseline, subscription)
		})
	}
	if len(needBaseline) == 0 && len(recheck) == 0 {
		return
	}
	if len(needBaseline) == 0 {
		// Defender covers everything: a failed read here is no problem of the connection.
		t = newTracker()
	}
	rows, ok := azureGraph[azurePostureRow](ctx, connection, options, token, azurePostureResourcesQuery,
		maxAzureResources, t)
	var problem *postureProblem
	switch {
	case !ok:
		problem = &postureProblem{result: spec.PostureRunError, reason: "Resource Graph query failed"}
	case len(rows) >= maxAzureResources:
		problem = &postureProblem{result: spec.PostureRunError,
			reason: fmt.Sprintf("more than %d resources, only part of them read", maxAzureResources)}
	}
	facts := map[string][]baseline.Fact{}
	for _, row := range rows {
		if fact, ok := azureFact(row); ok {
			facts[row.SubscriptionID] = append(facts[row.SubscriptionID], fact)
		}
	}
	types := make([]string, 0, len(azureFactTypes))
	for _, kind := range azureFactTypes {
		types = append(types, kind)
	}
	slices.Sort(types)
	// What isn't found passes, and closes its open findings, only where the identity could see it.
	unreadable := map[string]azureUnread{}
	if problem == nil {
		unreadable = azureUnreadable(ctx, options, token,
			azureEach(slices.Concat(needBaseline, recheck), slices.Sorted(maps.Keys(azureFactTypes))))
	}
	for _, subscription := range needBaseline {
		problem := problem
		if err := unreadable[subscription].err; err != nil {
			t.azureAccess(err)
			problem = &postureProblem{result: spec.PostureRunError, reason: firstLine(err.Error())}
			if errors.Is(err, errAzureReaderMissing) {
				problem = &postureProblem{result: spec.PostureRunNeedsPermission, reason: azureReaderMissing}
			}
		}
		runs, findings := baselineScope(spec.ProviderAzure, subscription, spec.GlobalRegion, types,
			facts[subscription], problem)
		c.add(runs, findings)
		c.cover(subscription, spec.GlobalRegion, spec.PostureSourceBaseline)
	}
	// Defender names its controls differently, so it says nothing about what the baseline found before
	// it was on: that is looked at again.
	if problem != nil || ctx.Err() != nil {
		return
	}
	for _, subscription := range recheck {
		if unreadable[subscription].err == nil {
			runs, findings := baselineScope(spec.ProviderAzure, subscription, spec.GlobalRegion, types,
				facts[subscription], nil)
			c.recheck(runs, findings)
		}
	}
}

// azureAssessments reads one subscription's Defender assessments; Resource Graph only shows them
// with Security Reader, so a denial needs that role. Per subscription, so a large one doesn't
// use up the others' share.
func azureAssessments(
	ctx context.Context, connection spec.CloudConnection, options Options, token, subscription string, t *tracker,
) ([]spec.PostureRun, []spec.PostureFinding, *postureProblem) {
	connection.Scope, connection.ScopeID = "subscription", subscription
	sub := newTracker()
	assessed, ok := azureGraph[azureAssessedRow](ctx, connection, options, token, azureAssessedQuery,
		maxAzureResources, sub)
	if ok && len(assessed) == 0 {
		return nil, nil, &postureProblem{result: spec.PostureRunNotEnabled,
			reason: "Defender for Cloud has no assessments for this subscription"}
	}
	var unhealthy []azureUnhealthyRow
	if ok && slices.ContainsFunc(assessed, func(row azureAssessedRow) bool { return row.Unhealthy > 0 }) {
		unhealthy, ok = azureGraph[azureUnhealthyRow](ctx, connection, options, token, azureUnhealthyQuery,
			postureMaxFindings, sub)
	}
	if ok {
		runs, findings := azureAssessmentResults(subscription, assessed, unhealthy)
		return runs, findings, nil
	}
	use := sub.result()
	if use.State == spec.UseNeedsPermission {
		t.failPermission(errors.New("the Defender for Cloud assessments aren't readable"), "Security Reader role")
		return nil, nil, &postureProblem{result: spec.PostureRunNeedsPermission, reason: "Security Reader role missing"}
	}
	t.merge(sub)
	return nil, nil, &postureProblem{result: spec.PostureRunError, reason: firstLine(use.Message)}
}

// azureAssessmentResults: one run under MCSB per subscription; each unhealthy assessment of a
// resource is a finding, with the assessment as its control.
func azureAssessmentResults(
	subscription string, assessed []azureAssessedRow, unhealthy []azureUnhealthyRow,
) ([]spec.PostureRun, []spec.PostureFinding) {
	passed, failed := map[string]bool{}, map[string]bool{}
	for _, row := range assessed {
		if row.Unhealthy > 0 {
			failed[row.Assessment] = true
		} else {
			passed[row.Assessment] = true
		}
	}
	findings := make([]spec.PostureFinding, 0, len(unhealthy))
	for _, row := range unhealthy {
		failed[row.Assessment] = true
		if row.ResourceID == "" {
			continue
		}
		evidence := map[string]string{}
		if row.Cause != "" {
			evidence["status_reason"] = row.Cause
		}
		if group := resourceGroupOf(row.ResourceID); group != "" {
			evidence["resourceGroup"] = group
		}
		findings = append(findings, spec.PostureFinding{
			Source: spec.PostureSourceNative, Account: subscription, Region: spec.GlobalRegion,
			Control: row.Assessment, Title: row.Title, Severity: azureSeverity(row.Severity),
			ResourceKey: row.ResourceID, Standards: []spec.StandardRef{{Standard: "mcsb", Control: row.Assessment}},
			Evidence: evidence, RemediationURL: portalURL(row.Portal),
		})
	}
	run := spec.PostureRun{Account: subscription, Region: spec.GlobalRegion, Standard: "mcsb",
		Source: spec.PostureSourceNative, Result: spec.PostureRunOK}
	if len(unhealthy) >= postureMaxFindings {
		run.Result = spec.PostureRunError
		run.Reason = fmt.Sprintf("more than %d unhealthy assessments, only part of them read", postureMaxFindings)
	}
	run.Passed, run.Failed = controlLists(passed, failed)
	return []spec.PostureRun{run}, findings
}

// azureFact turns a resource's properties into the fields the Azure checks read. Defaults follow
// Azure's own: a property that isn't set is the less safe setting where Azure treats it so.
func azureFact(row azurePostureRow) (baseline.Fact, bool) {
	kind, ok := azureFactTypes[row.Type]
	if !ok {
		return baseline.Fact{}, false
	}
	var properties map[string]any
	_ = json.Unmarshal(row.Properties, &properties)
	values := map[string]any{"name": row.Name, "resourceGroup": row.ResourceGroup, "location": row.Location}
	switch kind {
	case "azure_storage_account":
		values["https_only"] = boolProperty(properties, "supportsHttpsTrafficOnly", true)
		values["min_tls"] = stringProperty(properties, "minimumTlsVersion", "TLS1_0")
		values["allow_blob_public_access"] = boolProperty(properties, "allowBlobPublicAccess", true)
	case "azure_network_security_group":
		ports, all := nsgWorldPorts(properties)
		values["world_ports"], values["world_all_traffic"] = ports, all
	case "azure_key_vault":
		values["soft_delete"] = boolProperty(properties, "enableSoftDelete", true)
		values["purge_protection"] = boolProperty(properties, "enablePurgeProtection", false)
	case "azure_sql_server":
		values["public_network_access"] = stringProperty(properties, "publicNetworkAccess", "Enabled")
	}
	return baseline.Fact{Type: kind, Key: row.ID, Account: row.SubscriptionID, Region: spec.GlobalRegion,
		Values: values}, true
}

// nsgWorldPorts: the admin ports an NSG's inbound allow rules open to the internet, and whether
// one opens every port.
func nsgWorldPorts(properties map[string]any) ([]int, bool) {
	rules, _ := properties["securityRules"].([]any)
	ports := map[int]bool{}
	all := false
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		props, _ := rule["properties"].(map[string]any)
		if !strings.EqualFold(stringProperty(props, "direction", ""), "Inbound") ||
			!strings.EqualFold(stringProperty(props, "access", ""), "Allow") {
			continue
		}
		protocol := strings.ToLower(stringProperty(props, "protocol", "*"))
		if protocol != "*" && protocol != "tcp" {
			continue
		}
		sources := append([]string{stringProperty(props, "sourceAddressPrefix", "")},
			stringList(props["sourceAddressPrefixes"])...)
		world := slices.ContainsFunc(sources, func(source string) bool {
			return slices.Contains(azureWorldSources, strings.ToLower(source))
		})
		if !world {
			continue
		}
		ranges := append([]string{stringProperty(props, "destinationPortRange", "")},
			stringList(props["destinationPortRanges"])...)
		for _, portRange := range ranges {
			if portRange == "*" {
				all = true
				continue
			}
			from, to, ok := parsePortRange(portRange)
			if !ok {
				continue
			}
			for _, port := range portsOpen(from, to) {
				ports[port] = true
			}
		}
	}
	open := []int{}
	for _, port := range adminPorts {
		if ports[port] {
			open = append(open, port)
		}
	}
	return open, all
}

func parsePortRange(value string) (int, int, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, 0, false
	}
	low, high, isRange := strings.Cut(value, "-")
	from, err := strconv.Atoi(strings.TrimSpace(low))
	if err != nil {
		return 0, 0, false
	}
	if !isRange {
		return from, from, true
	}
	to, err := strconv.Atoi(strings.TrimSpace(high))
	return from, to, err == nil
}

func boolProperty(properties map[string]any, name string, fallback bool) bool {
	if value, ok := properties[name].(bool); ok {
		return value
	}
	return fallback
}

func stringProperty(properties map[string]any, name, fallback string) string {
	if value, ok := properties[name].(string); ok && value != "" {
		return value
	}
	return fallback
}

func stringList(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func azureSeverity(value string) string {
	switch value {
	case "high":
		return spec.SeverityHigh
	case "low":
		return spec.SeverityLow
	}
	return spec.SeverityMedium
}

func portalURL(link string) string {
	if link == "" || strings.HasPrefix(link, "http") {
		return link
	}
	return "https://" + link
}
