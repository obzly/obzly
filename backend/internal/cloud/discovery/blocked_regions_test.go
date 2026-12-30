package discovery

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

// blockedRegionsAWS lists eu-west-1, sa-east-1 and us-east-1. In the blocked ones it refuses every
// call but DescribeRegions, which AWS's own region policies exempt. The rest goes to next.
type blockedRegionsAWS struct {
	next    http.Handler
	blocked []string
	denial  string
	// onlyService limits the policy to one service; listingToo denies DescribeRegions as well.
	onlyService string
	listingToo  bool

	mu    sync.Mutex
	calls map[string][]string
}

const (
	explicitDenial = "User is not authorized to perform this operation with an explicit deny in a service " +
		"control policy: arn:aws:organizations::123456789012:policy/o-example/service_control_policy/p-example"
	implicitDenial = "User is not authorized to perform this operation because no service control policy allows " +
		"the action"
	blockedNote = "not read, blocked by a policy of the AWS Organization: "
)

var blockedInstance = Resource{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "sa-east-1",
	Type: "aws_ec2_instance", ID: "i-blocked", State: "running", Health: HealthHealthy}

func Test_Discover_WhenTheOrganizationBlocksRegions_LeavesThemOut(t *testing.T) {
	for name, tc := range map[string]struct {
		fake    *blockedRegionsAWS
		regions []string
		note    string
	}{
		"explicit deny":            {fake: &blockedRegionsAWS{blocked: []string{"sa-east-1"}, denial: explicitDenial}, note: "sa-east-1"},
		"no policy allows it":      {fake: &blockedRegionsAWS{blocked: []string{"sa-east-1"}, denial: implicitDenial}, note: "sa-east-1"},
		"chosen on a connection":   {fake: &blockedRegionsAWS{blocked: []string{"sa-east-1"}, denial: explicitDenial}, note: "sa-east-1", regions: []string{"eu-west-1", "sa-east-1"}},
		"the region it signs in":   {fake: &blockedRegionsAWS{blocked: []string{"sa-east-1", "us-east-1"}, denial: explicitDenial}, note: "sa-east-1, us-east-1"},
		"where regions are listed": {fake: &blockedRegionsAWS{blocked: []string{"sa-east-1", "us-east-1"}, denial: explicitDenial, listingToo: true}, note: "sa-east-1, us-east-1"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := tc.fake
			result := Discover(context.Background(), fake.connection(tc.regions), fake.serve(t, newFakeAWS(t, nil)))

			use := result.Scan.Uses[spec.UseInventory]
			assert.Equal(t, spec.UseOK, use.State, "the role isn't missing anything: %s %v", use.Message, use.Missing)
			assert.Equal(t, blockedNote+tc.note, use.Message)
			assert.False(t, result.Scan.Incomplete)
			assert.Equal(
				t,
				[]string{"DescribeInstances", "DescribeDBInstances"},
				slices.DeleteFunc(
					fake.in("sa-east-1"),
					func(action string) bool { return action == "DescribeRegions" },
				),
				"only asked whether it's blocked",
			)
			assert.False(t, readsCover(result.Reads, blockedInstance), "what is there isn't gone: %+v", result.Reads)
			assert.True(t, readsCover(result.Reads, Resource{AccountID: "123456789012", Region: "eu-west-1",
				Type: "aws_ec2_instance"}), "%+v", result.Reads)
		})
	}
}

func Test_Discover_WhenADenialIsNotABlockedRegion_StillNeedsPermission(t *testing.T) {
	for name, fake := range map[string]*blockedRegionsAWS{
		"the role lacks it": {blocked: []string{"sa-east-1"},
			denial: "User is not authorized to perform this operation because no identity-based policy allows it"},
		"the policy denies EC2 only": {blocked: []string{"sa-east-1"}, denial: explicitDenial, onlyService: "ec2"},
	} {
		t.Run(name, func(t *testing.T) {
			result := Discover(context.Background(), fake.connection(nil), fake.serve(t, newFakeAWS(t, nil)))

			use := result.Scan.Uses[spec.UseInventory]
			assert.Equal(t, spec.UseNeedsPermission, use.State)
			assert.Contains(t, use.Missing, "ec2:DescribeInstances")
			assert.True(t, result.Scan.Incomplete)
		})
	}
}

func Test_CheckHealth_WhenARegionWasBlockedSince_KeepsItsResourcesUnread(t *testing.T) {
	fake := &blockedRegionsAWS{blocked: []string{"sa-east-1"}, denial: explicitDenial}

	result := CheckHealth(context.Background(), fake.connection(nil), []Resource{blockedInstance},
		fake.serve(t, newFakeAWS(t, nil)))

	use := result.Scan.Uses[spec.UseInventory]
	assert.Equal(t, spec.UseOK, use.State, "%v", use.Missing)
	assert.Equal(t, blockedNote+"sa-east-1", use.Message)
	require.Len(t, result.Resources, 1)
	assert.False(t, result.Resources[0].UnreadSince.IsZero())
}

func Test_CollectPosture_WhenTheOrganizationBlocksRegions_ReadsTheRest(t *testing.T) {
	fake := &blockedRegionsAWS{blocked: []string{"sa-east-1", "us-east-1"}, denial: explicitDenial}
	posture := &fakePostureAWS{t: t, rootMFA: true, calls: map[string]int{},
		buckets: map[string]string{"contoso-assets": "eu-west-1", "contoso-old": "sa-east-1"}}
	options := fake.serve(t, posture)
	connection := fake.connection(nil)
	connection.Uses, connection.Posture = []string{
		spec.UsePosture,
	}, &spec.PostureSettings{
		Source: spec.PostureSourceAuto,
	}

	result := CollectPosture(context.Background(), connection, options, costNow)

	use := result.Scan.Uses[spec.UsePosture]
	assert.Equal(t, spec.UseOK, use.State, "%s %v", use.Message, use.Missing)
	assert.Contains(t, use.Message, blockedNote+"sa-east-1, us-east-1")
	for _, source := range []string{spec.PostureSourceNative, spec.PostureSourceBaseline} {
		run := runOf(result.Batch, "sa-east-1", source)
		assert.Equal(t, spec.PostureRunNotEnabled, run.Result, source)
		assert.Equal(t, spec.PostureBlockedReason, run.Reason, source)
	}
	assert.Equal(t, spec.PostureRunOK, runOf(result.Batch, "eu-west-1", spec.PostureSourceBaseline).Result)
	global := runOf(result.Batch, spec.GlobalRegion, spec.PostureSourceBaseline)
	assert.Equal(t, spec.PostureRunOK, global.Result, global.Reason)
	assert.Equal(t, "1 buckets not read, blocked by a policy of the AWS Organization", global.Reason)
	assert.Contains(t, global.Partial, "S3.8", "a finding on the bucket left out stays open")
	assert.NotContains(t, global.Partial, "CloudTrail.1", "read from a region that is open")
	assert.Contains(t, global.Failed, "CloudTrail.1")
	require.Len(t, result.Batch.Accounts, 1)
	assert.ElementsMatch(t, []string{"eu-west-1", "sa-east-1", "us-east-1"}, result.Batch.Accounts[0].Regions,
		"the Site would drop a region that isn't listed")
}

func (f *blockedRegionsAWS) serve(t *testing.T, next http.Handler) Options {
	t.Helper()
	isolateAWS(t)
	f.next, f.calls = next, map[string][]string{}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return Options{AWSEndpoint: server.URL}
}

func (f *blockedRegionsAWS) connection(regions []string) spec.CloudConnection {
	connection := awsConnection()
	connection.Regions = regions
	return connection
}

func (f *blockedRegionsAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	region, service := "", ""
	if match := signedScope.FindStringSubmatch(r.Header.Get("Authorization")); match != nil {
		region, service = match[1], match[2]
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	form, _ := url.ParseQuery(string(body))
	action := form.Get("Action")
	f.mu.Lock()
	f.calls[region] = append(f.calls[region], action)
	f.mu.Unlock()
	exempt := slices.Contains([]string{"sts", "iam"}, service) || service == "s3" && r.URL.Path == "/" ||
		action == "DescribeRegions" && !f.listingToo || f.onlyService != "" && service != f.onlyService
	switch {
	case slices.Contains(f.blocked, region) && !exempt:
		f.deny(w, service)
	case action == "DescribeRegions":
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprint(w, `<DescribeRegionsResponse><regionInfo><item><regionName>eu-west-1</regionName></item>
			<item><regionName>sa-east-1</regionName></item><item><regionName>us-east-1</regionName></item>
			</regionInfo></DescribeRegionsResponse>`)
	default:
		f.next.ServeHTTP(w, r)
	}
}

func (f *blockedRegionsAWS) deny(w http.ResponseWriter, service string) {
	w.Header().Set("Content-Type", "text/xml")
	format := `<ErrorResponse><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>%s</Message></Error>
		<RequestId>1</RequestId></ErrorResponse>`
	switch service {
	case "ec2":
		format = `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>%s</Message></Error></Errors>
			<RequestID>1</RequestID></Response>`
	case "s3":
		format = `<Error><Code>AccessDenied</Code><Message>%s</Message></Error>`
	case "cloudtrail", "securityhub":
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		format = `{"__type":"AccessDeniedException","Message":%q}`
	}
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(w, format, f.denial)
}

func (f *blockedRegionsAWS) in(region string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls[region])
}

func readsCover(reads []Read, resource Resource) bool {
	return slices.ContainsFunc(reads, func(read Read) bool { return read.covers(resource) })
}
