package synthetics_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/synthetics"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

func Test_CloudConnection_CostUse_Validated_SentToTheProbeWithTrackedTags_AndViaBlocksDeletes(t *testing.T) {
	router, admin, member := setup(t)
	destination := createDestination(t, router, admin, "cloud")
	probe := createProbe(t, router, admin, "probe-apac-01", "aws-ap-south-1")
	payer := awsRequest(probe.Probe.ID, destination.ID)
	payer.Name, payer.ScanTypes = "Contoso-Payer", []string{spec.UseInventory, spec.UseCost}
	payer.Cost = &spec.CostSettings{Scope: spec.CostScopeBilling, Source: spec.CostSourceAuto,
		Export: &spec.CostExport{Bucket: "contoso-billing-exports", Prefix: "/focus/", Region: "us-east-1"}}

	for name, broken := range map[string]func(*spec.CostSettings){
		"bucket":                   func(c *spec.CostSettings) { c.Export.Bucket = "Bad_Bucket" },
		"source":                   func(c *spec.CostSettings) { c.Source = "cache" },
		"scope":                    func(c *spec.CostSettings) { c.Scope = "everything" },
		"via nothing":              func(c *spec.CostSettings) { c.Scope = spec.CostScopeVia },
		"refresh too often":        func(c *spec.CostSettings) { c.RefreshHours = 2 },
		"export only, no location": func(c *spec.CostSettings) { c.Source, c.Export = spec.CostSourceExport, nil },
	} {
		invalid := payer
		settings := *payer.Cost
		export := *payer.Cost.Export
		settings.Export = &export
		broken(&settings)
		invalid.Cost = &settings
		test_utils.MakePostRequest(t, router, "/api/v1/cloud-connections", bearer(admin), invalid,
			http.StatusBadRequest)
		_ = name
	}

	var created synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), payer,
		http.StatusOK, &created)
	require.Equal(t, "focus", created.Cost.Export.Prefix, "slashes trimmed")
	require.Equal(t, spec.DefaultCostRefreshHours, created.Cost.RefreshHours)

	memberAccount := awsRequest(probe.Probe.ID, destination.ID)
	memberAccount.Name, memberAccount.ScopeID = "Contoso-Prod", "444455556666"
	memberAccount.Identity = "arn:aws:iam::444455556666:role/obzly-readonly"
	memberAccount.ScanTypes = []string{spec.UseInventory, spec.UseCost}
	memberAccount.Cost = &spec.CostSettings{Scope: spec.CostScopeVia, ViaConnectionID: created.ID.String()}
	var memberView synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), memberAccount,
		http.StatusOK, &memberView)
	require.Nil(t, memberView.Cost.Export, "via reads nothing itself")

	notBilling := memberAccount
	notBilling.Name, notBilling.Cost = "Contoso-Dev", &spec.CostSettings{Scope: spec.CostScopeVia,
		ViaConnectionID: memberView.ID.String()}
	test_utils.MakePostRequest(t, router, "/api/v1/cloud-connections", bearer(admin), notBilling,
		http.StatusBadRequest)

	test_utils.MakePutRequest(t, router, "/api/v1/cloud-connections/cost-settings", bearer(member),
		synthetics.CloudCostSettings{TrackedTags: []string{"team"}}, http.StatusForbidden)
	test_utils.MakePutRequest(t, router, "/api/v1/cloud-connections/cost-settings", bearer(admin),
		synthetics.CloudCostSettings{TrackedTags: []string{"bad<tag>"}}, http.StatusBadRequest)
	var settings synthetics.CloudCostSettings
	test_utils.MakePutRequestAndUnmarshal(t, router, "/api/v1/cloud-connections/cost-settings", bearer(admin),
		synthetics.CloudCostSettings{TrackedTags: []string{"team", " env ", "team"}}, http.StatusOK, &settings)
	require.Equal(t, []string{"team", "env"}, settings.TrackedTags)
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/cloud-connections/cost-settings", bearer(member),
		http.StatusOK, &settings)
	require.Equal(t, []string{"team", "env"}, settings.TrackedTags)

	response := probeRequest(t, router, probe.Token, "GET", "/api/v1/synthetics/probe/config", nil, nil,
		http.StatusOK)
	var config spec.ProbeConfig
	require.NoError(t, json.Unmarshal(response.Body, &config))
	byName := map[string]spec.CloudConnection{}
	for _, connection := range config.Cloud {
		byName[connection.Name] = connection
	}
	require.Equal(t, []string{"team", "env"}, byName["Contoso-Payer"].Cost.TrackedTags)
	require.Equal(t, "contoso-billing-exports", byName["Contoso-Payer"].Cost.Export.Bucket)
	require.Equal(t, spec.CostScopeVia, byName["Contoso-Prod"].Cost.Scope)

	cost := spec.CloudScan{Kind: spec.ScanCost, Uses: map[string]spec.UseResult{spec.UseCost: {State: spec.UseOK}},
		StartedAt: time.Now().UTC(), Cost: &spec.CostScanInfo{Source: spec.CostSourceExport, Rows: 1234}}
	probeRequest(t, router, probe.Token, "POST", "/api/v1/synthetics/probe/cloud/"+created.ID.String()+"/scan",
		cost, nil, http.StatusOK)
	var view synthetics.CloudConnectionView
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/cloud-connections/"+created.ID.String(),
		bearer(admin), http.StatusOK, &view)
	require.Equal(t, 1234, view.Status.LastCost.Cost.Rows)
	require.Nil(t, view.Status.LastScan, "a cost refresh isn't a discovery")

	test_utils.MakeDeleteRequest(t, router, "/api/v1/cloud-connections/"+created.ID.String(), bearer(admin),
		http.StatusConflict)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/cloud-connections/"+memberView.ID.String(), bearer(admin),
		http.StatusOK)
	test_utils.MakeDeleteRequest(t, router, "/api/v1/cloud-connections/"+created.ID.String(), bearer(admin),
		http.StatusOK)
}

func Test_CloudConnection_AWSExportBucketWithoutPrefix_ReturnsBadRequest(t *testing.T) {
	router, admin, _ := setup(t)
	destination := createDestination(t, router, admin, "cloud")
	probe := createProbe(t, router, admin, "probe-apac-02", "aws-ap-south-1")
	request := awsRequest(probe.Probe.ID, destination.ID)
	request.Name, request.ScanTypes = "Contoso-Billing", []string{spec.UseInventory, spec.UseCost}

	// An empty prefix would make the role's export statements cover the whole bucket.
	for _, prefix := range []string{"", "  ", "/"} {
		request.Cost = &spec.CostSettings{Source: spec.CostSourceAuto,
			Export: &spec.CostExport{Bucket: "contoso-billing-exports", Prefix: prefix}}
		response := test_utils.MakePostRequest(t, router, "/api/v1/cloud-connections", bearer(admin), request,
			http.StatusBadRequest)
		require.Contains(t, string(response.Body), "export prefix is required", "prefix %q", prefix)
	}

	request.Cost = &spec.CostSettings{Source: spec.CostSourceAuto, Export: &spec.CostExport{Prefix: ""}}
	var created synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
		http.StatusOK, &created)
	require.Nil(t, created.Cost.Export, "no bucket, no export: the API needs no prefix")
	test_utils.MakeDeleteRequest(t, router, "/api/v1/cloud-connections/"+created.ID.String(), bearer(admin),
		http.StatusOK)
}

func Test_CloudConnection_ThatStopsReadingCost_IsReportedToItsProbeGroup_UntilItReadsAgain(t *testing.T) {
	router, admin, _ := setup(t)
	first := createDestination(t, router, admin, "cloud")
	second := createDestination(t, router, admin, "cloud-emea")
	probe := createProbe(t, router, admin, "probe-emea-01", "aws-eu-west-1")
	other := createProbe(t, router, admin, "probe-emea-02", "aws-eu-west-2")
	retired := func(token string) []spec.RetiredCost {
		response := probeRequest(t, router, token, "GET", "/api/v1/synthetics/probe/config", nil, nil, http.StatusOK)
		var config spec.ProbeConfig
		require.NoError(t, json.Unmarshal(response.Body, &config))
		for _, item := range config.RetiredCost {
			require.True(t, slices.ContainsFunc(config.Destinations, func(d spec.Destination) bool {
				return d.ID == item.DestinationID
			}), "the probe needs the destination's key")
		}
		return config.RetiredCost
	}
	request := awsRequest(probe.Probe.ID, first.ID)
	request.Name, request.ScanTypes = "Contoso-Shared", []string{spec.UseInventory, spec.UseCost}
	request.Cost = &spec.CostSettings{Source: spec.CostSourceAPI}
	var view synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
		http.StatusOK, &view)
	path := "/api/v1/cloud-connections/" + view.ID.String()
	update := func(change func(*synthetics.CloudConnectionRequest)) {
		change(&request)
		request.Version = view.Version
		test_utils.MakePutRequestAndUnmarshal(t, router, path, bearer(admin), request, http.StatusOK, &view)
	}
	require.Empty(t, retired(probe.Token))

	update(func(r *synthetics.CloudConnectionRequest) { r.Name = "Contoso-Core" })
	require.Empty(t, retired(probe.Token), "a rename stops nothing")

	update(func(r *synthetics.CloudConnectionRequest) { r.DestinationID = second.ID })
	require.Equal(t, []spec.RetiredCost{{ConnectionID: view.ID.String(), DestinationID: first.ID.String()}},
		retired(probe.Token))
	require.Empty(t, retired(other.Token), "one group tells the Site")

	update(func(r *synthetics.CloudConnectionRequest) { r.DestinationID = first.ID })
	require.Equal(t, []spec.RetiredCost{{ConnectionID: view.ID.String(), DestinationID: second.ID.String()}},
		retired(probe.Token), "it reads into the first again")

	update(func(r *synthetics.CloudConnectionRequest) { r.ScanTypes, r.Cost = []string{spec.UseInventory}, nil })
	require.Len(t, retired(probe.Token), 2)

	update(func(r *synthetics.CloudConnectionRequest) {
		r.ScanTypes, r.Cost = []string{spec.UseInventory, spec.UseCost}, &spec.CostSettings{Source: spec.CostSourceAPI}
	})
	require.Len(t, retired(probe.Token), 1)
	test_utils.MakeDeleteRequest(t, router, path, bearer(admin), http.StatusOK)
	require.Len(t, retired(probe.Token), 2)
}

func Test_CloudConnection_MovedToAnotherDestinationOfTheSameProject_KeepsItsCost(t *testing.T) {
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
	request.ScanTypes = []string{spec.UseInventory, spec.UseCost}
	request.Cost = &spec.CostSettings{Source: spec.CostSourceAPI}
	var view synthetics.CloudConnectionView
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/cloud-connections", bearer(admin), request,
		http.StatusOK, &view)
	path := "/api/v1/cloud-connections/" + view.ID.String()
	retiredAfterMove := func(to synthetics.Destination) []spec.RetiredCost {
		t.Helper()
		request.Version, request.DestinationID = view.Version, to.ID
		test_utils.MakePutRequestAndUnmarshal(t, router, path, bearer(admin), request, http.StatusOK, &view)
		response := probeRequest(t, router, probe.Token, "GET", "/api/v1/synthetics/probe/config", nil, nil,
			http.StatusOK)
		var config spec.ProbeConfig
		require.NoError(t, json.Unmarshal(response.Body, &config))
		return config.RetiredCost
	}

	require.Empty(t, retiredAfterMove(after), "the same project still gets its cost")
	require.Empty(t, retiredAfterMove(unknown), "may be the same project")
	require.Len(t, retiredAfterMove(elsewhere), 2, "both destinations of the project it left")
}
