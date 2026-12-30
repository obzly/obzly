package synthetics_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/synthetics"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

func Test_CloudConnection_StopsReadingPosture_TheProbeTellsItsSite(t *testing.T) {
	router, admin, _ := setup(t)
	first, second := createDestination(t, router, admin, "first"), createDestination(t, router, admin, "second")
	probe := createProbe(t, router, admin, "probe-emea-01", "aws-eu-west-1")
	other := createProbe(t, router, admin, "probe-apac-02", "aws-ap-south-1")
	request := awsRequest(probe.Probe.ID, first.ID)
	request.ScanTypes = []string{spec.UseInventory, spec.UsePosture}
	var created synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
		http.StatusOK, &created)
	path := "/api/v1/cloud-connections/" + created.ID.String()
	update := func() {
		t.Helper()
		var view synthetics.CloudConnectionView
		test_utils.MakeGetRequestAndUnmarshal(t, router, path, bearer(admin), http.StatusOK, &view)
		request.Version = view.Version
		test_utils.MakePutRequest(t, router, path, bearer(admin), request, http.StatusOK)
	}
	require.Empty(t, retiredPosture(t, router, probe.Token))

	disabled := false
	request.Enabled = &disabled
	update()
	require.Empty(t, retiredPosture(t, router, probe.Token), "disabled may be enabled again")

	request.DestinationID = second.ID
	update()
	require.Equal(t, []spec.RetiredPosture{{ConnectionID: created.ID.String(), ConnectionName: request.Name,
		Provider: spec.ProviderAWS, DestinationID: first.ID.String()}}, retiredPosture(t, router, probe.Token))
	require.Empty(t, retiredPosture(t, router, other.Token), "another group's connection")

	request.DestinationID = first.ID
	update()
	retired := retiredPosture(t, router, probe.Token)
	require.Len(t, retired, 1, "moved back: only the second one is left behind")
	require.Equal(t, second.ID.String(), retired[0].DestinationID)

	request.ScanTypes = []string{spec.UseInventory}
	update()
	require.Len(t, retiredPosture(t, router, probe.Token), 2)

	request.ScanTypes = []string{spec.UseInventory, spec.UsePosture}
	update()
	require.Len(t, retiredPosture(t, router, probe.Token), 1)

	test_utils.MakeDeleteRequest(t, router, path, bearer(admin), http.StatusOK)
	require.Len(t, retiredPosture(t, router, probe.Token), 2)
}

// A new destination for the same project is how an API key is replaced.
func Test_CloudConnection_MovedToAnotherDestinationOfTheSameProject_IsNotRetired(t *testing.T) {
	router, admin, _ := setup(t)
	project := uuid.NewString()
	destination := func(name, project string) synthetics.Destination {
		var created synthetics.Destination
		test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/synthetics/destinations", bearer(admin),
			synthetics.DestinationRequest{Name: name, SiteID: "site-a", ProjectID: project,
				OTLPURL: "https://site-a.example.com", APIKey: "lb_destination_key_1234"}, // gitleaks:allow (test fixture)
			http.StatusOK, &created)
		return created
	}
	before, after := destination("old key", project), destination("new key", project)
	unknown, elsewhere := destination("no project noted", ""), destination("other project", uuid.NewString())
	probe := createProbe(t, router, admin, "probe-emea-01", "aws-eu-west-1")
	request := awsRequest(probe.Probe.ID, before.ID)
	request.ScanTypes = []string{spec.UseInventory, spec.UsePosture}
	var view synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
		http.StatusOK, &view)
	path := "/api/v1/cloud-connections/" + view.ID.String()
	moveTo := func(destination synthetics.Destination) {
		t.Helper()
		test_utils.MakeGetRequestAndUnmarshal(t, router, path, bearer(admin), http.StatusOK, &view)
		request.Version, request.DestinationID = view.Version, destination.ID
		test_utils.MakePutRequest(t, router, path, bearer(admin), request, http.StatusOK)
	}

	moveTo(after)
	require.Empty(t, retiredPosture(t, router, probe.Token), "the same project still gets its findings")
	moveTo(unknown)
	require.Empty(t, retiredPosture(t, router, probe.Token), "may be the same project")
	moveTo(elsewhere)
	require.Len(t, retiredPosture(t, router, probe.Token), 2, "both destinations of the project it left")

	test_utils.MakeDeleteRequest(t, router, path, bearer(admin), http.StatusOK)
	require.Len(t, retiredPosture(t, router, probe.Token), 4)
}

func retiredPosture(t *testing.T, router *gin.Engine, token string) []spec.RetiredPosture {
	t.Helper()
	response := probeRequest(t, router, token, "GET", "/api/v1/synthetics/probe/config", nil, nil, http.StatusOK)
	var config spec.ProbeConfig
	require.NoError(t, json.Unmarshal(response.Body, &config))
	destinations := map[string]bool{}
	for _, destination := range config.Destinations {
		destinations[destination.ID] = true
	}
	for _, item := range config.RetiredPosture {
		require.True(t, destinations[item.DestinationID], "the probe gets the destination too")
	}
	return config.RetiredPosture
}
