package synthetics_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"obzly/internal/features/synthetics"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

// A destination's API key belongs to a project, and a probe group may run in someone else's network.
func Test_ProbeConfig_OfADeletedGroupsRetirement_GivesNoOtherGroupItsKey(t *testing.T) {
	router, admin, _ := setup(t)
	contoso := createDestination(t, router, admin, "contoso")
	owner := createProbe(t, router, admin, "probe-emea-01", "aws-eu-west-1")
	stranger := createProbe(t, router, admin, "probe-apac-02", "aws-ap-south-1")
	sharing := createProbe(t, router, admin, "probe-emea-03", "aws-eu-west-3")

	create := func(request synthetics.CloudConnectionRequest) string {
		t.Helper()
		var view synthetics.CloudConnectionView
		test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
			http.StatusOK, &view)
		return view.ID.String()
	}
	request := awsRequest(owner.Probe.ID, contoso.ID)
	request.ScanTypes = []string{spec.UseInventory, spec.UseCost, spec.UsePosture}
	request.Cost = &spec.CostSettings{Source: spec.CostSourceAPI}
	deleted := create(request)
	request = awsRequest(sharing.Probe.ID, contoso.ID)
	request.Name = "Contoso-Shared"
	create(request)

	test_utils.MakeDeleteRequest(t, router, "/api/v1/cloud-connections/"+deleted, bearer(admin), http.StatusOK)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/synthetics/probes/"+owner.Probe.ID.String(), bearer(admin),
		http.StatusOK)

	config := func(token string) spec.ProbeConfig {
		t.Helper()
		response := probeRequest(t, router, token, "GET", "/api/v1/synthetics/probe/config", nil, nil, http.StatusOK)
		var config spec.ProbeConfig
		require.NoError(t, json.Unmarshal(response.Body, &config))
		return config
	}
	got := config(stranger.Token)
	require.Empty(t, got.Destinations, "the group never used this destination")
	require.Empty(t, got.RetiredCost)
	require.Empty(t, got.RetiredPosture)

	got = config(sharing.Token)
	require.Len(t, got.Destinations, 1)
	require.Len(t, got.RetiredCost, 1, "a group that has the key already tells the Site")
	require.Len(t, got.RetiredPosture, 1)
	require.Equal(t, deleted, got.RetiredCost[0].ConnectionID)
}
