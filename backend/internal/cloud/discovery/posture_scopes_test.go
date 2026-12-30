package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

const (
	fakeAccount = "123456789012"
	otherMember = "444455556666"
)

var signedScope = regexp.MustCompile(`/\d{8}/([a-z0-9-]+)/([a-z0-9-]+)/aws4_request`)

// hubFinding is one control finding a fake Security Hub returns.
type hubFinding struct {
	account, region, control, resource string
	passed, suppressed                 bool
}

// fakePostureAWS answers the calls a posture refresh makes. Regions in hub have Security Hub;
// buckets are name → region.
type fakePostureAWS struct {
	t           *testing.T
	hub         map[string][]hubFinding
	buckets     map[string]string
	denyBuckets bool
	denyEC2     bool
	rootMFA     bool

	mu    sync.Mutex
	calls map[string]int
}

func Test_CollectPosture_WhenPassedFindingsAreMany_StillReadsEveryFailedOne(t *testing.T) {
	var findings []hubFinding
	for i := range postureMaxFindings + 200 {
		findings = append(findings, hubFinding{control: "EC2.13", resource: fmt.Sprintf("sg-%d", i), passed: true})
	}
	findings = append(findings, hubFinding{control: "RDS.2", resource: "db-public"})
	fake := &fakePostureAWS{t: t, hub: map[string][]hubFinding{"eu-west-1": findings}, rootMFA: true}

	batch := fake.collect(spec.PostureSourceNative, "eu-west-1").Batch

	assert.Equal(t, []string{"RDS.2@db-public"}, controlsOf(batch.Findings))
	run := runOf(batch, "eu-west-1", spec.PostureSourceNative)
	assert.Equal(t, spec.PostureRunOK, run.Result)
	assert.Equal(t, []string{"EC2.13"}, run.Passed)
	assert.Equal(t, []string{"RDS.2"}, run.Failed)
}

func Test_CollectPosture_WhenFailedFindingsPassTheLimit_ReportsAnErrorRunThatResolvesNothing(t *testing.T) {
	var findings []hubFinding
	for i := range postureMaxFindings + 1 {
		findings = append(findings, hubFinding{control: "EC2.8", resource: fmt.Sprintf("i-%d", i)})
	}
	findings = append(findings, hubFinding{control: "S3.8", resource: "arn:aws:s3:::contoso-assets", passed: true})
	fake := &fakePostureAWS{t: t, hub: map[string][]hubFinding{"eu-west-1": findings},
		buckets: map[string]string{"contoso-assets": "eu-west-1"}, rootMFA: true}

	batch := fake.collect(spec.PostureSourceAuto, "eu-west-1").Batch

	run := runOf(batch, "eu-west-1", spec.PostureSourceNative)
	assert.Equal(t, spec.PostureRunError, run.Result)
	assert.Contains(t, run.Reason, "only part of them read")
	assert.GreaterOrEqual(t, len(batch.Findings), postureMaxFindings, "what was read is still sent")
	assert.Contains(t, controlsOf(batch.Findings), "S3.8@arn:aws:s3:::contoso-assets",
		"a region read in part doesn't vouch for its buckets: the baseline reads them")
}

func Test_CollectPosture_InAnAdministratorAccount_KeepsOnlyItsOwnAccountAndRegion(t *testing.T) {
	own := hubFinding{control: "EC2.13", resource: "sg-own"}
	fake := &fakePostureAWS{t: t, rootMFA: true, hub: map[string][]hubFinding{"eu-west-1": {
		own,
		{account: otherMember, control: "EC2.14", resource: "sg-member"},
		{account: otherMember, control: "RDS.2", resource: "db-member", passed: true},
		{region: "us-east-1", control: "EC2.8", resource: "i-linked"},
	}}}

	batch := fake.collect(spec.PostureSourceNative, "eu-west-1").Batch

	assert.Equal(t, []string{"EC2.13@sg-own"}, controlsOf(batch.Findings))
	run := runOf(batch, "eu-west-1", spec.PostureSourceNative)
	assert.Equal(t, []string{"EC2.13"}, run.Failed)
	assert.Empty(t, run.Passed, "a member's passed control isn't this account's")
}

func Test_SecurityHubAdd_IgnoresOtherAccountsAndRegions_EvenUnfiltered(t *testing.T) {
	fake := &fakePostureAWS{t: t, rootMFA: true, hub: map[string][]hubFinding{"eu-west-1": {
		{account: otherMember, control: "EC2.14", resource: "sg-member"}, {control: "EC2.13", resource: "sg-own"},
		{region: "us-east-1", control: "EC2.8", resource: "i-linked"},
	}}}
	fake.ignoreFilters()

	assert.Equal(t, []string{"EC2.13@sg-own"},
		controlsOf(fake.collect(spec.PostureSourceNative, "eu-west-1").Batch.Findings))
}

func Test_CollectPosture_WhenBucketsCantBeListed_TheGlobalScopeIsNotOK(t *testing.T) {
	fake := &fakePostureAWS{t: t, denyBuckets: true, rootMFA: true}

	result := fake.collect(spec.PostureSourceBaseline, "eu-west-1")

	runs := 0
	for _, run := range result.Batch.Runs {
		if run.Region == spec.GlobalRegion {
			runs++
			assert.Equal(t, spec.PostureRunNeedsPermission, run.Result, run.Standard)
			assert.Equal(t, "s3:ListAllMyBuckets denied", run.Reason)
		}
	}
	assert.Equal(t, 2, runs)
	assert.Contains(t, result.Scan.Uses[spec.UsePosture].Missing, "s3:ListAllMyBuckets")
}

func Test_CollectPosture_WhenSecurityHubEvaluatedNoneOfTheBaselinesChecks_TheBaselineRuns(t *testing.T) {
	fake := &fakePostureAWS{t: t, rootMFA: true, hub: map[string][]hubFinding{
		"eu-west-1": {{control: "Config.1", resource: "AWS::::Account:" + fakeAccount}},
		"us-east-1": nil,
	}}

	result := fake.collect(spec.PostureSourceAuto, "eu-west-1", "us-east-1")

	native := runOf(result.Batch, "eu-west-1", spec.PostureSourceNative)
	assert.Equal(t, spec.PostureRunNotEnabled, native.Result)
	assert.Contains(t, native.Reason, "Config.1 failed")
	assert.Equal(t, spec.PostureRunNotEnabled, runOf(result.Batch, "us-east-1", spec.PostureSourceNative).Result)
	for _, region := range []string{"eu-west-1", "us-east-1"} {
		assert.Contains(t, runOf(result.Batch, region, spec.PostureSourceBaseline).Failed, "EC2.13", region)
	}
	assert.Contains(t, controlsOf(result.Batch.Findings), "Config.1@AWS::::Account:"+fakeAccount, "still shown")
	assert.Contains(t, result.Scan.Posture.Baseline, fakeAccount+"/us-east-1")
	assert.Empty(t, result.Scan.Posture.Native)
}

func Test_CollectPosture_SuppressedInSecurityHub_IsSentAsSuppressed_AndDoesntDecideItsControl(t *testing.T) {
	fake := &fakePostureAWS{t: t, rootMFA: true, hub: map[string][]hubFinding{"eu-west-1": {
		{control: "EC2.13", resource: "sg-bastion", suppressed: true},
		{control: "EC2.14", resource: "sg-bastion", suppressed: true},
		{control: "EC2.14", resource: "sg-other", passed: true},
		{control: "RDS.2", resource: "db-public"},
	}}}

	batch := fake.collect(spec.PostureSourceNative, "eu-west-1").Batch

	suppressed := map[string]bool{}
	for _, finding := range batch.Findings {
		suppressed[finding.Control] = finding.Suppressed
	}
	assert.Equal(t, map[string]bool{"EC2.13": true, "EC2.14": true, "RDS.2": false}, suppressed)
	run := runOf(batch, "eu-west-1", spec.PostureSourceNative)
	assert.Equal(t, []string{"EC2.14"}, run.Passed, "EC2.13 has only suppressed findings: no data")
	assert.Equal(t, []string{"RDS.2"}, run.Failed)
}

func Test_CollectPosture_NextToSecurityHub_TheBaselineChecksOnlyWhatItLeftOut(t *testing.T) {
	account := "AWS::::Account:" + fakeAccount
	fake := &fakePostureAWS{t: t, hub: map[string][]hubFinding{"eu-west-1": {
		{control: "IAM.9", resource: account, passed: true},
		{control: "S3.8", resource: "arn:aws:s3:::contoso-eu", passed: true},
		{control: "EC2.13", resource: "sg-own", passed: true},
	}}, buckets: map[string]string{"contoso-eu": "eu-west-1", "contoso-us": "us-east-1"}}

	result := fake.collect(spec.PostureSourceAuto, "eu-west-1")

	assert.Equal(t, []string{"123456789012/eu-west-1", "123456789012/global"}, result.Scan.Posture.Native)
	assert.Equal(t, []string{"IAM.9"}, runOf(result.Batch, spec.GlobalRegion, spec.PostureSourceNative).Passed,
		"S3.8 isn't Security Hub's alone to pass: it doesn't read us-east-1's bucket")
	rest := runOf(result.Batch, spec.GlobalRegion, spec.PostureSourceBaseline)
	assert.True(t, rest.KnownOnly)
	assert.Equal(t, spec.PostureRunOK, rest.Result)
	found := controlsOf(result.Batch.Findings)
	assert.Contains(t, found, "S3.8@arn:aws:s3:::contoso-us")
	assert.Contains(t, found, "S3.9@arn:aws:s3:::contoso-eu", "S3.9 is off in Security Hub")
	assert.NotContains(t, found, "S3.8@arn:aws:s3:::contoso-eu", "Security Hub's pass wins")
	assert.NotContains(t, found, "IAM.9@arn:aws:iam::123456789012:root", "Security Hub's pass wins")

	fake.denyBuckets = true
	result = fake.collect(spec.PostureSourceAuto, "eu-west-1")
	assert.Equal(t, spec.UseOK, result.Scan.Uses[spec.UsePosture].State,
		"Security Hub covers the scope: a role without the S3 permission is no new problem")
	assert.Empty(t, runOf(result.Batch, spec.GlobalRegion, spec.PostureSourceBaseline).Result)
	assert.Equal(t, []string{"IAM.9"}, runOf(result.Batch, spec.GlobalRegion, spec.PostureSourceNative).Passed)
}

// Security Hub's default standard has no control for port 22 open to the world.
func Test_CollectPosture_RegionalControlSecurityHubLeavesOut_IsLookedAtAgain(t *testing.T) {
	fake := &fakePostureAWS{t: t, rootMFA: true, hub: map[string][]hubFinding{"eu-west-1": {
		{control: "EC2.8", resource: "i-1", passed: true},
	}}}

	result := fake.collect(spec.PostureSourceAuto, "eu-west-1")

	rest := runOf(result.Batch, "eu-west-1", spec.PostureSourceBaseline)
	assert.True(t, rest.KnownOnly, "it resolves what the baseline found before, and opens nothing")
	assert.Equal(t, spec.PostureRunOK, rest.Result)
	group := "EC2.13@arn:aws:ec2:eu-west-1:123456789012:security-group/sg-eu-west-1"
	assert.Contains(t, controlsOf(result.Batch.Findings), group)
	assert.NotContains(t, result.Scan.Posture.Baseline, "123456789012/eu-west-1", "Security Hub covers the region")

	fake.hub["eu-west-1"] = append(fake.hub["eu-west-1"], hubFinding{control: "EC2.13", resource: "sg", passed: true})
	assert.NotContains(t, controlsOf(fake.collect(spec.PostureSourceAuto, "eu-west-1").Batch.Findings), group,
		"Security Hub's pass wins")

	fake.denyEC2 = true
	result = fake.collect(spec.PostureSourceAuto, "eu-west-1")
	assert.Empty(t, runOf(result.Batch, "eu-west-1", spec.PostureSourceBaseline).Result, "not read, so nothing is said")
	assert.Equal(t, spec.UseOK, result.Scan.Uses[spec.UsePosture].State, "nor is it a problem")

	fake.denyEC2 = false
	assert.Zero(t, len(fake.collect(spec.PostureSourceNative, "eu-west-1").Batch.ForWire().Findings))
	assert.Equal(t, 1, fake.calls["ec2"], "native only: just whether the Organization blocks the region")
}

func Test_CollectPosture_WhenSecurityHubEvaluatedEveryAccountWideControl_TheBaselineIsNotRead(t *testing.T) {
	account := "AWS::::Account:" + fakeAccount
	bucket := "arn:aws:s3:::contoso-eu"
	fake := &fakePostureAWS{t: t, hub: map[string][]hubFinding{"eu-west-1": {
		{control: "IAM.4", resource: account, passed: true}, {control: "IAM.9", resource: account, passed: true},
		{control: "IAM.15", resource: account, passed: true}, {control: "CloudTrail.1", resource: account},
		{control: "S3.8", resource: bucket, passed: true}, {control: "S3.9", resource: bucket, passed: true},
		{control: "EC2.13", resource: "sg-own", passed: true},
	}}, buckets: map[string]string{"contoso-eu": "eu-west-1"}}

	batch := fake.collect(spec.PostureSourceAuto, "eu-west-1").Batch

	native := runOf(batch, spec.GlobalRegion, spec.PostureSourceNative)
	assert.Equal(t, []string{"IAM.4", "IAM.9", "IAM.15", "S3.8", "S3.9"}, native.Passed)
	assert.Equal(t, []string{"CloudTrail.1"}, native.Failed)
	assert.Zero(t, fake.calls["iam"])
	assert.Empty(t, runOf(batch, spec.GlobalRegion, spec.PostureSourceBaseline).Result)
}

func Test_CollectPosture_Azure_ReadsUnhealthyPerSubscription_AndNamesResourcesOutsideAzure(t *testing.T) {
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"arm-token"}`))
	}))
	defer imds.Close()
	management := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query         string   `json:"query"`
			Subscriptions []string `json:"subscriptions"`
			Options       struct {
				SkipToken string `json:"$skipToken"`
			} `json:"options"`
		}
		if strings.HasSuffix(r.URL.Path, "/Microsoft.Authorization/permissions") {
			if strings.Contains(r.URL.Path, "/sub-small/") {
				fmt.Fprint(w, azureSecurityReaderRoles)
				return
			}
			fmt.Fprint(w, azureReaderRoles)
			return
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		switch {
		case strings.HasPrefix(body.Query, "resourcecontainers"):
			fmt.Fprint(w, `{"data":[{"subscriptionId":"sub-big"},{"subscriptionId":"sub-small"}]}`)
		case strings.Contains(body.Query, "summarize"):
			require.Len(t, body.Subscriptions, 1)
			fmt.Fprint(w, `{"data":[{"assessment":"a1","unhealthy":3},{"assessment":"a2","unhealthy":0}]}`)
		case strings.HasPrefix(body.Query, "securityresources"):
			require.Len(t, body.Subscriptions, 1)
			assert.Contains(t, body.Query, "project id,", "Resource Graph pages only a result with the id")
			if body.Subscriptions[0] == "sub-small" {
				fmt.Fprint(w, `{"data":[{"assessment":"a1","title":"Machines should be patched","severity":"high",
					"resourceId":"/subscriptions/sub-small/providers/microsoft.hybridcompute/machines/onprem"},
					{"assessment":"a1","title":"Machines should be patched","severity":"high","resourceId":""}]}`)
				return
			}
			page, _ := strconv.Atoi(body.Options.SkipToken)
			rows := make([]string, azureGraphPageSize)
			for i := range rows {
				rows[i] = fmt.Sprintf(`{"assessment":"a1","severity":"low","resourceId":"/r/%d-%d"}`, page, i)
			}
			fmt.Fprintf(w, `{"data":[%s],"$skipToken":"%d"}`, strings.Join(rows, ","), page+1)
		case strings.HasPrefix(body.Query, "resources"):
			fmt.Fprint(w, `{"data":[{"id":"/subscriptions/sub-big/storageaccounts/contoso","name":"contoso",
				"type":"microsoft.storage/storageaccounts","subscriptionId":"sub-big",
				"properties":{"allowBlobPublicAccess":true,"minimumTlsVersion":"TLS1_2"}}]}`)
		default:
			t.Errorf("unexpected query %q", body.Query)
		}
	}))
	defer management.Close()
	connection := spec.CloudConnection{ID: "conn-az", Name: "Fabrikam", Provider: spec.ProviderAzure,
		Scope: "management_group", ScopeID: "mg-fabrikam", Access: spec.AccessProbe,
		TenantID: "11111111-1111-1111-1111-111111111111", Uses: []string{spec.UsePosture}}

	batch := CollectPosture(context.Background(), connection,
		Options{AzureIMDS: imds.URL, AzureManagement: management.URL}, costNow).Batch

	// What the baseline finds next to Defender, whose controls have other names.
	recheck := batch.ForWire().Recheck
	require.NotNil(t, recheck)
	require.Len(t, recheck.Runs, 2, "a standard each")
	for _, run := range recheck.Runs {
		assert.Equal(t, "sub-big", run.Account, "sub-small isn't readable, so no pass")
	}
	assert.Equal(t, []string{"azure-storage-no-public-blob@/subscriptions/sub-big/storageaccounts/contoso"},
		controlsOf(recheck.Findings))
	batch = batch.ForWire()
	require.Len(t, batch.Runs, 2)
	big, small := batch.Runs[0], batch.Runs[1]
	assert.Equal(t, spec.PostureRunError, big.Result, "past the limit nothing resolves")
	assert.Equal(t, spec.PostureRunOK, small.Result, "one large subscription doesn't cost the others theirs")
	assert.Equal(t, []string{"a2"}, small.Passed)
	assert.Equal(t, []string{"a1"}, small.Failed)
	assert.Len(t, batch.Findings, postureMaxFindings+1, "a row without any resource is left out")
	assert.Contains(t, azureUnhealthyQuery, "AzureResourceId")
}

func (f *fakePostureAWS) collect(source string, regions ...string) PostureResult {
	f.t.Helper()
	isolateAWS(f.t)
	f.calls = map[string]int{}
	server := httptest.NewServer(f)
	defer server.Close()
	return CollectPosture(context.Background(), spec.CloudConnection{
		ID: "conn-aws", Name: "Contoso-Prod", Provider: spec.ProviderAWS, Scope: "account", ScopeID: fakeAccount,
		Access: spec.AccessRole, Identity: "arn:aws:iam::123456789012:role/obzly-readonly",
		ExternalID: "obz-0123456789abcdef", Uses: []string{spec.UsePosture}, Regions: regions,
		Posture: &spec.PostureSettings{Source: source},
	}, Options{AWSEndpoint: server.URL}, costNow)
}

// ignoreFilters makes the fake return every finding of the region asked, whatever the filters.
func (f *fakePostureAWS) ignoreFilters() {
	for region, findings := range f.hub {
		for i := range findings {
			if findings[i].account != "" || findings[i].region != "" {
				findings[i].account = "unfiltered:" + findings[i].account
			}
		}
		f.hub[region] = findings
	}
}

func (f *fakePostureAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	match := signedScope.FindStringSubmatch(r.Header.Get("Authorization"))
	if match == nil {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	region, service := match[1], match[2]
	f.mu.Lock()
	f.calls[service]++
	f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	switch service {
	case "sts":
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		fakeSecurityHub(f.t)(w, r)
	case "securityhub":
		f.serveHub(w, r, region, body)
	case "ec2":
		f.serveEC2(w, region, form.Get("Action"))
	case "rds":
		fmt.Fprint(w, `<DescribeDBInstancesResponse><DescribeDBInstancesResult><DBInstances/>
			</DescribeDBInstancesResult></DescribeDBInstancesResponse>`)
	case "iam":
		if form.Get("Action") == "GetAccountPasswordPolicy" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>NoSuchEntity</Code></Error></ErrorResponse>`)
			return
		}
		mfa := 0
		if f.rootMFA {
			mfa = 1
		}
		fmt.Fprintf(w, `<GetAccountSummaryResponse><GetAccountSummaryResult><SummaryMap><entry>
			<key>AccountMFAEnabled</key><value>%d</value></entry></SummaryMap></GetAccountSummaryResult>
			</GetAccountSummaryResponse>`, mfa)
	case "cloudtrail":
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprint(w, `{"trailList":[]}`)
	case "s3":
		f.serveS3(w, r)
	default:
		f.t.Errorf("unexpected call to %s", service)
	}
}

func (f *fakePostureAWS) serveHub(w http.ResponseWriter, r *http.Request, region string, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	findings, on := f.hub[region]
	if !on {
		w.Header().Set("X-Amzn-ErrorType", "InvalidAccessException")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"Message":"Account is not subscribed to AWS Security Hub"}`)
		return
	}
	switch r.URL.Path {
	case "/accounts":
		fmt.Fprint(w, `{"HubArn":"arn"}`)
		return
	case "/standards/get":
		fmt.Fprint(w, `{"StandardsSubscriptions":[{"StandardsStatus":"READY","StandardsArn":
			"arn:aws:securityhub:eu-west-1::standards/aws-foundational-security-best-practices/v/1.0.0"}]}`)
		return
	}
	type filter struct{ Value string }
	var request struct {
		NextToken string
		Filters   struct{ AwsAccountId, Region, ComplianceStatus []filter }
	}
	assert.NoError(f.t, json.Unmarshal(body, &request))
	matches := func(filters []filter, value string) bool {
		return len(filters) == 0 || slices.Contains(filters, filter{value})
	}
	var found []map[string]any
	for _, finding := range findings {
		account, unfiltered := strings.CutPrefix(orDefault(finding.account, fakeAccount), "unfiltered:")
		at := orDefault(finding.region, region)
		status, workflow := "FAILED", "NEW"
		if finding.passed {
			status, workflow = "PASSED", "RESOLVED"
		}
		if finding.suppressed {
			workflow = "SUPPRESSED"
		}
		if !matches(request.Filters.ComplianceStatus, status) || !unfiltered &&
			(!matches(request.Filters.AwsAccountId, account) || !matches(request.Filters.Region, at)) {
			continue
		}
		found = append(found, map[string]any{"AwsAccountId": account, "Region": at, "Title": finding.control,
			"Severity":  map[string]any{"Label": "HIGH"},
			"Resources": []any{map[string]any{"Id": finding.resource, "Type": "Other"}},
			"Workflow":  map[string]any{"Status": workflow},
			"Compliance": map[string]any{"Status": status, "SecurityControlId": finding.control,
				"AssociatedStandards": []any{map[string]any{
					"StandardsId": "standards/aws-foundational-security-best-practices/v/1.0.0"}}}})
	}
	from, _ := strconv.Atoi(request.NextToken)
	// Larger pages than AWS's 100: calls are paced.
	to := min(from+5000, len(found))
	answer := map[string]any{"Findings": append([]map[string]any{}, found[from:to]...)}
	if to < len(found) {
		answer["NextToken"] = strconv.Itoa(to)
	}
	assert.NoError(f.t, json.NewEncoder(w).Encode(answer))
}

// serveEC2: one security group per region, open to the world on 22.
func (f *fakePostureAWS) serveEC2(w http.ResponseWriter, region, action string) {
	if f.denyEC2 {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code></Error></Errors></Response>`)
		return
	}
	switch action {
	case "DescribeSecurityGroups":
		fmt.Fprintf(w, `<DescribeSecurityGroupsResponse><securityGroupInfo><item><groupId>sg-%s</groupId>
			<ipPermissions><item><ipProtocol>tcp</ipProtocol><fromPort>22</fromPort><toPort>22</toPort>
			<ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges></item></ipPermissions></item>
			</securityGroupInfo></DescribeSecurityGroupsResponse>`, region)
	case "GetEbsEncryptionByDefault":
		fmt.Fprint(w, `<GetEbsEncryptionByDefaultResponse><ebsEncryptionByDefault>true</ebsEncryptionByDefault>
			</GetEbsEncryptionByDefaultResponse>`)
	case "DescribeInstances":
		fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet/></DescribeInstancesResponse>`)
	default:
		f.t.Errorf("unexpected EC2 call %s", action)
	}
}

func (f *fakePostureAWS) serveS3(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	switch {
	case r.URL.Path == "/" && f.denyBuckets:
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<Error><Code>AccessDenied</Code><Message>denied</Message></Error>`)
	case r.URL.Path == "/":
		fmt.Fprint(w, `<ListAllMyBucketsResult><Buckets>`)
		for name, region := range f.buckets {
			if !r.URL.Query().Has("max-buckets") { // S3 leaves the region out then
				region = ""
			}
			fmt.Fprintf(w, `<Bucket><Name>%s</Name><BucketRegion>%s</BucketRegion></Bucket>`, name, region)
		}
		fmt.Fprint(w, `</Buckets></ListAllMyBucketsResult>`)
	case r.URL.Query().Has("publicAccessBlock"):
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `<Error><Code>NoSuchPublicAccessBlockConfiguration</Code></Error>`)
	case r.URL.Query().Has("logging"):
		fmt.Fprint(w, `<BucketLoggingStatus/>`)
	default:
		f.t.Errorf("unexpected S3 call %s", r.URL)
	}
}

// runOf is the scope's FSBP run from source (the zero run when there is none).
func runOf(batch spec.PostureBatch, region, source string) spec.PostureRun {
	for _, run := range batch.Runs {
		if run.Region == region && run.Source == source && run.Standard == "aws-fsbp" {
			return run
		}
	}
	return spec.PostureRun{}
}

func controlsOf(findings []spec.PostureFinding) []string {
	out := make([]string, 0, len(findings))
	for _, finding := range findings {
		out = append(out, finding.Control+"@"+finding.ResourceKey)
	}
	slices.Sort(out)
	return out
}
