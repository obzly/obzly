package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/checks"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

type fakeBrowser func(*spec.RunResult)

func (f fakeBrowser) Load(_ context.Context, load checks.BrowserLoad, result *spec.RunResult) {
	f(result)
	if load.WantScreenshot(result) {
		result.Browser.Screenshot = []byte("jpeg")
	}
}

func Test_BrowserChecks_AreSharedByMembersWithABrowser_AndNeverRunWithoutOne(t *testing.T) {
	agent := testProbe(t)
	agent.instance = "probe-0"
	page := spec.ProbeCheck{ID: "a", Definition: spec.Definition{Type: spec.TypeBrowser}}
	agent.setMembers([]string{"probe-0", "probe-1"}, []string{"probe-0"})
	agent.config = testConfig(page)
	assert.False(t, agent.runs(page), "no browser configured")
	assert.Zero(t, agent.ownedCount())

	agent.browser = testHost(nil)
	assert.False(t, agent.runs(page), "its self-test hasn't passed")
	agent.browser.set("Chrome/1", "")
	assert.True(t, agent.runs(page))
	assert.Equal(t, 1, agent.ownedCount())
	agent.browser.set("", spec.BrowserProblemSandbox)
	assert.False(t, agent.runs(page))
}

func Test_Request_SaysWhichBrowserItHasAndWhetherItWorks(t *testing.T) {
	host := testHost(nil)
	api := &controlPlane{base: "https://obzly.example.com", browsers: host.statuses}
	header := func() string {
		request, err := api.request(t.Context(), http.MethodGet, "/", nil)
		require.NoError(t, err)
		return request.Header.Get(spec.HeaderCapabilities) + "|" + request.Header.Get(spec.HeaderBrowsers)
	}
	assert.Equal(t, "|chromium;problem=starting", header())
	host.set("Chrome/160.0", "")
	assert.Equal(t, "browser|chromium;version=Chrome/160.0", header())
	host.set("", spec.BrowserProblemSandbox)
	assert.Equal(t, "|chromium;problem=sandbox", header())
	var none *browserHost
	api.browsers = none.statuses
	assert.Equal(t, "|", header())
}

func Test_Supervise_RetestsAfterARunThatCouldntStartTheBrowser(t *testing.T) {
	var broken atomic.Bool
	host := testHost(nil)
	host.verify = func(context.Context) (string, error) {
		if broken.Load() {
			return "", errors.New("no usable sandbox")
		}
		return "Chrome/1", nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go host.supervise(ctx)
	require.Eventually(t, host.capable, time.Second, 5*time.Millisecond)
	<-host.changed

	broken.Store(true)
	agent := testProbe(t)
	agent.browser = host
	agent.settleBrowserRun(spec.RunResult{Type: spec.TypeBrowser, Unsupported: true})
	require.Eventually(t, func() bool { return !host.capable() }, time.Second, 5*time.Millisecond)
	<-host.changed
}

func Test_StoreScreenshot_KeepsOnlyItsIDInTheResult(t *testing.T) {
	var received []byte
	var key, query string
	status := http.StatusOK
	site := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		received, _ = io.ReadAll(request.Body)
		key, query = request.Header.Get("X-API-Key"), request.URL.RawQuery
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(`{"id":"shot-1"}`))
	}))
	defer site.Close()
	log := slog.New(slog.DiscardHandler)
	out := &report.Sender{Client: site.Client()}
	destination := spec.Destination{OTLPURL: site.URL + "/", APIKey: "project-key"}

	result := spec.RunResult{Status: spec.StatusDown, Browser: &spec.BrowserResult{Screenshot: []byte("jpeg")}}
	storeScreenshot(t.Context(), out, destination, &result, log)
	assert.Equal(t, "shot-1", result.Browser.ScreenshotID)
	assert.Equal(t, "jpeg", string(received))
	assert.Equal(t, "project-key", key)
	assert.Empty(t, query)

	passing := spec.RunResult{Status: spec.StatusUp, Browser: &spec.BrowserResult{Screenshot: []byte("jpeg")}}
	storeScreenshot(t.Context(), out, destination, &passing, log)
	assert.Equal(t, "shot-1", passing.Browser.ScreenshotID)
	assert.Equal(t, "passed=true", query, "the Site keeps it apart from failures")

	status = http.StatusNotFound
	refused := spec.RunResult{Browser: &spec.BrowserResult{Screenshot: []byte("jpeg")}}
	storeScreenshot(t.Context(), out, destination, &refused, log)
	assert.Empty(t, refused.Browser.ScreenshotID)
	assert.NotEmpty(t, refused.Browser.ScreenshotNote)
	for _, page := range []*spec.BrowserResult{result.Browser, refused.Browser} {
		encoded, err := json.Marshal(page)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), `"screenshot":`, "the picture never reaches the log line")
	}
}

func Test_RunTask_BrowserTest_AnswersWithThePictureEvenWhenThePagePasses(t *testing.T) {
	answer := make(chan spec.RunResult, 1)
	controlPlaneServer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		var result spec.RunResult
		_ = json.NewDecoder(request.Body).Decode(&result)
		answer <- result
	}))
	defer controlPlaneServer.Close()
	agent := testProbe(t)
	agent.api = &controlPlane{base: controlPlaneServer.URL, http: controlPlaneServer.Client()}
	agent.browser = testHost(func(result *spec.RunResult) { result.Browser = &spec.BrowserResult{Title: "Shop"} })
	agent.runTask(t.Context(), spec.Task{ID: "t", Check: spec.ProbeCheck{Definition: spec.Definition{
		Type: spec.TypeBrowser, Request: &spec.HTTPRequest{URL: "https://shop.example.com/"},
	}}})
	result := <-answer
	assert.Equal(t, spec.StatusUp, result.Status, result.Error)
	assert.Equal(t, "jpeg", string(result.Browser.Screenshot))
}

func Test_LoadSettings_Browser(t *testing.T) {
	t.Setenv("OBZLY_CONTROL_PLANE_URL", "https://obzly.example.com")
	t.Setenv("OBZLY_PROBE_TOKEN", "obz_prb_x")
	t.Setenv("OBZLY_PROBE_DATA_DIR", t.TempDir())
	config, err := loadSettings()
	require.NoError(t, err)
	assert.Empty(t, config.browserPath)
	assert.Equal(t, 1, config.browserConcurrency)
	assert.False(t, config.browserNoSandbox, "the sandbox is on unless turned off")

	t.Setenv("OBZLY_PROBE_CHROMIUM_URL", "http://127.0.0.1:9223")
	config, err = loadSettings()
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:9223", config.browserURL)
	t.Setenv("OBZLY_PROBE_CHROMIUM_PATH", "/usr/bin/chromium")
	_, err = loadSettings()
	assert.ErrorContains(t, err, "not both")
	t.Setenv("OBZLY_PROBE_CHROMIUM_PATH", "")
	t.Setenv("OBZLY_PROBE_CHROMIUM_URL", "http://chromium:9223")
	_, err = loadSettings()
	assert.ErrorContains(t, err, "OBZLY_PROBE_CHROMIUM_URL must be a loopback address")
	t.Setenv("OBZLY_PROBE_CHROMIUM_URL", "")

	t.Setenv("OBZLY_PROBE_BROWSER_SANDBOX", "off")
	config, err = loadSettings()
	require.NoError(t, err)
	assert.True(t, config.browserNoSandbox)
	t.Setenv("OBZLY_PROBE_BROWSER_SANDBOX", "false")
	_, err = loadSettings()
	assert.ErrorContains(t, err, "OBZLY_PROBE_BROWSER_SANDBOX")
	t.Setenv("OBZLY_PROBE_BROWSER_SANDBOX", "")
	t.Setenv("OBZLY_PROBE_BROWSER_CONCURRENCY", "0")
	_, err = loadSettings()
	assert.ErrorContains(t, err, "OBZLY_PROBE_BROWSER_CONCURRENCY")
}

func testHost(load fakeBrowser) *browserHost {
	return &browserHost{
		runner: load, verify: func(context.Context) (string, error) { return "Chrome/1", nil },
		slots: make(chan struct{}, 1), log: slog.New(slog.DiscardHandler),
		changed: make(chan struct{}, 1), recheck: make(chan struct{}, 1),
		status: spec.BrowserStatus{Name: spec.BrowserChromium, Problem: spec.BrowserProblemStarting},
	}
}
