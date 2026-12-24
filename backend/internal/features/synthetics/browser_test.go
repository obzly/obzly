package synthetics_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/synthetics"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

func Test_BrowserChecks_GoOnlyToInstancesWithABrowser(t *testing.T) {
	router, admin, _ := browserSetup(t)
	destination := createDestination(t, router, admin, "results")
	createCheck(t, router, admin, httpCheckRequest("API", destination.ID))
	created := createCheck(t, router, admin, browserCheckRequest("Shop", destination.ID, "office-blr"))
	assert.Equal(t, 300, created.IntervalSeconds)
	assert.Equal(t, 30, created.Definition.TimeoutSeconds)
	probe := createProbe(t, router, admin, "probe-blr", "office-blr")

	config := func(instance, capabilities string) (names []string, etag, members string) {
		response := probeRequest(t, router, probe.Token, http.MethodGet, "/api/v1/synthetics/probe/config", nil,
			map[string]string{spec.HeaderInstance: instance, spec.HeaderCapabilities: capabilities}, http.StatusOK)
		var config spec.ProbeConfig
		require.NoError(t, json.Unmarshal(response.Body, &config))
		for _, check := range config.Checks {
			names = append(names, check.Name)
		}
		return names, response.Headers.Get("ETag"), response.Headers.Get(spec.HeaderBrowserMembers)
	}
	plain, plainTag, members := config("plain", "")
	assert.Equal(t, []string{"API"}, plain)
	assert.Empty(t, members)
	capable, capableTag, members := config("chrome", "browser")
	assert.ElementsMatch(t, []string{"API", "Shop"}, capable)
	assert.NotEqual(t, plainTag, capableTag, "a cached config of one kind isn't valid for the other")
	assert.Equal(t, "chrome", members)

	// An instance whose browser stopped working gives its checks up at once.
	lost, _, members := config("chrome", "")
	assert.Equal(t, []string{"API"}, lost)
	assert.Empty(t, members)
}

func Test_ProbeGroup_SaysWhyAnInstancesBrowserDoesntWork(t *testing.T) {
	router, admin, _ := browserSetup(t)
	probe := createProbe(t, router, admin, "probe-blr", "office-blr")
	browsers := func(capabilities, reported string) []spec.BrowserStatus {
		probeRequest(t, router, probe.Token, http.MethodGet, "/api/v1/synthetics/probe/config", nil, map[string]string{
			spec.HeaderInstance: "one", spec.HeaderCapabilities: capabilities, spec.HeaderBrowsers: reported,
		}, http.StatusOK)
		var probes []synthetics.ProbeView
		test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/synthetics/probes", bearer(admin), http.StatusOK, &probes)
		for _, view := range probes {
			if view.Location == "office-blr" {
				require.Len(t, view.Members, 1)
				return view.Members[0].Browsers
			}
		}
		t.Fatal("no such probe group")
		return nil
	}
	assert.Equal(t, []spec.BrowserStatus{}, browsers("", ""), "a probe from before v1.3.1, or without a browser")
	assert.Equal(t, []spec.BrowserStatus{{Name: "chromium", Problem: "sandbox"}}, browsers("", "chromium;problem=sandbox"))
	assert.Equal(t, []spec.BrowserStatus{{Name: "chromium", Version: "Chrome/160.0"}},
		browsers("browser", "chromium;version=Chrome/160.0"), "a change shows at once")
}

func Test_BrowserCheck_ListsChosenLocationsWithoutABrowser(t *testing.T) {
	router, admin, _ := browserSetup(t)
	destination := createDestination(t, router, admin, "results")
	chosen := createCheck(t, router, admin, browserCheckRequest("Shop", destination.ID, "office-blr", "office-nyc"))
	everywhere := createCheck(t, router, admin, browserCheckRequest("Blog", destination.ID))
	blr := createProbe(t, router, admin, "probe-blr", "office-blr")
	nyc := createProbe(t, router, admin, "probe-nyc", "office-nyc")
	gaps := func(id uuid.UUID, token string) []string {
		var view synthetics.CheckView
		test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/synthetics/checks/"+id.String(), bearer(token),
			http.StatusOK, &view)
		return view.NoBrowserAt
	}
	poll := func(token, capabilities string) {
		probeRequest(t, router, token, http.MethodGet, "/api/v1/synthetics/probe/config", nil,
			map[string]string{spec.HeaderInstance: "one", spec.HeaderCapabilities: capabilities}, http.StatusOK)
	}
	poll(blr.Token, "")
	poll(nyc.Token, "")
	assert.Equal(t, []string{"office-blr", "office-nyc"}, gaps(chosen.ID, readerFor(t, destination)))
	assert.ElementsMatch(t, []string{"office-blr", "office-nyc"}, gaps(everywhere.ID, admin))

	poll(blr.Token, "browser")
	assert.Equal(t, []string{"office-nyc"}, gaps(chosen.ID, admin))
	assert.Empty(t, gaps(everywhere.ID, admin), "it runs where there is a browser")
	var probes []synthetics.ProbeView
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/synthetics/probes", bearer(admin), http.StatusOK, &probes)
	for _, probe := range probes {
		assert.Equal(t, probe.Location == "office-blr", probe.Browser, probe.Location)
	}
}

func Test_BrowserTest_IsTakenOnlyByAnInstanceWithABrowser(t *testing.T) {
	router, admin, _ := browserSetup(t)
	probe := createProbe(t, router, admin, "probe-blr", "office-blr")
	next := func(capabilities string, status int) *test_utils.TestResponse {
		return probeRequest(t, router, probe.Token, http.MethodGet, "/api/v1/synthetics/probe/tasks?wait=1", nil,
			map[string]string{spec.HeaderInstance: "i-" + capabilities, spec.HeaderCapabilities: capabilities}, status)
	}
	start := func() synthetics.TestRun {
		var run synthetics.TestRun
		test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/synthetics/tests", bearer(admin),
			synthetics.TestRequest{Check: browserCheckRequest("Draft", uuid.Nil), Locations: []string{"office-blr"}},
			http.StatusOK, &run)
		require.Len(t, run.Tasks, 1)
		return run
	}
	next("", http.StatusNoContent)
	assert.Equal(t, synthetics.TaskNoBrowser, start().Tasks[0].Status)

	next("browser", http.StatusNoContent)
	run := start()
	require.Equal(t, synthetics.TaskQueued, run.Tasks[0].Status)
	next("", http.StatusNoContent)
	var task spec.Task
	require.NoError(t, json.Unmarshal(next("browser", http.StatusOK).Body, &task))
	assert.Equal(t, run.Tasks[0].ID, task.ID)

	// A result with the largest screenshot fits.
	probeRequest(t, router, probe.Token, http.MethodPost, "/api/v1/synthetics/probe/tasks/"+task.ID+"/result",
		spec.RunResult{Browser: &spec.BrowserResult{Screenshot: make([]byte, spec.MaxScreenshotBytes)}}, nil, http.StatusOK)
}

func Test_BrowserTest_FromTheControlPlane_IsRefused(t *testing.T) {
	router, admin, _ := browserSetup(t)
	response := test_utils.MakePostRequest(t, router, "/api/v1/synthetics/tests", bearer(admin),
		synthetics.TestRequest{Check: browserCheckRequest("Draft", uuid.Nil), FromControlPlane: true}, http.StatusBadRequest)
	assert.Contains(t, string(response.Body), "run on probes only")
}

func Test_BrowserCheck_ScreenshotEveryRun_ReachesReadersAndProbes(t *testing.T) {
	router, admin, _ := browserSetup(t)
	destination := createDestination(t, router, admin, "results")
	request := browserCheckRequest("Shop", destination.ID, "office-blr")
	request.Definition.Browser = &spec.BrowserOptions{ScreenshotEveryRun: true}
	created := createCheck(t, router, admin, request)
	probe := createProbe(t, router, admin, "probe-blr", "office-blr")

	// Readers' summary has it, so the page can say when a run keeps a picture.
	var seen synthetics.CheckView
	test_utils.MakeGetRequestAndUnmarshal(t, router, "/api/v1/synthetics/checks/"+created.ID.String(),
		bearer(readerFor(t, destination)), http.StatusOK, &seen)
	assert.True(t, seen.Definition.KeepsEveryScreenshot())

	response := probeRequest(t, router, probe.Token, http.MethodGet, "/api/v1/synthetics/probe/config", nil,
		map[string]string{spec.HeaderInstance: "one", spec.HeaderCapabilities: "browser"}, http.StatusOK)
	var config spec.ProbeConfig
	require.NoError(t, json.Unmarshal(response.Body, &config))
	require.Len(t, config.Checks, 1)
	assert.True(t, config.Checks[0].Definition.KeepsEveryScreenshot())
}

func browserSetup(t *testing.T) (*gin.Engine, string, string) {
	t.Helper()
	require.NoError(t, storage.GetDb().Exec("DELETE FROM synthetic_probe_members").Error)
	return setup(t)
}

func browserCheckRequest(name string, destinationID uuid.UUID, locations ...string) synthetics.CheckRequest {
	return synthetics.CheckRequest{
		Name: name, Enabled: true, DestinationID: destinationID, Locations: locations,
		Definition: spec.Definition{Type: spec.TypeBrowser, Request: &spec.HTTPRequest{URL: "https://shop.example.com/"}},
	}
}
