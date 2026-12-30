package discovery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudtrail"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/securityhub"
	shtypes "github.com/aws/aws-sdk-go-v2/service/securityhub/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"obzly/internal/posture/baseline"
	"obzly/internal/synthetics/spec"
)

// The Security Hub standards Obzly maps, by a part of their ARN or ID.
var securityHubStandards = map[string]string{
	"aws-foundational-security-best-practices": "aws-fsbp",
	"cis-aws-foundations-benchmark":            "cis-aws",
}

const awsListBuckets = "s3:ListAllMyBuckets"

var (
	awsRegionalFactTypes = []string{"aws_security_group", "aws_ebs_settings", "aws_rds_instance", "aws_ec2_instance"}
	awsAccountFactTypes  = []string{"aws_account", "aws_cloudtrail"}
	awsBucketFactTypes   = []string{"aws_s3_bucket"}
	awsNativeStandards   = []string{"aws-fsbp", "cis-aws"}
)

func collectAWSPosture(
	ctx context.Context,
	connection spec.CloudConnection,
	options Options,
	t *tracker,
	c *postureCollector,
	source string,
) {
	eachAWSAccount(ctx, connection, options, t, nil, func(ctx context.Context, account awsAccount) {
		regions, blocked, _ := awsAccountRegions(ctx, connection, account, t)
		for _, region := range blocked {
			// Replaces the runs of a refresh before the region was blocked, or before v1.3.11.
			problem := postureProblem{result: spec.PostureRunNotEnabled, reason: spec.PostureBlockedReason}
			if source != spec.PostureSourceBaseline {
				c.add(unreadRuns(account.id, region, spec.PostureSourceNative, awsNativeStandards, problem), nil)
			}
			if source != spec.PostureSourceNative {
				c.add(baselineScope(spec.ProviderAWS, account.id, region, awsRegionalFactTypes, nil, &problem))
			}
		}
		if options.Sample {
			regions = regions[:min(len(regions), sampleRegions)]
		}
		var mu sync.Mutex
		hubs := map[string]*securityHubRegion{}
		inParallel(regions, maxRegionsInParallel, func(region string) {
			if source != spec.PostureSourceBaseline {
				hub, problem := awsSecurityHub(ctx, account, region, options.Sample, t)
				if hub != nil {
					c.add(hub.runs(problem), hub.findings)
				}
				if problem == nil {
					c.cover(account.id, region, spec.PostureSourceNative)
					mu.Lock()
					hubs[region] = hub
					mu.Unlock()
					if source == spec.PostureSourceAuto && !options.Sample {
						recheckAWSRegion(ctx, account, hub, c)
					}
					return
				}
				if hub == nil {
					// Kept for Coverage: why this region falls back, or isn't covered.
					c.add(unreadRuns(account.id, region, spec.PostureSourceNative, awsNativeStandards, *problem), nil)
				}
				if source == spec.PostureSourceNative {
					c.cover(account.id, region, "")
					return
				}
			}
			facts, problem := awsRegionalFacts(ctx, account, region, t)
			runs, findings := baselineScope(spec.ProviderAWS, account.id, region, awsRegionalFactTypes, facts, problem)
			c.add(runs, findings)
			c.cover(account.id, region, spec.PostureSourceBaseline)
		})
		collectAWSGlobal(ctx, account, regions, options, t, c, source, hubs)
	})
}

// recheckAWSRegion looks again, next to Security Hub, at the baseline's controls it didn't evaluate:
// its default standard has none for a port open to the world, for example, so what the baseline
// found before Security Hub was on would stay open after it was fixed. A read that fails leaves
// those findings as they are and isn't the connection's problem.
func recheckAWSRegion(ctx context.Context, account awsAccount, hub *securityHubRegion, c *postureCollector) {
	if !notEvaluated(awsRegionalFactTypes, hub.controls) {
		return
	}
	facts, problem := awsRegionalFacts(ctx, account, hub.region, newTracker())
	if problem != nil || ctx.Err() != nil {
		return
	}
	runs, findings := baselineScope(spec.ProviderAWS, account.id, hub.region, awsRegionalFactTypes, facts, nil)
	c.recheck(runs, slices.DeleteFunc(findings, func(finding spec.PostureFinding) bool {
		return hub.controls[finding.Control] != nil
	}))
}

// notEvaluated: Security Hub left out a control the baseline checks on these resource types.
func notEvaluated(types []string, evaluated map[string]*securityHubControl) bool {
	for control := range baselineControls(spec.ProviderAWS, types) {
		if evaluated[control] == nil {
			return true
		}
	}
	return false
}

// securityHubRegion is what one region's Security Hub evaluated.
type securityHubRegion struct {
	account, region string
	enabled         map[string]bool
	findings        []spec.PostureFinding
	// controls: per control Obzly maps, whether something passed or failed. One whose findings
	// are all suppressed has neither, like Security Hub's "No data".
	controls map[string]*securityHubControl
	// capped: failed findings were left unread. passedCapped: only passed ones were.
	capped, passedCapped bool
}

type securityHubControl struct {
	refs           []spec.StandardRef
	passed, failed bool
}

// awsSecurityHub reads one region's Security Hub control findings, failed and passed, for the
// enabled standards Obzly maps. A problem says why the region isn't covered natively; what was
// read all the same comes with it.
func awsSecurityHub(
	ctx context.Context, account awsAccount, region string, sample bool, t *tracker,
) (*securityHubRegion, *postureProblem) {
	client := securityhub.NewFromConfig(awsRegionConfig(account, region))
	if _, err := client.DescribeHub(ctx, &securityhub.DescribeHubInput{}); err != nil {
		return nil, securityHubProblem("securityhub:DescribeHub", err, t)
	}
	hub := &securityHubRegion{account: account.id, region: region, enabled: map[string]bool{},
		controls: map[string]*securityHubControl{}}
	standards := securityhub.NewGetEnabledStandardsPaginator(client, &securityhub.GetEnabledStandardsInput{})
	for standards.HasMorePages() {
		page, err := standards.NextPage(ctx)
		if err != nil {
			return nil, securityHubProblem("securityhub:GetEnabledStandards", err, t)
		}
		for _, subscription := range page.StandardsSubscriptions {
			if subscription.StandardsStatus == shtypes.StandardsStatusReady {
				if id := mappedStandard(aws.ToString(subscription.StandardsArn)); id != "" {
					hub.enabled[id] = true
				}
			}
		}
	}
	if len(hub.enabled) == 0 {
		return nil, &postureProblem{result: spec.PostureRunNotEnabled,
			reason: "Security Hub has neither AWS Foundational Security Best Practices nor CIS enabled"}
	}
	// Failed ones first and on their own: they alone decide what opens and resolves, so any
	// number of passed ones can't push them past the limit.
	failedLimit, passedLimit := postureMaxFindings, postureMaxPassed
	if sample {
		failedLimit, passedLimit = 1, 1
	}
	var err error
	if hub.capped, err = hub.read(ctx, client, shtypes.ComplianceStatusFailed, failedLimit); err != nil {
		return nil, securityHubProblem("securityhub:GetFindings", err, t)
	}
	if hub.passedCapped, err = hub.read(ctx, client, shtypes.ComplianceStatusPassed, passedLimit); err != nil {
		return nil, securityHubProblem("securityhub:GetFindings", err, t)
	}
	if !hub.capped && !hub.passedCapped && !hub.evaluatedAny() {
		reason := "Security Hub is on but evaluated none of the checks the baseline has"
		if config := hub.controls["Config.1"]; config != nil && config.failed {
			reason += ": AWS Config isn't recording (Config.1 failed)"
		} else {
			reason += ": the standard was just turned on or AWS Config isn't recording"
		}
		return hub, &postureProblem{result: spec.PostureRunNotEnabled, reason: reason}
	}
	return hub, nil
}

// read adds the region's own findings with status, up to limit; it reports whether more were left.
// In an administrator account, or the home region of a finding aggregator, Security Hub returns
// other accounts' and regions' findings as well: those belong to the scopes that read them.
func (h *securityHubRegion) read(
	ctx context.Context, client *securityhub.Client, status shtypes.ComplianceStatus, limit int,
) (bool, error) {
	equals := func(value string) []shtypes.StringFilter {
		return []shtypes.StringFilter{{Value: aws.String(value), Comparison: shtypes.StringFilterComparisonEquals}}
	}
	pages := securityhub.NewGetFindingsPaginator(client, &securityhub.GetFindingsInput{
		MaxResults: aws.Int32(100),
		Filters: &shtypes.AwsSecurityFindingFilters{
			ProductName: equals("Security Hub"), RecordState: equals("ACTIVE"),
			ComplianceStatus: equals(string(status)), AwsAccountId: equals(h.account), Region: equals(h.region),
		},
	})
	for count := 0; pages.HasMorePages(); {
		if count >= limit {
			return true, nil
		}
		page, err := pages.NextPage(ctx)
		if err != nil {
			return false, err
		}
		count += len(page.Findings)
		for i := range page.Findings {
			if compliance := page.Findings[i].Compliance; compliance != nil && compliance.Status == status {
				h.add(&page.Findings[i])
			}
		}
	}
	return false, nil
}

func (h *securityHubRegion) add(finding *shtypes.AwsSecurityFinding) {
	compliance := finding.Compliance
	if aws.ToString(compliance.SecurityControlId) == "" ||
		orDefault(aws.ToString(finding.AwsAccountId), h.account) != h.account ||
		orDefault(aws.ToString(finding.Region), h.region) != h.region {
		return
	}
	control := aws.ToString(compliance.SecurityControlId)
	refs := securityHubRefs(control, compliance)
	isFailed := compliance.Status == shtypes.ComplianceStatusFailed
	// Security Hub leaves suppressed findings out of a control's status.
	suppressed := finding.Workflow != nil && finding.Workflow.Status == shtypes.WorkflowStatusSuppressed
	if enabled := slices.DeleteFunc(slices.Clone(refs), func(ref spec.StandardRef) bool {
		return !h.enabled[ref.Standard]
	}); len(enabled) > 0 {
		result := h.controls[control]
		if result == nil {
			result = &securityHubControl{}
			h.controls[control] = result
		}
		for _, ref := range enabled {
			if !slices.Contains(result.refs, ref) {
				result.refs = append(result.refs, ref)
			}
		}
		if !suppressed {
			result.failed = result.failed || isFailed
			result.passed = result.passed || !isFailed
		}
	}
	if !isFailed || len(finding.Resources) == 0 || aws.ToString(finding.Resources[0].Id) == "" {
		return
	}
	evidence := map[string]string{}
	if len(compliance.StatusReasons) > 0 {
		evidence["status_reason"] = aws.ToString(compliance.StatusReasons[0].Description)
	}
	mapped := spec.PostureFinding{
		Source: spec.PostureSourceNative, Account: h.account, Region: h.region, Control: control,
		Title:       aws.ToString(finding.Title),
		Severity:    strings.ToLower(string(severityLabel(finding.Severity))),
		ResourceKey: aws.ToString(finding.Resources[0].Id), ResourceType: aws.ToString(finding.Resources[0].Type),
		Standards: refs, Evidence: evidence, Suppressed: suppressed,
	}
	if finding.Remediation != nil && finding.Remediation.Recommendation != nil {
		mapped.RemediationURL = aws.ToString(finding.Remediation.Recommendation.Url)
	}
	h.findings = append(h.findings, mapped)
}

// runs is a run per enabled standard. They resolve nothing when failed findings were left unread.
func (h *securityHubRegion) runs(problem *postureProblem) []spec.PostureRun {
	template := spec.PostureRun{Account: h.account, Region: h.region, Source: spec.PostureSourceNative,
		Result: spec.PostureRunOK}
	switch {
	case problem != nil:
		template.Result, template.Reason = problem.result, problem.reason
	case h.capped:
		template.Result = spec.PostureRunError
		template.Reason = fmt.Sprintf("more than %d failed findings, only part of them read", postureMaxFindings)
	case h.passedCapped:
		template.Reason = fmt.Sprintf(
			"more than %d passed checks: the score counts the controls read",
			postureMaxPassed,
		)
	}
	return nativeRuns(template, h.enabled, h.controls)
}

// evaluatedAny: Security Hub has findings, suppressed or not, for any control the baseline checks.
// Having none means it evaluated nothing yet; having some, that the others were left out on purpose.
func (h *securityHubRegion) evaluatedAny() bool {
	for control := range baselineControls(spec.ProviderAWS,
		slices.Concat(awsRegionalFactTypes, awsAccountFactTypes, awsBucketFactTypes)) {
		if h.controls[control] != nil {
			return true
		}
	}
	return false
}

// nativeRuns fills template in for each enabled standard with the controls' results.
func nativeRuns(
	template spec.PostureRun, enabled map[string]bool, controls map[string]*securityHubControl,
) []spec.PostureRun {
	runs := make([]spec.PostureRun, 0, len(enabled))
	for _, standard := range awsNativeStandards {
		if !enabled[standard] {
			continue
		}
		passed, failed := map[string]bool{}, map[string]bool{}
		for _, control := range controls {
			for _, ref := range control.refs {
				if ref.Standard != standard {
					continue
				}
				if control.failed {
					failed[ref.Control] = true
				} else if control.passed {
					passed[ref.Control] = true
				}
			}
		}
		run := template
		run.Standard = standard
		run.Passed, run.Failed = controlLists(passed, failed)
		runs = append(runs, run)
	}
	return runs
}

// securityHubRefs: FSBP cites the control by its own ID; CIS by its number, in the related
// requirements ("CIS AWS Foundations Benchmark v3.0.0/2.1.4").
func securityHubRefs(control string, compliance *shtypes.Compliance) []spec.StandardRef {
	var refs []spec.StandardRef
	seen := map[string]bool{}
	for _, associated := range compliance.AssociatedStandards {
		standard := mappedStandard(aws.ToString(associated.StandardsId))
		if standard == "" || seen[standard] {
			continue
		}
		seen[standard] = true
		number := control
		if standard == "cis-aws" {
			for _, requirement := range compliance.RelatedRequirements {
				if strings.HasPrefix(requirement, "CIS AWS Foundations Benchmark") {
					number = requirement[strings.LastIndex(requirement, "/")+1:]
				}
			}
		}
		refs = append(refs, spec.StandardRef{Standard: standard, Control: number})
	}
	return refs
}

func mappedStandard(arn string) string {
	for part, id := range securityHubStandards {
		if strings.Contains(arn, part) {
			return id
		}
	}
	return ""
}

func severityLabel(severity *shtypes.Severity) shtypes.SeverityLabel {
	if severity == nil || severity.Label == "" {
		return shtypes.SeverityLabelMedium
	}
	return severity.Label
}

// securityHubProblem: not subscribed is "not enabled", a denial needs permission, and a failed
// call is recorded with the scan's errors.
func securityHubProblem(action string, err error, t *tracker) *postureProblem {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "InvalidAccessException", "ResourceNotFoundException":
			return &postureProblem{result: spec.PostureRunNotEnabled, reason: "Security Hub not enabled"}
		}
	}
	if isAWSDenied(err) {
		t.failPermission(fmt.Errorf("%s denied: %w", action, err), action)
		return &postureProblem{result: spec.PostureRunNeedsPermission, reason: action + " denied"}
	}
	t.call(action, err, false)
	return &postureProblem{result: spec.PostureRunError, reason: firstLine(err.Error())}
}

// awsRegionalFacts reads what the region's baseline checks need. A read that fails makes the
// region's runs not ok, so they resolve nothing, while what was read is still checked.
func awsRegionalFacts(
	ctx context.Context,
	account awsAccount,
	region string,
	t *tracker,
) ([]baseline.Fact, *postureProblem) {
	cfg := awsRegionConfig(account, region)
	client := ec2.NewFromConfig(cfg)
	var facts []baseline.Fact
	var problem *postureProblem
	read := func(action string, err error) bool {
		denied := isAWSDenied(err)
		if t.call(action, err, denied) {
			return true
		}
		if problem == nil {
			problem = &postureProblem{result: spec.PostureRunError, reason: action + " failed"}
			if denied {
				problem = &postureProblem{result: spec.PostureRunNeedsPermission, reason: action + " denied"}
			}
		}
		return false
	}
	fact := func(kind, key, name string, values map[string]any) {
		values["name"] = name
		facts = append(facts, baseline.Fact{Type: kind, Key: key, Account: account.id, Region: region, Values: values})
	}

	groups := ec2.NewDescribeSecurityGroupsPaginator(client, &ec2.DescribeSecurityGroupsInput{})
	for groups.HasMorePages() {
		page, err := groups.NextPage(ctx)
		if !read("ec2:DescribeSecurityGroups", err) {
			break
		}
		for _, group := range page.SecurityGroups {
			ports, all := securityGroupWorldPorts(group.IpPermissions)
			id := aws.ToString(group.GroupId)
			fact("aws_security_group", fmt.Sprintf("arn:aws:ec2:%s:%s:security-group/%s", region, account.id, id), id,
				map[string]any{"world_ports": ports, "world_all_traffic": all})
		}
	}
	if output, err := client.GetEbsEncryptionByDefault(ctx, &ec2.GetEbsEncryptionByDefaultInput{}); read(
		"ec2:GetEbsEncryptionByDefault", err) {
		fact("aws_ebs_settings", fmt.Sprintf("arn:aws:ec2:%s:%s:ebs-default-encryption", region, account.id), region,
			map[string]any{"default_encryption": aws.ToBool(output.EbsEncryptionByDefault)})
	}
	instances := ec2.NewDescribeInstancesPaginator(client, &ec2.DescribeInstancesInput{})
	for instances.HasMorePages() {
		page, err := instances.NextPage(ctx)
		if !read("ec2:DescribeInstances", err) {
			break
		}
		for _, reservation := range page.Reservations {
			for _, instance := range reservation.Instances {
				id := aws.ToString(instance.InstanceId)
				tokens, state := "optional", ""
				if instance.MetadataOptions != nil {
					tokens = string(instance.MetadataOptions.HttpTokens)
				}
				if instance.State != nil {
					state = string(instance.State.Name)
				}
				fact("aws_ec2_instance", fmt.Sprintf("arn:aws:ec2:%s:%s:instance/%s", region, account.id, id), id,
					map[string]any{"http_tokens": tokens, "state": state})
			}
		}
	}
	databases := rds.NewDescribeDBInstancesPaginator(rds.NewFromConfig(cfg), &rds.DescribeDBInstancesInput{})
	for databases.HasMorePages() {
		page, err := databases.NextPage(ctx)
		if !read("rds:DescribeDBInstances", err) {
			break
		}
		for _, db := range page.DBInstances {
			fact("aws_rds_instance", aws.ToString(db.DBInstanceArn), aws.ToString(db.DBInstanceIdentifier),
				map[string]any{"publicly_accessible": aws.ToBool(db.PubliclyAccessible),
					"storage_encrypted": aws.ToBool(db.StorageEncrypted)})
		}
	}
	return facts, problem
}

// collectAWSGlobal covers the account-wide controls (IAM, CloudTrail, S3): the baseline where no
// region has Security Hub, Security Hub otherwise. Findings the baseline opened before Security
// Hub was on have the "global" region, so the native regions' runs say nothing about them: a
// global native run lists the controls Security Hub evaluated for the whole account, and the
// baseline checks again what it didn't (see spec.PostureRun.KnownOnly).
func collectAWSGlobal(
	ctx context.Context,
	account awsAccount,
	regions []string,
	options Options,
	t *tracker,
	c *postureCollector,
	source string,
	hubs map[string]*securityHubRegion,
) {
	switch {
	case len(hubs) > 0:
		c.cover(account.id, spec.GlobalRegion, spec.PostureSourceNative)
	case source == spec.PostureSourceNative:
		c.cover(account.id, spec.GlobalRegion, "")
		return
	default:
		c.cover(account.id, spec.GlobalRegion, spec.PostureSourceBaseline)
	}
	// Next to Security Hub nothing here is needed for coverage, so a denied or failed read isn't
	// the connection's problem: it only leaves the older findings as they are.
	reads := newTracker()
	buckets := awsBuckets(ctx, account, reads)
	var bucketProblem *postureProblem
	if reads.failedAny(awsListBuckets) {
		bucketProblem = &postureProblem{result: spec.PostureRunError, reason: awsListBuckets + " failed"}
		if reads.result().State == spec.UseNeedsPermission {
			bucketProblem = &postureProblem{result: spec.PostureRunNeedsPermission, reason: awsListBuckets + " denied"}
		}
	}
	var partial []string
	reason := ""
	bucketControls := sortControls(slices.Collect(maps.Keys(baselineControls(spec.ProviderAWS, awsBucketFactTypes))))
	if options.Sample {
		buckets = buckets[:min(len(buckets), sampleBuckets)]
	}
	if len(buckets) > postureMaxBuckets {
		buckets = buckets[:postureMaxBuckets]
		partial = bucketControls
		reason = fmt.Sprintf("more than %d buckets, only the first %d read", postureMaxBuckets, postureMaxBuckets)
	}
	types := slices.Concat(awsAccountFactTypes, awsBucketFactTypes)
	pathStyle := options.AWSEndpoint != ""

	if len(hubs) == 0 {
		t.merge(reads)
		facts, blocked, problem := awsGlobalFacts(ctx, account, regions, t, pathStyle, true, buckets)
		if problem == nil {
			problem = bucketProblem
		}
		if blocked > 0 {
			partial, reason = bucketControls, orDefault(reason, blockedBucketsReason(blocked))
		}
		runs, findings := baselineScope(spec.ProviderAWS, account.id, spec.GlobalRegion, types, facts, problem)
		for i := range runs {
			runs[i].Partial = partial
			runs[i].Reason = orDefault(runs[i].Reason, reason)
		}
		c.add(runs, findings)
		return
	}

	bucketsKnown := bucketProblem == nil && partial == nil
	enabled, native := awsAccountWideControls(hubs, buckets, bucketsKnown)
	if len(native) > 0 {
		c.add(nativeRuns(spec.PostureRun{Account: account.id, Region: spec.GlobalRegion,
			Source: spec.PostureSourceNative, Result: spec.PostureRunOK}, enabled, native), nil)
	}
	if source == spec.PostureSourceNative || !bucketsKnown {
		return
	}
	accountWide := notEvaluated(awsAccountFactTypes, native)
	regionOf := make(map[string]*securityHubRegion, len(buckets))
	buckets = slices.DeleteFunc(buckets, func(bucket Resource) bool {
		hub := hubs[bucket.Region]
		if hub == nil || hub.capped {
			return false
		}
		regionOf[bucket.ID] = hub
		return !notEvaluated(awsBucketFactTypes, hub.controls)
	})
	if !accountWide && !notEvaluated(awsBucketFactTypes, native) {
		return
	}
	facts, blocked, problem := awsGlobalFacts(ctx, account, regions, reads, pathStyle, accountWide, buckets)
	if problem != nil || ctx.Err() != nil {
		return
	}
	runs, findings := baselineScope(spec.ProviderAWS, account.id, spec.GlobalRegion, types, facts, nil)
	if blocked > 0 {
		for i := range runs {
			runs[i].Partial, runs[i].Reason = bucketControls, blockedBucketsReason(blocked)
		}
	}
	// One source per control and resource: Security Hub's answer goes first.
	c.recheck(runs, slices.DeleteFunc(findings, func(finding spec.PostureFinding) bool {
		hub := regionOf[finding.ResourceKey]
		return native[finding.Control] != nil || hub != nil && hub.controls[finding.Control] != nil
	}))
}

// awsAccountWideControls are the account-wide controls Security Hub evaluated: IAM's and
// CloudTrail's in any region, a bucket control in every region that has buckets. Regions with
// failed findings left unread prove nothing about the controls missing there.
func awsAccountWideControls(
	hubs map[string]*securityHubRegion, buckets []Resource, bucketsKnown bool,
) (map[string]bool, map[string]*securityHubControl) {
	enabled, native := map[string]bool{}, map[string]*securityHubControl{}
	for _, hub := range hubs {
		maps.Copy(enabled, hub.enabled)
		if hub.capped {
			continue
		}
		for control := range baselineControls(spec.ProviderAWS, awsAccountFactTypes) {
			mergeControl(native, control, hub.controls[control])
		}
	}
	if !bucketsKnown {
		return enabled, native
	}
	for control := range baselineControls(spec.ProviderAWS, awsBucketFactTypes) {
		if slices.ContainsFunc(buckets, func(bucket Resource) bool {
			hub := hubs[bucket.Region]
			return hub == nil || hub.capped || hub.controls[control] == nil
		}) {
			continue
		}
		for _, hub := range hubs {
			mergeControl(native, control, hub.controls[control])
		}
	}
	return enabled, native
}

// mergeControl adds a region's result of a control to the account's.
func mergeControl(into map[string]*securityHubControl, control string, result *securityHubControl) {
	if result == nil {
		return
	}
	merged := into[control]
	if merged == nil {
		merged = &securityHubControl{}
		into[control] = merged
	}
	for _, ref := range result.refs {
		if !slices.Contains(merged.refs, ref) {
			merged.refs = append(merged.refs, ref)
		}
	}
	merged.passed, merged.failed = merged.passed || result.passed, merged.failed || result.failed
}

func blockedBucketsReason(count int) string {
	return fmt.Sprintf("%d buckets not read, %s", count, spec.PostureBlockedReason)
}

// awsGlobalFacts reads the account-wide settings, when wanted, and the given buckets. It counts the
// buckets the Organization keeps the account from reading: no permission would change that.
func awsGlobalFacts(
	ctx context.Context, account awsAccount, regions []string, t *tracker, pathStyle, accountWide bool,
	buckets []Resource,
) ([]baseline.Fact, int, *postureProblem) {
	cfg := account.config.Copy()
	cfg.Region = awsDefaultRegion
	var facts []baseline.Fact
	var problem *postureProblem
	var mu sync.Mutex
	blockedBuckets := 0
	read := func(action string, err error) bool {
		denied := isAWSDenied(err)
		if t.call(action, err, denied) {
			return true
		}
		mu.Lock()
		defer mu.Unlock()
		if problem == nil {
			problem = &postureProblem{result: spec.PostureRunError, reason: action + " failed"}
			if denied {
				problem = &postureProblem{result: spec.PostureRunNeedsPermission, reason: action + " denied"}
			}
		}
		return false
	}
	add := func(fact baseline.Fact) {
		mu.Lock()
		defer mu.Unlock()
		facts = append(facts, fact)
	}

	inParallel(buckets, maxRegionsInParallel, func(bucket Resource) {
		values, ok := awsBucketFacts(ctx, account, bucket, pathStyle, func(action string, err error) bool {
			if !isAWSBlocked(err) {
				return read(action, err)
			}
			mu.Lock()
			blockedBuckets++
			mu.Unlock()
			return false
		})
		if ok {
			add(baseline.Fact{Type: "aws_s3_bucket", Key: bucket.ID, Account: account.id, Region: spec.GlobalRegion,
				Values: values})
		}
	})
	if !accountWide {
		return facts, blockedBuckets, problem
	}

	iamClient := iam.NewFromConfig(cfg)
	summary, err := iamClient.GetAccountSummary(ctx, &iam.GetAccountSummaryInput{})
	if read("iam:GetAccountSummary", err) {
		minLength := 0
		policy, err := iamClient.GetAccountPasswordPolicy(ctx, &iam.GetAccountPasswordPolicyInput{})
		var apiErr smithy.APIError
		switch {
		case err == nil && policy.PasswordPolicy != nil:
			minLength = int(aws.ToInt32(policy.PasswordPolicy.MinimumPasswordLength))
		case errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchEntity":
			// No password policy at all: IAM's default is 8 characters.
			minLength = 8
		default:
			read("iam:GetAccountPasswordPolicy", err)
		}
		add(baseline.Fact{Type: "aws_account", Key: fmt.Sprintf("arn:aws:iam::%s:root", account.id),
			Account: account.id, Region: spec.GlobalRegion, Values: map[string]any{
				"name":     account.id,
				"root_mfa": summary.SummaryMap["AccountMFAEnabled"] == 1,
				"root_access_keys": int(
					summary.SummaryMap["AccountAccessKeysPresent"],
				),
				"password_min_length": minLength,
			}})
	}

	// Every region answers for multi-region trails, wherever their home is.
	var trails *cloudtrail.DescribeTrailsOutput
	err = awsAccountCall(regions, func(region string) (err error) {
		trailCfg := cfg.Copy()
		trailCfg.Region = region
		trails, err = cloudtrail.NewFromConfig(trailCfg).DescribeTrails(ctx, &cloudtrail.DescribeTrailsInput{
			IncludeShadowTrails: aws.Bool(true)})
		return err
	})
	if read("cloudtrail:DescribeTrails", err) {
		logging := false
		for _, trail := range trails.TrailList {
			if !aws.ToBool(trail.IsMultiRegionTrail) {
				continue
			}
			var status *cloudtrail.GetTrailStatusOutput
			getStatus := func(region string) (err error) {
				trailCfg := cfg.Copy()
				trailCfg.Region = region
				status, err = cloudtrail.NewFromConfig(trailCfg).GetTrailStatus(ctx,
					&cloudtrail.GetTrailStatusInput{Name: trail.TrailARN})
				return err
			}
			err := getStatus(orDefault(aws.ToString(trail.HomeRegion), awsDefaultRegion))
			if isAWSBlocked(err) {
				err = awsAccountCall(regions, getStatus)
			}
			if read("cloudtrail:GetTrailStatus", err) && aws.ToBool(status.IsLogging) {
				logging = true
			}
		}
		add(baseline.Fact{Type: "aws_cloudtrail", Key: fmt.Sprintf("arn:aws:cloudtrail::%s:trails", account.id),
			Account: account.id, Region: spec.GlobalRegion, Values: map[string]any{
				"name": account.id, "multi_region_logging": logging, "trails": len(trails.TrailList),
			}})
	}
	return facts, blockedBuckets, problem
}

func awsBucketFacts(
	ctx context.Context, account awsAccount, bucket Resource, pathStyle bool, read func(string, error) bool,
) (map[string]any, bool) {
	region := bucket.Region
	if region == "" {
		region = orDefault(awsBucketRegion(ctx, account, bucket.Name, pathStyle), awsDefaultRegion)
	}
	client := s3.NewFromConfig(awsRegionConfig(account, region),
		func(o *s3.Options) { o.UsePathStyle = pathStyle })
	values := map[string]any{"name": bucket.Name, "block_public_acls": false, "ignore_public_acls": false,
		"block_public_policy": false, "restrict_public_buckets": false}
	block, err := client.GetPublicAccessBlock(ctx, &s3.GetPublicAccessBlockInput{Bucket: aws.String(bucket.Name)})
	var apiErr smithy.APIError
	switch {
	case err == nil && block.PublicAccessBlockConfiguration != nil:
		settings := block.PublicAccessBlockConfiguration
		values["block_public_acls"] = aws.ToBool(settings.BlockPublicAcls)
		values["ignore_public_acls"] = aws.ToBool(settings.IgnorePublicAcls)
		values["block_public_policy"] = aws.ToBool(settings.BlockPublicPolicy)
		values["restrict_public_buckets"] = aws.ToBool(settings.RestrictPublicBuckets)
	case errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchPublicAccessBlockConfiguration":
	default:
		if !read("s3:GetBucketPublicAccessBlock", err) {
			return nil, false
		}
	}
	logging, err := client.GetBucketLogging(ctx, &s3.GetBucketLoggingInput{Bucket: aws.String(bucket.Name)})
	if !read("s3:GetBucketLogging", err) {
		return nil, false
	}
	values["logging_enabled"] = logging.LoggingEnabled != nil
	return values, true
}

// awsBucketRegion asks S3 where a bucket is. The answer is in a header, also
// when S3 refuses the call or says it went to the wrong region.
func awsBucketRegion(ctx context.Context, account awsAccount, name string, pathStyle bool) string {
	client := s3.NewFromConfig(awsRegionConfig(account, awsDefaultRegion),
		func(o *s3.Options) { o.UsePathStyle = pathStyle })
	output, err := client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(name)})
	var refused *smithyhttp.ResponseError
	switch {
	case err == nil:
		return aws.ToString(output.BucketRegion)
	case errors.As(err, &refused) && refused.Response != nil:
		return refused.Response.Header.Get("X-Amz-Bucket-Region")
	default:
		return ""
	}
}

// securityGroupWorldPorts: the admin ports a group opens to 0.0.0.0/0 or ::/0, and whether it
// opens everything.
func securityGroupWorldPorts(permissions []ec2types.IpPermission) ([]int, bool) {
	ports := map[int]bool{}
	all := false
	for _, permission := range permissions {
		world := false
		for _, cidr := range permission.IpRanges {
			world = world || aws.ToString(cidr.CidrIp) == "0.0.0.0/0"
		}
		for _, cidr := range permission.Ipv6Ranges {
			world = world || aws.ToString(cidr.CidrIpv6) == "::/0"
		}
		if !world {
			continue
		}
		switch protocol := aws.ToString(permission.IpProtocol); protocol {
		case "-1":
			all = true
		case "tcp", "6":
			for _, port := range portsOpen(int(aws.ToInt32(permission.FromPort)), int(aws.ToInt32(permission.ToPort))) {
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
