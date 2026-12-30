package main

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/spec"
)

// fakeSite keeps the metric points it is sent, each as name and labels.
type fakeSite struct {
	*httptest.Server
	mu     sync.Mutex
	points []map[string]string
}

func Test_CloudHealth_SendsDeletedResourcesAsTerminated_AndWhatWasRead(t *testing.T) {
	var denied atomic.Bool
	aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		if denied.Load() {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code></Error></Errors></Response>`)
			return
		}
		if r.FormValue("Action") == "GetCallerIdentity" {
			fmt.Fprint(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account>
				</GetCallerIdentityResult></GetCallerIdentityResponse>`)
			return
		}
		fmt.Fprint(w, `<DescribeInstancesResponse><reservationSet/></DescribeInstancesResponse>`)
	}))
	defer aws.Close()
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	for name, value := range map[string]string{
		"AWS_CONFIG_FILE": empty, "AWS_SHARED_CREDENTIALS_FILE": empty, "AWS_PROFILE": "",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_ACCESS_KEY_ID": "AKIDTESTONLY",
		"AWS_SECRET_ACCESS_KEY": strings.Repeat("x", 20), "AWS_ENDPOINT_URL": aws.URL,
	} {
		t.Setenv(name, value)
	}
	site := newFakeSite(t)
	p := testProbe(t)
	p.api = &controlPlane{base: site.URL, token: "obz_prb_test", http: site.Client()}
	run := &cloudRun{p: p, destination: spec.Destination{ID: "d", OTLPURL: site.URL}, healthEvery: 15 * time.Minute,
		throttle: discovery.NewThrottle(), aws: discovery.NewAWSCache(), connection: spec.CloudConnection{
			ID: "conn-1", Provider: spec.ProviderAWS, Scope: "account", Access: spec.AccessProbe,
			Regions: []string{"us-east-1"}, ResourceTypes: []string{"ec2_instance"}, Uses: []string{spec.UseInventory},
		}}
	readAt := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)

	state := run.health(context.Background(), &cloudState{Scope: cloudScope(run.connection), Reads: []discovery.Read{{At: readAt}},
		Resources: []discovery.Resource{{Provider: spec.ProviderAWS, AccountID: "123456789012", Region: "us-east-1",
			Type: "aws_ec2_instance", ID: "i-0last", State: "running"}}})

	points := site.sent()
	require.Len(t, points, 2, "also when nothing is left")
	byName := map[string]map[string]string{points[0]["__name__"]: points[0], points[1]["__name__"]: points[1]}
	require.Equal(t, "i-0last", byName["cloud_resource_info"]["cloud_resource_id"])
	require.Equal(t, "terminated", byName["cloud_resource_info"]["cloud_resource_state"])
	require.Equal(t, "conn-1", byName["cloud_inventory_read_timestamp_seconds"]["cloud_connection_id"])
	require.Equal(t, readAt, state.Reads[0].At, "sent again with the next health scan")
	require.Len(t, p.loadCloudState(run.connection).Reads, 1, "and after a restart")

	denied.Store(true)
	state = run.health(context.Background(), state)
	require.Len(t, state.Resources, 1)
	for _, point := range site.sent() {
		if point["__name__"] == "cloud_resource_info" {
			require.Equal(t, "terminated", point["cloud_resource_state"], "a scan that can't read doesn't revive it")
		}
	}
}

func Test_LoadCloudState_FromAnOlderProbe_NamesClustersByTheirARN(t *testing.T) {
	p := testProbe(t)
	connection := spec.CloudConnection{ID: "conn-1", Provider: spec.ProviderAWS}
	p.saveCloudState(connection, &cloudState{Scope: cloudScope(connection), Resources: []discovery.Resource{
		{Type: "aws_eks_cluster", AccountID: "123456789012", Region: "us-east-1", ID: "prd"}}}, [32]byte{})

	require.Equal(t, "arn:aws:eks:us-east-1:123456789012:cluster/prd", p.loadCloudState(connection).Resources[0].ID,
		"else its first scan would call it deleted")
}

func Test_Apply_AConnectionThatLeavesADestination_TellsItsSite(t *testing.T) {
	first, second := newFakeSite(t), newFakeSite(t)
	config := func(destination string, uses ...string) *spec.ProbeConfig {
		c := testConfig()
		c.Destinations = []spec.Destination{{ID: "first", OTLPURL: first.URL}, {ID: "second", OTLPURL: second.URL}}
		if destination != "" {
			c.Cloud = []spec.CloudConnection{{ID: "conn-1", Name: "Contoso prod", Provider: spec.ProviderAWS,
				DestinationID: destination, Uses: uses}}
		}
		return c
	}
	removed := func(site *fakeSite) int {
		count := 0
		for _, point := range site.sent() {
			if point["cloud_connection_removed"] == "true" && point["cloud_connection_id"] == "conn-1" {
				count++
			}
		}
		return count
	}
	start := func(t *testing.T) *probe {
		p := testProbe(t)
		p.instance = "probe-0"
		t.Cleanup(func() { p.apply(context.Background(), nil, "") })
		p.apply(context.Background(), config("first", spec.UseInventory), "1")
		return p
	}

	p := start(t)
	renamed := config("first", spec.UseInventory)
	renamed.Cloud[0].Name = "Contoso production"
	p.apply(context.Background(), renamed, "2")
	p.apply(context.Background(), nil, "")
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, removed(first), "not for a change, a shutdown or a refused token")

	p = start(t)
	p.apply(context.Background(), config("second", spec.UseInventory), "2")
	require.Eventually(t, func() bool { return removed(first) == 1 }, 5*time.Second, 10*time.Millisecond)
	p.apply(context.Background(), config("second", spec.UseCost), "3")
	require.Eventually(t, func() bool { return removed(second) == 1 }, 5*time.Second, 10*time.Millisecond)

	p = start(t)
	p.apply(context.Background(), config(""), "2")
	require.Eventually(t, func() bool { return removed(first) == 2 }, 5*time.Second, 10*time.Millisecond)

	p = start(t)
	for i := 0; owner(cloudKey("conn-1"), p.members, p.instance) == p.instance; i++ {
		p.setMembers([]string{"probe-0", fmt.Sprintf("probe-%d", i)}, nil)
	}
	p.apply(context.Background(), config(""), "2")
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 2, removed(first), "the group's member that ran it does")
}

func newFakeSite(t *testing.T) *fakeSite {
	site := &fakeSite{}
	site.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			return
		}
		reader, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(reader)
		var request collectormetricsv1.ExportMetricsServiceRequest
		if proto.Unmarshal(data, &request) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		site.mu.Lock()
		defer site.mu.Unlock()
		for _, resource := range request.ResourceMetrics {
			for _, scope := range resource.ScopeMetrics {
				for _, metric := range scope.Metrics {
					for _, point := range metric.GetGauge().DataPoints {
						labels := map[string]string{"__name__": metric.Name}
						for _, attribute := range point.Attributes {
							labels[attribute.Key] = attribute.Value.GetStringValue()
						}
						site.points = append(site.points, labels)
					}
				}
			}
		}
	}))
	t.Cleanup(site.Close)
	return site
}

func (s *fakeSite) sent() []map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]string{}, s.points...)
}
