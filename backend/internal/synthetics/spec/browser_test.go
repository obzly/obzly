package spec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const browserYAML = `apiVersion: obzly.com/synthetics/v1
kind: MonitorList
monitors:
  - name: Shop
    type: browser
    request:
      url: https://shop.example.com/
      headers:
        X-Preview: ${env:PREVIEW_TOKEN}
    browser:
      viewport: mobile
      selector: "#cart"
      screenshot: false
    assertions:
      - status: {equals: 200}
      - element: {path: "#cart", exists: true}
      - title: {contains: Contoso}
      - text: {contains: Add to cart, severity: warn}
      - load_time_ms: {below: 4000}
      - lcp_ms: {below: 2500, severity: warn}
      - cls: {below: 0.1}
      - page_errors: none
      - page_errors: {none: true, severity: warn}
`

func Test_ParseMonitorList_ABrowserMonitor_RoundTripsThroughExport(t *testing.T) {
	parsed, problems := ParseMonitorList([]byte(browserYAML))
	require.Empty(t, problems)
	require.Len(t, parsed.Monitors, 1)
	monitor := parsed.Monitors[0]
	off := false
	assert.Equal(t, &BrowserOptions{
		Viewport: ViewportMobile, WaitFor: WaitSelector, Selector: "#cart", Screenshot: &off,
	}, monitor.Definition.Browser, "a selector alone means waiting for it")
	assert.False(t, monitor.Definition.KeepsScreenshot())
	assert.Equal(t, DefaultBrowserIntervalSeconds, monitor.IntervalSeconds)
	assert.Equal(t, DefaultBrowserTimeoutSeconds, monitor.Definition.TimeoutSeconds)
	assert.Equal(t, []string{"PREVIEW_TOKEN"}, monitor.Definition.Placeholders())
	require.Len(t, monitor.Definition.Assertions, 9)
	assert.Equal(t, SeverityWarn, monitor.Definition.Assertions[8].Severity)

	exported, err := MarshalMonitorList(parsed.Monitors)
	require.NoError(t, err)
	again, problems := ParseMonitorList(exported)
	require.Empty(t, problems, string(exported))
	assert.Equal(t, parsed.Monitors, again.Monitors)
}

func Test_ParseMonitorList_ScreenshotEveryRun_SurvivesExport(t *testing.T) {
	parsed, problems := ParseMonitorList([]byte(strings.Replace(browserYAML,
		"screenshot: false", "screenshot_every_run: true", 1)))
	require.Empty(t, problems)
	assert.True(t, parsed.Monitors[0].Definition.KeepsEveryScreenshot())
	exported, err := MarshalMonitorList(parsed.Monitors)
	require.NoError(t, err)
	assert.Contains(t, string(exported), "screenshot_every_run: true")
	again, problems := ParseMonitorList(exported)
	require.Empty(t, problems, string(exported))
	assert.Equal(t, parsed.Monitors, again.Monitors)
}

func Test_NormalizeBrowser_RefusesWhatABrowserCheckCantDo(t *testing.T) {
	off := false
	for want, change := range map[string]func(*Monitor){
		"interval must be at least 60s": func(m *Monitor) { m.IntervalSeconds = 30 },
		"timeout":                       func(m *Monitor) { m.Definition.TimeoutSeconds = 61 },
		"GET and no body":               func(m *Monitor) { m.Definition.Request.Method = "POST" },
		"follows redirects":             func(m *Monitor) { m.Definition.Request.FollowRedirects = &off },
		"Host header":                   func(m *Monitor) { m.Definition.Request.Headers = map[string]string{"host": "x"} },
		"browser.viewport":              func(m *Monitor) { m.Definition.Browser = &BrowserOptions{Viewport: "watch"} },
		"browser.wait_for":              func(m *Monitor) { m.Definition.Browser = &BrowserOptions{WaitFor: "never"} },
		"browser.screenshot_every_run": func(m *Monitor) {
			m.Definition.Browser = &BrowserOptions{Screenshot: &off, ScreenshotEveryRun: true}
		},
		"browser.selector": func(m *Monitor) { m.Definition.Browser = &BrowserOptions{WaitFor: WaitSelector} },
		"load_time_ms": func(m *Monitor) {
			m.Definition.Assertions = []Assertion{{Kind: AssertResponseTime, Op: OpBelow, Number: 5}}
		},
		"don't apply to browser checks": func(m *Monitor) {
			m.Definition.Assertions = []Assertion{{Kind: AssertBody, Op: OpContains, Value: "x"}}
		},
		"element path": func(m *Monitor) {
			m.Definition.Assertions = []Assertion{{Kind: AssertElement, Op: OpExists}}
		},
	} {
		monitor := Monitor{Name: "Shop", Definition: Definition{
			Type: TypeBrowser, Request: &HTTPRequest{URL: "https://shop.example.com/"},
		}}
		change(&monitor)
		assert.ErrorContains(t, monitor.Normalize(), want)
	}
	http := Monitor{Name: "API", Definition: Definition{
		Type: TypeHTTP, Request: &HTTPRequest{URL: "https://api.example.com/"},
		Assertions: []Assertion{{Kind: AssertLCP, Op: OpBelow, Number: 2500}},
	}}
	assert.ErrorContains(t, http.Normalize(), "browser checks only")
	http.Definition.Assertions, http.Definition.Browser = nil, &BrowserOptions{}
	assert.ErrorContains(t, http.Normalize(), "browser checks only")
}
