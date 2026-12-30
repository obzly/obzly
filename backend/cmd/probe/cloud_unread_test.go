package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/spec"
)

func Test_CloudInventory_ARegionThatCouldntBeRead_KeepsItsResources_ThenStopsSendingThem(t *testing.T) {
	var denied atomic.Bool
	aws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/xml")
		region := "us-east-1"
		if strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/") {
			region = "eu-west-1"
		}
		switch {
		case r.FormValue("Action") == "GetCallerIdentity":
			fmt.Fprint(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account>
				</GetCallerIdentityResult></GetCallerIdentityResponse>`)
		case region == "eu-west-1" && denied.Load():
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<Response><Errors><Error><Code>UnauthorizedOperation</Code></Error></Errors></Response>`)
		case r.FormValue("Action") == "DescribeInstanceStatus":
			fmt.Fprint(w, `<DescribeInstanceStatusResponse/>`)
		default:
			fmt.Fprintf(w, `<DescribeInstancesResponse><reservationSet><item><instancesSet><item>
				<instanceId>i-%s</instanceId><instanceState><name>running</name></instanceState>
				</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`, region)
		}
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
			Regions: []string{"us-east-1", "eu-west-1"}, ResourceTypes: []string{"ec2_instance"},
			Uses: []string{spec.UseInventory},
		}}
	sent := func() map[string]string {
		states := map[string]string{}
		for _, point := range site.sent() {
			if point["__name__"] == "cloud_resource_info" {
				states[point["cloud_resource_id"]] = point["cloud_resource_state"]
			}
		}
		site.mu.Lock()
		site.points = nil
		site.mu.Unlock()
		return states
	}
	both := map[string]string{"i-us-east-1": "running", "i-eu-west-1": "running"}

	state, again := run.inventory(context.Background(), nil)
	require.False(t, again)
	require.Equal(t, both, sent())

	denied.Store(true)
	state, again = run.inventory(context.Background(), state)
	require.True(t, again, "looks again soon")
	require.Len(t, state.Resources, 2, "a region that can't be read isn't empty")
	require.Equal(t, both, sent(), "a blip doesn't show")

	for i := range state.Resources {
		if !state.Resources[i].UnreadSince.IsZero() {
			state.Resources[i].UnreadSince = time.Now().UTC().Add(-time.Hour)
		}
	}
	state, again = run.inventory(context.Background(), state)
	require.False(t, again, "back to the normal interval")
	require.Len(t, state.Resources, 2)
	require.Equal(t, map[string]string{"i-us-east-1": "running"}, sent(), "neither as running nor as terminated")
	require.Len(t, p.loadCloudState(run.connection).Resources, 2, "still known after a restart")

	denied.Store(false)
	state = run.health(context.Background(), state)
	require.Equal(t, both, sent(), "read again")
	for _, resource := range state.Resources {
		require.Zero(t, resource.UnreadSince)
	}
}
