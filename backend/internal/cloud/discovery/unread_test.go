package discovery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

func Test_KeepUnread_KeepsWhatAFailedScopeHeld_AndDropsWhatWasReadAndGone(t *testing.T) {
	long, recent := time.Now().UTC().Add(-25*time.Hour), time.Now().UTC().Add(-time.Hour)
	instance := func(account, region, id string) Resource {
		return Resource{Provider: spec.ProviderAWS, AccountID: account, Region: region, Type: "aws_ec2_instance", ID: id}
	}
	since := func(resource Resource, at time.Time) Resource {
		resource.UnreadSince = at
		return resource
	}
	previous := []Resource{
		instance("123456789012", "us-east-1", "i-0still"), instance("123456789012", "us-east-1", "i-0deleted"),
		instance("210987654321", "us-east-1", "i-0denied"),
		since(instance("210987654321", "us-east-1", "i-0before"), recent),
		since(instance("210987654321", "us-east-1", "i-0longgone"), long),
	}

	kept := KeepUnread(previous, Result{
		Resources: []Resource{instance("123456789012", "us-east-1", "i-0still")},
		Reads:     []Read{{AccountID: "123456789012", Types: []string{"aws_ec2_instance"}}},
	})

	byID := resourcesByID(kept)
	require.Len(t, byID, 3)
	require.Zero(t, byID["i-0still"].UnreadSince)
	require.WithinDuration(t, time.Now().UTC(), byID["i-0denied"].UnreadSince, time.Minute)
	require.Equal(t, recent, byID["i-0before"].UnreadSince, "since the first scan that couldn't")
	require.Zero(t, previous[2].UnreadSince, "the previous state isn't changed")
}

func Test_Reporting_StopsAfterThreeScansThatCouldntRead(t *testing.T) {
	refresh := 15 * time.Minute
	resources := []Resource{{ID: "read"}, {ID: "just"}, {ID: "long"}}
	resources[1].UnreadSince = time.Now().UTC().Add(-2 * refresh)
	resources[2].UnreadSince = time.Now().UTC().Add(-3 * refresh)

	require.Len(t, Reporting(resources, refresh), 2)
	require.NotContains(t, resourcesByID(Reporting(resources, refresh)), "long")
	require.True(t, AnyJustUnread(resources, refresh))
	require.False(t, AnyJustUnread([]Resource{resources[0], resources[2]}, refresh),
		"a lasting denial doesn't cause discovery after discovery")
}

func Test_CheckHealthAWS_LostAccess_MarksTheAccountsResources_UntilItsReadAgain(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, []string{"123456789012", "210987654321"})
	fake.denyRole["210987654321"] = true
	server := httptest.NewServer(fake)
	defer server.Close()
	connection := awsConnection()
	connection.Scope, connection.ScopeID = "organization", "o-a1b2c3d4e5"
	known := []Resource{
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1", Type: "aws_ec2_instance",
			ID: "i-123456789012"},
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1", Type: "aws_s3_bucket", ID: "logs"},
		{Provider: spec.ProviderAWS, AccountID: "210987654321", Region: "us-east-1", Type: "aws_ec2_instance",
			ID: "i-210987654321"},
		{Provider: spec.ProviderAWS, AccountID: "210987654321", Region: "us-east-1", Type: "aws_s3_bucket", ID: "assets"},
	}

	result := CheckHealth(context.Background(), connection, known, Options{AWSEndpoint: server.URL})
	byID := resourcesByID(result.Resources)
	require.Len(t, byID, 4)
	require.Empty(t, result.Gone)
	require.True(t, result.Scan.Incomplete)
	require.Zero(t, byID["i-123456789012"].UnreadSince)
	require.Zero(t, byID["logs"].UnreadSince)
	require.NotZero(t, byID["i-210987654321"].UnreadSince)
	require.NotZero(t, byID["assets"].UnreadSince, "its account can't be read either")

	delete(fake.denyRole, "210987654321")
	result = CheckHealth(context.Background(), connection, result.Resources, Options{AWSEndpoint: server.URL})
	require.Zero(t, resourcesByID(result.Resources)["i-210987654321"].UnreadSince)
	require.False(t, result.Scan.Incomplete)
}

func Test_CheckHealthAWS_AClusterThatIsListedButNotDescribed_IsStillThere(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/clusters":
			_, _ = w.Write([]byte(`{"clusters":["prd"]}`))
		case strings.HasPrefix(r.URL.Path, "/clusters/"):
			w.Header().Set("X-Amzn-ErrorType", "AccessDeniedException")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"not authorized"}`))
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	connection := awsConnection()
	connection.Regions, connection.ResourceTypes = []string{"us-east-1"}, []string{"eks_cluster"}
	known := Resource{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1",
		Type: "aws_eks_cluster", ID: "arn:aws:eks:us-east-1:123456789012:cluster/prd", State: "active"}

	result := CheckHealth(context.Background(), connection, []Resource{known}, Options{AWSEndpoint: server.URL})
	require.Equal(t, []Resource{known}, result.Resources, "without the permission it would stop being sent")
	found := Discover(context.Background(), connection, Options{AWSEndpoint: server.URL}).Resources
	require.Len(t, found, 1)
	require.Equal(t, known.ID, found[0].ID, "the same resource with and without the permission")
}

func Test_CheckHealthAzure_RefusedToken_MarksEverything(t *testing.T) {
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer azure.Close()
	result := CheckHealth(context.Background(), spec.CloudConnection{
		Provider: spec.ProviderAzure, Scope: "subscription", ScopeID: "33333333-3333-3333-3333-333333333333",
		Access: spec.AccessProbe, Uses: []string{spec.UseInventory},
	}, []Resource{{Provider: spec.ProviderAzure, Type: "azure_virtual_machine", ID: "/vm-1"}},
		Options{AzureIMDS: azure.URL, AzureManagement: azure.URL})

	require.Len(t, result.Resources, 1)
	require.NotZero(t, result.Resources[0].UnreadSince)
	require.Empty(t, result.Gone)
}

func Test_CheckHealthAzure_ASubscriptionThatVanished_IsntDeleted(t *testing.T) {
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/subscriptions/444/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"arm-token","value":[{"actions":["*/read"]}],"data":[{"id":"/vm-1",
			"name":"vm-1","type":"Microsoft.Compute/virtualMachines","subscriptionId":"333"}]}`))
	}))
	defer azure.Close()
	known := func(subscription, id string) Resource {
		return Resource{Provider: spec.ProviderAzure, AccountID: subscription, Type: "azure_virtual_machine", ID: id}
	}
	result := CheckHealth(context.Background(), spec.CloudConnection{
		Provider: spec.ProviderAzure, Scope: "management_group", ScopeID: "mg-contoso",
		Access: spec.AccessProbe, Uses: []string{spec.UseInventory},
	}, []Resource{known("333", "/vm-1"), known("333", "/vm-2"), known("444", "/vm-3")},
		Options{AzureIMDS: azure.URL, AzureManagement: azure.URL})

	require.Len(t, result.Gone, 1, "the identity may have lost the other subscription")
	require.Equal(t, "/vm-2", result.Gone[0].ID)
	require.NotZero(t, resourcesByID(result.Resources)["/vm-3"].UnreadSince)
	require.Equal(t, spec.UseOK, result.Scan.Uses[spec.UseInventory].State)
}

func Test_CheckHealthAzure_PastTheLimit_IsntDeleted(t *testing.T) {
	limit := maxAzureResources
	maxAzureResources = 1
	defer func() { maxAzureResources = limit }()
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"arm-token","$skipToken":"more","data":[{"id":"/vm-1","name":"vm-1",
			"type":"Microsoft.Compute/virtualMachines","subscriptionId":"333"}]}`))
	}))
	defer azure.Close()
	result := CheckHealth(context.Background(), spec.CloudConnection{
		Provider: spec.ProviderAzure, Scope: "subscription", ScopeID: "333",
		Access: spec.AccessProbe, Uses: []string{spec.UseInventory},
	}, []Resource{{AccountID: "333", Type: "azure_virtual_machine", ID: "/vm-1"},
		{AccountID: "333", Type: "azure_virtual_machine", ID: "/vm-2"}},
		Options{AzureIMDS: azure.URL, AzureManagement: azure.URL})

	require.Empty(t, result.Gone)
	require.NotZero(t, resourcesByID(result.Resources)["/vm-2"].UnreadSince)
}

func Test_UpgradeIDs_NamesAClusterAsANewProbeDoes(t *testing.T) {
	resources := []Resource{
		{Type: "aws_eks_cluster", AccountID: "123456789012", Region: "us-east-1", ID: "prd"},
		{Type: "aws_eks_cluster", AccountID: "123456789012", Region: "us-east-1", ID: "arn:aws:eks:us-east-1:1:cluster/dev"},
		{Type: "aws_ec2_instance", ID: "i-0a"},
	}
	UpgradeIDs(resources)
	require.Equal(t, "arn:aws:eks:us-east-1:123456789012:cluster/prd", resources[0].ID)
	require.Equal(t, "arn:aws:eks:us-east-1:1:cluster/dev", resources[1].ID)
	require.Equal(t, "i-0a", resources[2].ID)
}

func Test_CheckHealth_OutOfTime_DoesntCountAsLostAccess(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("Action") == "DescribeInstances" &&
			strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/") {
			<-r.Context().Done()
			return
		}
		replay(fake, w, r)
	}))
	defer server.Close()
	known := []Resource{
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1", Type: "aws_ec2_instance",
			ID: "i-123456789012"},
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "eu-west-1", Type: "aws_ec2_instance", ID: "i-0slow"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result := CheckHealth(ctx, awsConnection(), known, Options{AWSEndpoint: server.URL})

	require.True(t, result.Scan.Partial)
	require.Len(t, result.Resources, 2)
	for _, resource := range result.Resources {
		require.Zero(t, resource.UnreadSince, resource.ID)
	}
	require.Empty(t, result.Gone)
}

func Test_LoadBalancers_AreAllRead_AndOneThatCouldntBeHasUnknownHealth(t *testing.T) {
	isolateAWS(t)
	const groups = 260
	arn := func(i int) string {
		return fmt.Sprintf("arn:aws:elasticloadbalancing:us-east-1:123456789012:loadbalancer/app/web-%d/1", i)
	}
	denied := ""
	fake := newFakeAWS(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var members strings.Builder
		switch r.FormValue("Action") {
		case "DescribeLoadBalancers":
			for i := range groups {
				fmt.Fprintf(&members, `<member><LoadBalancerArn>%s</LoadBalancerArn><LoadBalancerName>web</LoadBalancerName>
					<State><Code>active</Code></State></member>`, arn(i))
			}
			fmt.Fprintf(w, `<DescribeLoadBalancersResponse><DescribeLoadBalancersResult><LoadBalancers>%s</LoadBalancers>
				</DescribeLoadBalancersResult></DescribeLoadBalancersResponse>`, members.String())
		case "DescribeTargetGroups":
			for i := range groups {
				fmt.Fprintf(&members, `<member><TargetGroupArn>tg-%d</TargetGroupArn><LoadBalancerArns>
					<member>%s</member></LoadBalancerArns></member>`, i, arn(i))
			}
			fmt.Fprintf(w, `<DescribeTargetGroupsResponse><DescribeTargetGroupsResult><TargetGroups>%s</TargetGroups>
				</DescribeTargetGroupsResult></DescribeTargetGroupsResponse>`, members.String())
		case "DescribeTargetHealth":
			if r.FormValue("TargetGroupArn") == denied {
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`)
				return
			}
			fmt.Fprint(w, `<DescribeTargetHealthResponse><DescribeTargetHealthResult><TargetHealthDescriptions><member>
				<TargetHealth><State>unhealthy</State></TargetHealth></member></TargetHealthDescriptions>
				</DescribeTargetHealthResult></DescribeTargetHealthResponse>`)
		default:
			replay(fake, w, r)
		}
	}))
	defer server.Close()
	connection := awsConnection()
	connection.Regions, connection.ResourceTypes = []string{"us-east-1"}, []string{"load_balancer"}
	account := signedIn(t, connection, server.URL)
	read := func() ([]Resource, *tracker) {
		tracker := newTracker()
		return awsRegion(context.Background(), connection, account, "us-east-1", tracker, awsFilter{}), tracker
	}

	resources, tracker := read()
	require.False(t, tracker.incomplete())
	byID := resourcesByID(resources)
	require.Len(t, byID, groups)
	for i := range groups {
		require.Equal(t, map[string]int{"unhealthy": 1}, byID[arn(i)].Targets, "load balancer %d", i)
		require.Empty(t, byID[arn(i)].Health)
	}

	denied = "tg-7"
	resources, tracker = read()
	byID = resourcesByID(resources)
	require.Nil(t, byID[arn(7)].Targets)
	require.Equal(t, HealthUnknown, byID[arn(7)].Health, "not healthy: nobody could look")
	require.True(t, tracker.incomplete())
	carried := CarryHealth([]Resource{{ID: arn(7), Type: awsLoadBalancerType,
		Targets: map[string]int{"unhealthy": 3}}}, resources)
	require.Equal(t, map[string]int{"unhealthy": 3}, resourcesByID(carried)[arn(7)].Targets, "the last known ones")
	require.Empty(t, resourcesByID(carried)[arn(7)].Health)
}

func Test_DiscoverAWS_AnotherAccountThanTheConnections_IsAnError_AndFailsTestAccess(t *testing.T) {
	isolateAWS(t)
	server := httptest.NewServer(newFakeAWS(t, nil))
	defer server.Close()
	connection := awsConnection()
	connection.ScopeID = "210987654321"

	result := Discover(context.Background(), connection, Options{AWSEndpoint: server.URL})
	use := result.Scan.Uses[spec.UseInventory]
	require.Equal(t, spec.UseError, use.State)
	require.Contains(t, use.Message, "signs in to AWS account 123456789012, but the connection is for account 210987654321")
	require.NotEmpty(t, result.Resources, "a saved connection's data doesn't stop")
	require.NotEmpty(t, result.Reads)
	for _, read := range result.Reads {
		require.Equal(t, "123456789012", read.AccountID, "it says nothing about the connection's own account")
	}
	own := Resource{ID: "i-own", AccountID: "210987654321", Region: "us-east-1", Type: "aws_ec2_instance"}
	require.Contains(t, resourcesByID(KeepUnread([]Resource{own}, result)), own.ID, "not deleted")

	result = Discover(context.Background(), connection, Options{AWSEndpoint: server.URL, Sample: true})
	require.Equal(t, spec.UseError, result.Scan.Uses[spec.UseInventory].State)
	require.Empty(t, result.Resources)

	for scope, id := range map[string]string{"account": "", "organization": "o-a1b2c3d4e5"} {
		connection.Scope, connection.ScopeID = scope, id
		result = Discover(context.Background(), connection, Options{AWSEndpoint: server.URL, Sample: true})
		require.Equal(t, spec.UseOK, result.Scan.Uses[spec.UseInventory].State, "%s %q", scope, id)
	}
}

func Test_TestCost_AnotherAccountThanTheConnections_Fails(t *testing.T) {
	isolateAWS(t)
	server := httptest.NewServer(newFakeAWS(t, nil))
	defer server.Close()
	connection := awsConnection()
	connection.ScopeID = "210987654321"
	connection.Cost = &spec.CostSettings{Source: "api", Scope: spec.CostScopeAccount}

	use := TestCost(context.Background(), connection, Options{AWSEndpoint: server.URL, Sample: true}, time.Now())

	require.Equal(t, spec.UseError, use.State)
	require.Contains(t, use.Message, "the connection is for account 210987654321")
}

func Test_DiscoverAWS_TooManyAccounts_SaysSo(t *testing.T) {
	isolateAWS(t)
	accounts := make([]string, maxOrgAccounts+1)
	fake := newFakeAWS(t, accounts)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("1000%08d", i)
		fake.denyRole[accounts[i]] = true
	}
	server := httptest.NewServer(fake)
	defer server.Close()
	connection := awsConnection()
	connection.Scope, connection.ScopeID = "organization", "o-a1b2c3d4e5"

	members, more, err := awsMemberAccounts(context.Background(), signedIn(t, connection, server.URL))
	require.NoError(t, err)
	require.True(t, more)
	require.Len(t, members, maxOrgAccounts)

	fake.accounts = accounts[:maxOrgAccounts]
	_, more, err = awsMemberAccounts(context.Background(), signedIn(t, connection, server.URL))
	require.NoError(t, err)
	require.False(t, more, "exactly at the limit is everything")
}

// The Site takes what is of an account missing from this list for gone.
func Test_EachAWSAccount_NamesTheAccounts_OnlyWhenItKnowsThemAll(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	server := httptest.NewServer(fake)
	defer server.Close()
	listed := func(scope, id string, only map[string]bool) []spec.CloudAccount {
		connection, tracker := awsConnection(), newTracker()
		connection.Scope, connection.ScopeID = scope, id
		eachAWSAccount(context.Background(), connection, Options{AWSEndpoint: server.URL}.prepared(), tracker, only,
			func(context.Context, awsAccount) {})
		return tracker.cloudAccounts()
	}

	require.Len(t, listed("account", "123456789012", nil), 1)
	require.Empty(t, listed("account", "210987654321", nil), "signed in to another account")

	fake.accounts = []string{"123456789012", "111122223333"}
	fake.denyRole["111122223333"] = true
	require.Len(t, listed("organization", "o-a1b2c3d4e5", nil), 2, "one without the role isn't gone")
	require.Empty(t, listed("organization", "o-a1b2c3d4e5", map[string]bool{"123456789012": true}), "a retry of one")

	for i := range maxOrgAccounts {
		id := fmt.Sprintf("1000%08d", i)
		fake.accounts, fake.denyRole[id] = append(fake.accounts, id), true
	}
	require.Empty(t, listed("organization", "o-a1b2c3d4e5", nil), "more than it reads")
}

func Test_Buckets_KnowTheirRegion(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bucket := strings.Contains(r.URL.Path, "contoso-logs") || strings.HasPrefix(r.Host, "contoso-logs")
		switch {
		case r.Method == http.MethodHead && bucket:
			w.Header().Set("X-Amz-Bucket-Region", "eu-west-1")
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodGet && bucket:
			// S3 answers a bucket's calls in its own region only.
			if !strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/s3/") {
				w.WriteHeader(http.StatusMovedPermanently)
				fmt.Fprint(w, `<Error><Code>PermanentRedirect</Code></Error>`)
				return
			}
			if r.URL.Query().Has("publicAccessBlock") {
				fmt.Fprint(w, `<PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls>
					</PublicAccessBlockConfiguration>`)
				return
			}
			fmt.Fprint(w, `<BucketLoggingStatus/>`)
		case r.Method == http.MethodGet:
			// S3 names regions only when the listing is paged.
			region := ""
			if r.URL.Query().Get("max-buckets") != "" {
				region = "<BucketRegion>eu-west-1</BucketRegion>"
			}
			fmt.Fprintf(w, `<ListAllMyBucketsResult><Buckets><Bucket><Name>contoso-logs</Name>%s</Bucket></Buckets>
				</ListAllMyBucketsResult>`, region)
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	account := signedIn(t, awsConnection(), server.URL)

	buckets := awsBuckets(context.Background(), account, newTracker())
	require.Len(t, buckets, 1)
	require.Equal(t, "eu-west-1", buckets[0].Region)

	for _, region := range []string{"eu-west-1", ""} {
		bucket := buckets[0]
		bucket.Region = region
		facts, ok := awsBucketFacts(context.Background(), account, bucket, true,
			func(action string, err error) bool {
				require.NoError(t, err, "%s with region %q", action, region)
				return true
			})
		require.True(t, ok)
		require.Equal(t, true, facts["block_public_acls"])
	}
}

func resourcesByID(resources []Resource) map[string]Resource {
	byID := make(map[string]Resource, len(resources))
	for _, resource := range resources {
		byID[resource.ID] = resource
	}
	return byID
}

// signedIn has no throttle, so tests with many calls stay fast.
func signedIn(t *testing.T, connection spec.CloudConnection, endpoint string) awsAccount {
	t.Helper()
	options := Options{AWSEndpoint: endpoint}
	base, err := awsBaseConfig(context.Background(), connection, options)
	require.NoError(t, err)
	account, err := awsSignIn(context.Background(), connection, base, connection.Identity, options)
	require.NoError(t, err)
	return account
}
