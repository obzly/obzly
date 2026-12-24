package checks

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"obzly/internal/synthetics/spec"
	"obzly/internal/util/egress"
)

// maxPageText caps each title, error and URL a page reports, in characters.
const maxPageText = 300

// BrowserRunner loads pages in a real browser. It is an interface so this package, which the
// control plane uses too, doesn't depend on one (internal/synthetics/browser).
type BrowserRunner interface {
	// Load opens load.Definition's page and fills result.
	Load(ctx context.Context, load BrowserLoad, result *spec.RunResult)
}

// BrowserLoad is one page load.
type BrowserLoad struct {
	Definition spec.Definition
	// Policy decides which addresses any request of the page may connect to.
	Policy egress.Policy
	// Timeout covers the page, not starting the browser.
	Timeout time.Duration
	// WantScreenshot is asked once result is complete, while the page is still open.
	WantScreenshot func(result *spec.RunResult) bool
}

// PageFacts is what a browser check's assertions are judged on.
type PageFacts struct {
	Status     int
	LoadMs     float64
	LCPMs      *float64
	CLS        *float64
	Title      string
	Text       string
	Elements   map[string]bool
	PageErrors int
}

// GuardedConn is a connection made by Dial and how it went.
type GuardedConn struct {
	net.Conn
	IPs          []net.IP
	DNS, Connect time.Duration
}

// Dial resolves host, checks every address against policy and connects to one of the addresses it
// checked, as every check does.
func Dial(ctx context.Context, policy egress.Policy, host, port string) (GuardedConn, error) {
	started := time.Now()
	ips, err := resolve(ctx, policy, host)
	dialed := GuardedConn{IPs: ips, DNS: time.Since(started)}
	if err != nil {
		return dialed, err
	}
	started = time.Now()
	dialed.Conn, err = dialAny(ctx, "tcp", ips, port)
	dialed.Connect = time.Since(started)
	return dialed, err
}

// IsRefused reports whether err is an address the egress policy refused.
func IsRefused(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), refusedPrefix)
}

// EvaluatePage judges a browser check's assertions.
func EvaluatePage(assertions []spec.Assertion, page PageFacts) []spec.AssertionResult {
	results := make([]spec.AssertionResult, 0, len(assertions))
	for _, assertion := range assertions {
		if assertion.Kind == spec.AssertStatus {
			results = append(results, evaluate([]spec.Assertion{assertion}, page.Status, 0, nil, nil)...)
			continue
		}
		result := spec.AssertionResult{
			Kind: assertion.Kind, Description: describe(assertion), Severity: assertion.Severity,
		}
		if result.Severity == "" {
			result.Severity = spec.SeverityFail
		}
		switch assertion.Kind {
		case spec.AssertLoadTime:
			result.Actual = fmt.Sprintf("%.0f ms", page.LoadMs)
			result.Passed = page.LoadMs < assertion.Number
		case spec.AssertLCP:
			result.Actual = "not measured"
			if page.LCPMs != nil {
				result.Actual = fmt.Sprintf("%.0f ms", *page.LCPMs)
				result.Passed = *page.LCPMs < assertion.Number
			}
		case spec.AssertCLS:
			result.Actual = "not measured"
			if page.CLS != nil {
				result.Actual = strconv.FormatFloat(*page.CLS, 'f', 3, 64)
				result.Passed = *page.CLS < assertion.Number
			}
		case spec.AssertElement:
			result.Passed = page.Elements[assertion.Path]
			if !result.Passed {
				result.Actual = "not found"
			}
		case spec.AssertText:
			result.Actual = fmt.Sprintf("%d characters of text", len([]rune(page.Text)))
			result.Passed = strings.Contains(page.Text, assertion.Value)
		case spec.AssertTitle:
			result.Actual = page.Title
			result.Passed = strings.Contains(page.Title, assertion.Value)
		case spec.AssertPageErrors:
			result.Actual = strconv.Itoa(page.PageErrors)
			result.Passed = page.PageErrors == 0
		}
		results = append(results, result)
	}
	return results
}

// runBrowser hands the page to r.Browser; without one (the control plane, a probe without
// Chromium) the run is unsupported, never up.
func (r *Runner) runBrowser(ctx context.Context, policy egress.Policy, definition spec.Definition,
	timeout time.Duration, result *spec.RunResult,
) {
	if r.Browser == nil {
		result.Unsupported = true
		result.Error = "this probe has no browser: add one to it (Synthetics, Probe groups)"
		return
	}
	if placeholderURL := definition.Request.URL; !isHTTPURL(placeholderURL) {
		result.Error = fmt.Sprintf("invalid URL %q", placeholderURL)
		return
	}
	r.Browser.Load(ctx, BrowserLoad{
		Definition: definition, Policy: policy, Timeout: timeout,
		WantScreenshot: func(result *spec.RunResult) bool {
			if !definition.KeepsScreenshot() {
				return false
			}
			finish(definition, result)
			return r.AlwaysScreenshot || definition.KeepsEveryScreenshot() || result.Status == spec.StatusDown
		},
	}, result)
}

// trimPageText shortens what a page reported, after redaction so no secret is cut in half and
// missed.
func trimPageText(page *spec.BrowserResult) {
	if page == nil {
		return
	}
	page.Title = truncateText(page.Title)
	for i := range page.PageErrors {
		page.PageErrors[i] = truncateText(page.PageErrors[i])
	}
	for i := range page.ConsoleErrors {
		page.ConsoleErrors[i] = truncateText(page.ConsoleErrors[i])
	}
	for i := range page.FailedRequests {
		page.FailedRequests[i].URL = truncateText(page.FailedRequests[i].URL)
	}
}

func truncateText(text string) string {
	runes := []rune(text)
	if len(runes) <= maxPageText {
		return text
	}
	return string(runes[:maxPageText]) + "…"
}
