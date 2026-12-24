package checks

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

type fakePage func(BrowserLoad, *spec.RunResult)

func (f fakePage) Load(_ context.Context, load BrowserLoad, result *spec.RunResult) { f(load, result) }

func browserProbeCheck() spec.ProbeCheck {
	return spec.ProbeCheck{Definition: spec.Definition{
		Type: spec.TypeBrowser, Request: &spec.HTTPRequest{
			URL: "https://shop.example.com/", Headers: map[string]string{"X-Key": "s3cret-value"},
		},
	}, Redact: []string{"s3cret-value"}}
}

func Test_Run_BrowserCheckWithoutABrowser_IsUnsupportedNeverUp(t *testing.T) {
	result := (&Runner{}).RunWithRetries(t.Context(), browserProbeCheck(), time.Now().Add(time.Minute))
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.True(t, result.Unsupported)
	assert.Equal(t, spec.ReasonUnsupported, result.Reason)
	assert.Zero(t, result.Attempts, "nothing to retry")
}

func Test_Run_BrowserCheck_RedactsSecretsInWhatThePageSaid_BeforeShortening(t *testing.T) {
	// The secret straddles the length limit: cutting first would leave half of it.
	long := strings.Repeat("x", maxPageText-5) + "s3cret-value tail"
	runner := &Runner{Browser: fakePage(func(_ BrowserLoad, result *spec.RunResult) {
		result.Browser = &spec.BrowserResult{
			Title: "key s3cret-value", FinalURL: "https://shop.example.com/s3cret-value",
			PageErrors: []string{long}, ConsoleErrors: []string{"s3cret-value"},
			FailedRequests: []spec.FailedRequest{{URL: "https://x.example.com/s3cret-value", Error: "s3cret-value"}},
		}
	})}
	result := runner.Run(t.Context(), browserProbeCheck())
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "s3cr")
	assert.LessOrEqual(t, len([]rune(result.Browser.PageErrors[0])), maxPageText+1)
}

func Test_Run_BrowserCheck_WantsAScreenshotOnlyOfFailures_UnlessEveryRunAlwaysOrOff(t *testing.T) {
	off := false
	for name, test := range map[string]struct {
		failed, always, every bool
		keep                  *bool
		want                  bool
	}{
		"passed": {}, "failed": {failed: true, want: true}, "failed, off": {failed: true, keep: &off},
		"test of a passing page": {always: true, want: true}, "test, off": {always: true, keep: &off},
		"passed, every run": {every: true, want: true}, "failed, every run": {failed: true, every: true, want: true},
		"every run, off": {every: true, keep: &off},
	} {
		t.Run(name, func(t *testing.T) {
			wanted := false
			runner := &Runner{AlwaysScreenshot: test.always, Browser: fakePage(
				func(load BrowserLoad, result *spec.RunResult) {
					result.Assertions = []spec.AssertionResult{{Passed: !test.failed}}
					wanted = load.WantScreenshot(result)
				})}
			check := browserProbeCheck()
			check.Definition.Browser = &spec.BrowserOptions{Screenshot: test.keep, ScreenshotEveryRun: test.every}
			runner.Run(t.Context(), check)
			assert.Equal(t, test.want, wanted)
		})
	}
}

func Test_EvaluatePage_AnUnmeasuredVitalFails(t *testing.T) {
	lcp := 1800.0
	assertions := []spec.Assertion{
		{Kind: spec.AssertLCP, Op: spec.OpBelow, Number: 2500},
		{Kind: spec.AssertCLS, Op: spec.OpBelow, Number: 0.1},
		{Kind: spec.AssertStatus, Op: spec.OpEquals, Value: "200"},
		{Kind: spec.AssertElement, Op: spec.OpExists, Path: "#cart"},
		{Kind: spec.AssertPageErrors, Op: spec.OpNone, Severity: spec.SeverityWarn},
	}
	results := EvaluatePage(assertions, PageFacts{
		Status: 200, LCPMs: &lcp, Elements: map[string]bool{"#cart": true}, PageErrors: 2,
	})
	passed := []bool{}
	for _, result := range results {
		passed = append(passed, result.Passed)
	}
	assert.Equal(t, []bool{true, false, true, true, false}, passed)
	assert.Equal(t, "not measured", results[1].Actual)
	assert.Equal(t, "2", results[4].Actual)
	assert.Equal(t, spec.SeverityWarn, results[4].Severity)
}
