package browser

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/security"
	"github.com/chromedp/chromedp"

	"obzly/internal/synthetics/checks"
	"obzly/internal/synthetics/spec"
)

const (
	// collectTimeout and screenshotTimeout come after the check's own timeout; then Chromium is
	// killed, whatever the page is doing.
	collectTimeout    = 5 * time.Second
	screenshotTimeout = 5 * time.Second
	selectorPoll      = 100 * time.Millisecond
	// isolatedWorld runs the probe's scripts apart from the page's, which can't see or change them.
	isolatedWorld = "obzly"
)

// Lifecycle event names of Page.lifecycleEvent.
const (
	lifecycleLoad        = "load"
	lifecycleNetworkIdle = "networkIdle"
)

// collectScript reads the timings, Web Vitals, text and elements of a loaded page.
//
//go:embed collect.js
var collectScript string

// collected is what collectScript returns.
type collected struct {
	Title    string          `json:"title"`
	Text     string          `json:"text"`
	Elements map[string]bool `json:"elements"`
	LoadMs   float64         `json:"loadMs"`
	TTFBMs   *float64        `json:"ttfbMs"`
	FCPMs    *float64        `json:"fcpMs"`
	LCPMs    *float64        `json:"lcpMs"`
	CLS      *float64        `json:"cls"`
}

// visit is one page load in progress.
type visit struct {
	load    checks.BrowserLoad
	session *session
	proxy   *guardProxy
	events  *pageEvents
	result  *spec.RunResult
	// agent is the User-Agent to set, for a browser that wasn't started with it.
	agent string
}

// Load implements checks.BrowserRunner. Other pages share a shared browser, so when it stops under
// this one the page is loaded once more before it is blamed.
func (r *Runner) Load(ctx context.Context, load checks.BrowserLoad, result *spec.RunResult) {
	before := *result
	if !r.load(ctx, load, result) || ctx.Err() != nil {
		return
	}
	r.config.Log.Warn("The browser stopped while a page was open: loading it again")
	*result = before
	if r.load(ctx, load, result) {
		result.Error = "the browser stopped twice while the page was open: the page may need more memory than it has"
	}
}

// load is one try; it reports whether the shared browser stopped meanwhile.
func (r *Runner) load(ctx context.Context, load checks.BrowserLoad, result *spec.RunResult) (lost bool) {
	options := load.Definition.Browser
	if options == nil {
		options = &spec.BrowserOptions{Viewport: spec.ViewportDesktop, WaitFor: spec.WaitLoad}
	}
	result.Browser = &spec.BrowserResult{Viewport: options.Viewport}
	proxy, err := startProxy(load.Policy)
	if err != nil {
		result.Error = fmt.Sprintf("starting the browser's proxy: %v", err)
		return false
	}
	defer proxy.close()
	events := newPageEvents(proxy)
	session, err := r.start(ctx, proxy.address(), options.Viewport, events.handle)
	if err != nil {
		// The probe's problem, not the page's.
		result.Unsupported, result.Error = true, err.Error()
		return false
	}
	defer session.close()
	v := &visit{load: load, session: session, proxy: proxy, events: events, result: result}
	if session.shared {
		v.agent = r.userAgent(options.Viewport)
	}
	v.run(options)
	if session.lost() {
		return true
	}
	if load.WantScreenshot != nil && load.WantScreenshot(result) {
		v.screenshot()
	}
	return false
}

func (v *visit) run(options *spec.BrowserOptions) {
	request := v.load.Definition.Request
	defer v.events.report(v.result.Browser)
	if err := v.prepare(options, request); err != nil {
		v.result.Error = fmt.Sprintf("preparing the page: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(v.session.ctx, v.load.Timeout)
	defer cancel()
	started := time.Now()
	navigated, err := call(ctx, page.Navigate, page.NavigateParams{URL: request.URL})
	if err == nil && navigated.ErrorText == "" {
		err = v.wait(ctx, options)
	}
	elapsed := time.Since(started)
	v.result.DurationMs = millis(elapsed)
	answered := v.describeDocument()
	switch {
	case v.events.hasCrashed():
		v.result.Error = "the page crashed the browser tab (out of memory, or a Chromium bug)"
	case v.proxy.overLimit():
		v.result.Error = errTooMuchData.Error()
	case navigated.IsDownload:
		v.result.Error = "the URL is a file download, not a page"
	case !answered && ctx.Err() == nil, navigated.ErrorText != "":
		v.explainFailure(navigated.ErrorText, err)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		v.explainTimeout(options, answered)
	case err != nil:
		v.result.Error = fmt.Sprintf("the browser stopped: %v", err)
	}
	if !answered {
		return
	}
	facts := v.collect()
	if v.result.Error != "" {
		return
	}
	if options.WaitFor == spec.WaitLoad && facts.LoadMs > 0 {
		v.result.DurationMs = facts.LoadMs
	}
	v.addPagePhase()
	v.result.Assertions = checks.EvaluatePage(v.load.Definition.Assertions, checks.PageFacts{
		Status: v.result.HTTPStatus, LoadMs: facts.LoadMs, LCPMs: facts.LCPMs, CLS: facts.CLS,
		Title: facts.Title, Text: facts.Text, Elements: facts.Elements, PageErrors: v.events.uncaughtErrors(),
	})
}

// prepare sets the viewport, headers and TLS rules and watches the page, before it loads.
func (v *visit) prepare(options *spec.BrowserOptions, request *spec.HTTPRequest) error {
	ctx, cancel := context.WithTimeout(v.session.ctx, collectTimeout)
	defer cancel()
	v.events.mu.Lock()
	// The main frame has its target's ID.
	v.events.mainFrame = cdp.FrameID(chromedp.FromContext(v.session.ctx).Target.TargetID)
	v.events.mu.Unlock()
	if err := chromedp.Listen(v.session.ctx, func(event any) {
		if _, ok := event.(*page.EventJavascriptDialogOpening); ok {
			// An open alert() would hold the page up for ever.
			go func() {
				_, _ = call(v.session.ctx, page.HandleJavaScriptDialog, page.HandleJavaScriptDialogParams{})
			}()
		}
	}); err != nil {
		return err
	}
	if _, err := chromedp.CallBrowser(ctx, browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior:         browser.SetDownloadBehaviorBehaviorDeny,
		BrowserContextID: chromedp.FromContext(v.session.ctx).BrowserContextID,
	}); err != nil {
		return err
	}
	if v.agent != "" {
		if _, err := call(ctx, emulation.SetUserAgentOverride,
			emulation.SetUserAgentOverrideParams{UserAgent: v.agent}); err != nil {
			return err
		}
	}
	metrics := emulation.SetDeviceMetricsOverrideParams{Width: 1366, Height: 768, DeviceScaleFactor: 1}
	if options.Viewport == spec.ViewportMobile {
		metrics = emulation.SetDeviceMetricsOverrideParams{Width: 390, Height: 844, DeviceScaleFactor: 2, Mobile: true}
		if _, err := call(ctx, emulation.SetTouchEmulationEnabled,
			emulation.SetTouchEmulationEnabledParams{Enabled: true, MaxTouchPoints: 5}); err != nil {
			return err
		}
	}
	if _, err := call(ctx, emulation.SetDeviceMetricsOverride, metrics); err != nil {
		return err
	}
	if _, err := call(ctx, page.SetLifecycleEventsEnabled,
		page.SetLifecycleEventsEnabledParams{Enabled: true}); err != nil {
		return err
	}
	if !v.load.Definition.VerifiesTLS() {
		if _, err := call(ctx, security.SetIgnoreCertificateErrors,
			security.SetIgnoreCertificateErrorsParams{Ignore: true}); err != nil {
			return err
		}
	}
	if len(request.Headers) > 0 {
		return v.addHeaders(ctx, request)
	}
	return nil
}

// addHeaders sends the monitor's headers, which may hold secrets, with requests to the page's own
// origin only, never to the third parties it loads from.
func (v *visit) addHeaders(ctx context.Context, request *spec.HTTPRequest) error {
	target, err := url.Parse(request.URL)
	if err != nil {
		return err
	}
	if err := chromedp.Listen(v.session.ctx, func(event any) {
		if paused, ok := event.(*fetch.EventRequestPaused); ok {
			go func() { v.continueRequest(target, request.Headers, paused) }()
		}
	}); err != nil {
		return err
	}
	_, err = call(ctx, fetch.Enable, fetch.EnableParams{})
	return err
}

func (v *visit) continueRequest(target *url.URL, headers map[string]string, paused *fetch.EventRequestPaused) {
	params := fetch.ContinueRequestParams{RequestID: paused.RequestID}
	if paused.Request != nil && sameOrigin(target, paused.Request.URL) {
		for name, value := range paused.Request.Headers {
			if text, ok := value.(string); ok && !hasHeader(headers, name) {
				params.Headers = append(params.Headers, &fetch.HeaderEntry{Name: name, Value: text})
			}
		}
		for name, value := range headers {
			params.Headers = append(params.Headers, &fetch.HeaderEntry{Name: name, Value: value})
		}
	}
	_, _ = call(v.session.ctx, fetch.ContinueRequest, params)
}

// wait returns once the page counts as loaded, or with ctx's error.
func (v *visit) wait(ctx context.Context, options *spec.BrowserOptions) error {
	if err := v.waitFor(ctx, lifecycleLoad); err != nil {
		return err
	}
	switch options.WaitFor {
	case spec.WaitNetworkIdle:
		return v.waitFor(ctx, lifecycleNetworkIdle)
	case spec.WaitSelector:
		ticker := time.NewTicker(selectorPoll)
		defer ticker.Stop()
		for {
			found, err := v.hasElement(ctx, options.Selector)
			if err != nil || found {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
	}
	return nil
}

func (v *visit) waitFor(ctx context.Context, event string) error {
	for !v.events.reached(event) {
		if v.events.hasCrashed() {
			return errors.New("the page crashed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-v.events.changed:
		}
	}
	return nil
}

func (v *visit) hasElement(ctx context.Context, selector string) (bool, error) {
	quoted, err := json.Marshal(selector)
	if err != nil {
		return false, err
	}
	var found bool
	// An error (the page navigating away, a selector it can't parse) is not found yet.
	if err := v.evaluate(ctx, "!!document.querySelector("+string(quoted)+")", &found); err != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	return found, nil
}

// evaluate runs expression in the isolated world of the main frame's current document.
func (v *visit) evaluate(ctx context.Context, expression string, into any) error {
	world, err := call(ctx, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{
		FrameID: v.events.mainFrame, WorldName: isolatedWorld,
	})
	if err != nil {
		return err
	}
	yes := true
	answer, err := call(ctx, runtime.Evaluate, runtime.EvaluateParams{
		Expression: expression, ContextID: world.ExecutionContextID, ReturnByValue: &yes, AwaitPromise: &yes,
	})
	if err != nil {
		return err
	}
	if answer.ExceptionDetails != nil {
		return errors.New(exceptionText(answer.ExceptionDetails))
	}
	if answer.Result == nil {
		return errors.New("no value")
	}
	return json.Unmarshal(answer.Result.Value, into)
}

// collect reads what the page shows and how fast it was; best effort once the page has failed.
func (v *visit) collect() collected {
	ctx, cancel := context.WithTimeout(v.session.ctx, collectTimeout)
	defer cancel()
	selectors := []string{}
	for _, assertion := range v.load.Definition.Assertions {
		if assertion.Kind == spec.AssertElement {
			selectors = append(selectors, assertion.Path)
		}
	}
	encoded, _ := json.Marshal(selectors)
	var facts collected
	if err := v.evaluate(ctx, "("+collectScript+")("+string(encoded)+")", &facts); err != nil {
		if v.result.Error == "" {
			v.result.Error = fmt.Sprintf("the page loaded but stopped answering: %v", err)
			if ctx.Err() != nil {
				v.result.Error = "the page loaded but is stuck: its scripts don't let it answer"
				v.result.Reason = spec.ReasonTimeout
			}
		}
		return facts
	}
	out := v.result.Browser
	out.Title, out.LoadMs = facts.Title, facts.LoadMs
	out.LCPMs, out.FCPMs, out.TTFBMs, out.CLS = facts.LCPMs, facts.FCPMs, facts.TTFBMs, facts.CLS
	return facts
}

// describeDocument fills the result from the main document's response; false when there was none.
func (v *visit) describeDocument() bool {
	requested, response, redirects := v.events.main()
	if outcome, ok := v.proxy.outcomeOf(requested); ok {
		for _, ip := range outcome.ips {
			v.result.ResolvedIPs = append(v.result.ResolvedIPs, ip.String())
		}
		if outcome.ips != nil {
			v.result.PhasesMs = map[string]float64{"dns": millis(outcome.dns), "connect": millis(outcome.connect)}
		}
	}
	v.result.Redirects = redirects
	if response == nil || response.Status == 0 || headerValue(response.Headers, proxyErrorHeader) != "" {
		return false
	}
	v.result.HTTPStatus = int(response.Status)
	v.result.ResponseBytes = v.proxy.bytes.Load()
	v.result.Browser.FinalURL = reportedURL(response.URL)
	if timing := response.Timing; timing != nil && v.result.PhasesMs != nil {
		if timing.SslStart >= 0 && timing.SslEnd > timing.SslStart {
			v.result.PhasesMs["tls"] = timing.SslEnd - timing.SslStart
		}
		if timing.ReceiveHeadersStart > timing.SendEnd {
			v.result.PhasesMs["ttfb"] = timing.ReceiveHeadersStart - timing.SendEnd
		}
	}
	if details := response.SecurityDetails; details != nil {
		expires := time.Unix(int64(details.ValidTo.Float64()), 0).UTC()
		v.result.TLS = &spec.TLSInfo{
			Subject: details.SubjectName, Issuer: details.Issuer, SANs: details.SanList, NotAfter: expires,
			DaysLeft: time.Until(expires).Hours() / 24, Protocol: details.Protocol, Cipher: details.Cipher,
			Verified: v.load.Definition.VerifiesTLS(),
		}
		if !v.result.TLS.Verified {
			v.result.TLS.VerifyError = "not checked (certificate verification is off)"
		}
	}
	return true
}

// addPagePhase gives the time the other phases don't explain (redirects, scripts, images) to "page".
func (v *visit) addPagePhase() {
	if v.result.PhasesMs == nil {
		return
	}
	rest := v.result.DurationMs
	for _, ms := range v.result.PhasesMs {
		rest -= ms
	}
	if rest > 0 {
		v.result.PhasesMs["page"] = rest
	}
}

// explainFailure says why no document came back: the proxy's own error where it has one, as the
// browser only knows that its proxy refused.
func (v *visit) explainFailure(text string, err error) {
	requested, _, _ := v.events.main()
	if requested == "" {
		requested = v.load.Definition.Request.URL
	}
	if outcome, ok := v.proxy.outcomeOf(requested); ok && outcome.err != nil {
		v.result.Error = outcome.err.Error()
		return
	}
	switch {
	case strings.Contains(text, "ERR_CERT"):
		v.result.Error, v.result.Reason = "the certificate isn't valid: "+text, spec.ReasonCertificate
	case strings.Contains(text, "ERR_SSL"):
		v.result.Error, v.result.Reason = "the TLS handshake failed: "+text, spec.ReasonTLS
	case strings.Contains(text, "ERR_CONNECTION") || strings.Contains(text, "ERR_EMPTY_RESPONSE"):
		v.result.Error, v.result.Reason = "the server closed the connection: "+text, spec.ReasonConnectionReset
	case text != "":
		v.result.Error, v.result.Reason = "the page didn't load: "+text, spec.ReasonError
	case err != nil:
		v.result.Error = fmt.Sprintf("the browser stopped: %v", err)
	default:
		v.result.Error, v.result.Reason = "the URL answered without a page", spec.ReasonError
	}
}

func (v *visit) explainTimeout(options *spec.BrowserOptions, answered bool) {
	waited := "the page to load"
	v.result.Reason = spec.ReasonTimeout
	switch {
	case !answered:
		waited, v.result.Reason = "the response", spec.ReasonResponseTimeout
	case !v.events.reached(lifecycleLoad):
	case options.WaitFor == spec.WaitNetworkIdle:
		waited = "its network to go idle"
	case options.WaitFor == spec.WaitSelector:
		waited = "element " + options.Selector
	}
	v.result.Error = fmt.Sprintf("timed out after %s waiting for %s", v.load.Timeout, waited)
}

// screenshot keeps a JPEG of the viewport within spec.MaxScreenshotBytes.
func (v *visit) screenshot() {
	out := v.result.Browser
	if v.result.HTTPStatus == 0 {
		out.ScreenshotNote = "no page to picture"
		return
	}
	ctx, cancel := context.WithTimeout(v.session.ctx, screenshotTimeout)
	defer cancel()
	for _, quality := range []int64{75, 50, 30, 10} {
		shot, err := call(ctx, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatJpeg, Quality: &quality,
		})
		if err != nil {
			out.ScreenshotNote = "the page was too busy to picture"
			return
		}
		if len(shot.Data) <= spec.MaxScreenshotBytes {
			out.Screenshot = shot.Data
			return
		}
	}
	out.ScreenshotNote = "the picture was larger than 300 KB"
}

// call sends a DevTools command to the page.
func call[P, R any](ctx context.Context, command cdp.Command[P, R], params P) (R, error) {
	return chromedp.Run(ctx, func(ctx context.Context, target *chromedp.Target) (R, error) {
		return cdp.Call(ctx, target, command, params)
	})
}

// sameOrigin reports whether raw has target's host and port; moving from http to https on the
// default ports counts as the same place, https to http doesn't.
func sameOrigin(target *url.URL, raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Hostname(), target.Hostname()) {
		return false
	}
	if hostPortOf(parsed.Scheme, parsed.Host) == hostPortOf(target.Scheme, target.Host) {
		return parsed.Scheme == target.Scheme
	}
	return target.Scheme == "http" && parsed.Scheme == "https" && defaultPort(target) && defaultPort(parsed)
}

func defaultPort(parsed *url.URL) bool {
	_, port, err := net.SplitHostPort(hostPortOf(parsed.Scheme, parsed.Host))
	return err == nil && (parsed.Scheme == "http" && port == "80" || parsed.Scheme == "https" && port == "443")
}

func hasHeader(headers map[string]string, name string) bool {
	for key := range headers {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func millis(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000
}
