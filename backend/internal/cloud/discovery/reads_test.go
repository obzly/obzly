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

	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

func Test_Discover_SaysWhatItReadCompletely(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, []string{"123456789012", "210987654321"})
	server := httptest.NewServer(fake)
	defer server.Close()
	options := Options{AWSEndpoint: server.URL}
	connection := awsConnection()
	connection.Scope = "organization"
	before := time.Now().UTC()

	result := Discover(context.Background(), connection, options)
	require.Len(t, result.Reads, 1, "every call answered: all of the connection")
	require.Empty(t, result.Reads[0].AccountID)
	require.Empty(t, result.Reads[0].Types)
	require.False(t, result.Reads[0].At.Before(before))
	require.Equal(t, result.Scan.StartedAt, result.Reads[0].At, "from before it listed anything")

	fake.denyRole["210987654321"] = true
	result = Discover(context.Background(), connection, options)
	require.Len(t, result.Reads, 1, "not the account it couldn't sign in to")
	require.Equal(t, "123456789012", result.Reads[0].AccountID)
	require.Equal(t, []string{"aws_ec2_instance"}, result.Reads[0].Types)

	options.Sample = true
	require.Empty(t, Discover(context.Background(), connection, options).Reads, "Test access reads a sample")
}

func Test_Complete_LeavesOutFailedAndCappedListings(t *testing.T) {
	at := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	capped := newTracker()
	capped.cap()
	require.Empty(t, capped.complete(spec.ProviderAWS, at))
	failed := newTracker()
	failed.read(Read{AccountID: "123456789012"})
	failed.fail(fmt.Errorf("couldn't sign in"))
	require.Empty(t, failed.complete(spec.ProviderAWS, at))
	azure := newTracker()
	require.Empty(t, azure.complete(spec.ProviderAzure, at), "an empty Azure answer may be lost access")
	azure.read(Read{AccountID: "33333333-3333-3333-3333-333333333333"})
	require.Equal(t, []Read{{AccountID: "33333333-3333-3333-3333-333333333333", At: at}},
		azure.complete(spec.ProviderAzure, at))
}

func Test_AWSAccountReads_NameEachTypeOnce(t *testing.T) {
	reads := awsAccountReads("123456789012", map[string][]string{
		"us-east-1": {"aws_ec2_instance", "aws_rds_instance"}, "eu-west-1": {"aws_ec2_instance"},
	}, true, true)
	require.Equal(t, []Read{
		{AccountID: "123456789012", Types: []string{"aws_ec2_instance", "aws_s3_bucket"}},
		{AccountID: "123456789012", Region: "us-east-1", Types: []string{"aws_rds_instance"}},
	}, reads)

	// The regions couldn't be listed: nothing is known of the others.
	require.Equal(t, []Read{{AccountID: "123456789012", Region: "us-east-1", Types: []string{"aws_ec2_instance"}}},
		awsAccountReads("123456789012", map[string][]string{"us-east-1": {"aws_ec2_instance"}}, false, false))
}

func Test_CheckHealth_ReportsDeletedResources_OnlyWhereTheListingWorked(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	fake.instances = []string{}
	describeFails := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/clusters":
			_, _ = w.Write([]byte(`{"clusters":["prd"]}`))
		case strings.HasPrefix(r.URL.Path, "/clusters/"):
			if describeFails {
				w.Header().Set("X-Amzn-ErrorType", "AccessDeniedException")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"not authorized"}`))
				return
			}
			_, _ = w.Write([]byte(`{"cluster":{"name":"prd","arn":"arn:prd-new","status":"ACTIVE"}}`))
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	connection := awsConnection()
	connection.ResourceTypes = []string{"ec2_instance", "eks_cluster"}
	known := []Resource{
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "ap-south-1", Type: "aws_ec2_instance",
			ID: "i-0gone", State: "running", Health: HealthUnhealthy},
		{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "ap-south-1", Type: "aws_eks_cluster",
			ID: "arn:prd", State: "active"},
	}

	result := CheckHealth(context.Background(), connection, known, Options{AWSEndpoint: server.URL})
	require.Len(t, result.Resources, 1, "a cluster that can't be described is still there")
	require.Equal(t, "arn:prd", result.Resources[0].ID)
	require.Len(t, result.Gone, 1)
	require.Equal(t, "i-0gone", result.Gone[0].ID)
	require.Equal(t, "terminated", result.Gone[0].State)
	require.Empty(t, result.Gone[0].Health)

	describeFails = false
	result = CheckHealth(context.Background(), connection, known, Options{AWSEndpoint: server.URL})
	require.Len(t, result.Gone, 2)
}

func Test_CheckHealthAzure_AnEmptyAnswer_DeletesNothing(t *testing.T) {
	azure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"arm-token","data":[]}`))
	}))
	defer azure.Close()
	connection := spec.CloudConnection{
		Provider: spec.ProviderAzure, Scope: "subscription", ScopeID: "33333333-3333-3333-3333-333333333333",
		Access: spec.AccessProbe, Uses: []string{spec.UseInventory},
	}
	options := Options{AzureIMDS: azure.URL, AzureManagement: azure.URL}

	result := CheckHealth(context.Background(), connection,
		[]Resource{{Provider: spec.ProviderAzure, Type: "azure_virtual_machine", ID: "/vm-1"}}, options)
	require.Len(t, result.Resources, 1)
	require.NotZero(t, result.Resources[0].UnreadSince)
	require.Equal(t, spec.UseNeedsPermission, result.Scan.Uses[spec.UseInventory].State)
	require.Empty(t, result.Gone, "the identity may have lost its access")
	require.Empty(t, Discover(context.Background(), connection, options).Reads)
}

func Test_Gauges_SendTargetCountsAtZero_OnlyWhereTheyWereRead(t *testing.T) {
	targets := func(resource Resource) map[string]float64 {
		counts := map[string]float64{}
		for _, gauge := range Gauges(spec.CloudConnection{ID: "conn-1"}, []Resource{resource}, 900) {
			if gauge.Name == "cloud_lb_targets" {
				counts[gauge.Labels["health"]] = gauge.Value
			}
		}
		return counts
	}
	require.Equal(t, map[string]float64{"healthy": 2, "unhealthy": 0},
		targets(Resource{ID: "lb", Targets: map[string]int{"healthy": 2}}))
	require.Equal(t, map[string]float64{"healthy": 0, "unhealthy": 0},
		targets(Resource{ID: "lb", Targets: map[string]int{}}), "its last target left")
	require.Empty(t, targets(Resource{ID: "lb"}))
}

func Test_LoadBalancerTargets_ThatCouldntBeRead_KeepTheLastOnes(t *testing.T) {
	isolateAWS(t)
	fake := newFakeAWS(t, nil)
	fake.loadBalancer = "arn:aws:elasticloadbalancing:ap-south-1:123456789012:loadbalancer/app/web/1"
	deny, noGroups := "DescribeTargetHealth", false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.FormValue("Action")
		switch {
		case action == deny:
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`)
		case action == "DescribeTargetGroups" && noGroups:
			fmt.Fprint(w, `<DescribeTargetGroupsResponse><DescribeTargetGroupsResult><TargetGroups/>
				</DescribeTargetGroupsResult></DescribeTargetGroupsResponse>`)
		default:
			replay(fake, w, r)
		}
	}))
	defer server.Close()
	connection := awsConnection()
	connection.ResourceTypes = []string{"load_balancer"}
	known := []Resource{{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "ap-south-1",
		Type: "aws_load_balancer", ID: fake.loadBalancer, State: "active", Targets: map[string]int{"unhealthy": 2}}}
	read := func() map[string]int {
		result := CheckHealth(context.Background(), connection, known, Options{AWSEndpoint: server.URL})
		require.Len(t, result.Resources, 1)
		return result.Resources[0].Targets
	}

	require.Equal(t, map[string]int{"unhealthy": 2}, read(), "denied: not known to be better")
	deny = "DescribeTargetGroups"
	require.Equal(t, map[string]int{"unhealthy": 2}, read())
	deny = ""
	require.Equal(t, map[string]int{"healthy": 1}, read())
	noGroups = true
	require.Equal(t, map[string]int{}, read(), "its last target group is gone")
}

func Test_ReadGauges_NameTheirScope(t *testing.T) {
	at := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	connection := spec.CloudConnection{ID: "conn-1", Provider: spec.ProviderAWS}
	require.Equal(t, []report.Gauge{
		{Name: "cloud_inventory_read_timestamp_seconds", Value: float64(at.Unix()), Labels: map[string]string{
			"cloud_connection_id": "conn-1", "cloud_provider": "aws"}},
		{Name: "cloud_inventory_read_timestamp_seconds", Value: float64(at.Unix()), Labels: map[string]string{
			"cloud_connection_id": "conn-1", "cloud_provider": "aws", "cloud_account_id": "123456789012",
			"cloud_region": "us-east-1", "cloud_resource_types": "aws_ec2_instance,aws_rds_instance"}},
	}, ReadGauges(connection, []Read{{At: at}, {AccountID: "123456789012", Region: "us-east-1",
		Types: []string{"aws_ec2_instance", "aws_rds_instance"}, At: at}}))
	nothing := ReadGauges(connection, nil)
	require.Len(t, nothing, 1, "the Site learns that this probe would tell")
	require.Zero(t, nothing[0].Value)
	require.Equal(t, "true", RemovedGauge(connection, at).Labels["cloud_connection_removed"])
}

// replay hands fake a request whose form was already read.
func replay(fake *fakeAWS, w http.ResponseWriter, r *http.Request) {
	copied := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(r.PostForm.Encode()))
	copied.Header = r.Header
	fake.ServeHTTP(w, copied)
}
