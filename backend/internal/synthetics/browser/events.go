package browser

import (
	"encoding/json"
	"net/url"
	"strings"
	"sync"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/inspector"
	cdplog "github.com/chromedp/cdproto/log"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"

	"obzly/internal/synthetics/spec"
)

const (
	// maxListed caps each list of errors and failed requests a run reports; their counts go on.
	maxListed = 20
	// maxKeptText bounds one message before redaction, which then shortens it further.
	maxKeptText = 4000
	// maxTracked bounds the requests remembered, for a page that never stops asking.
	maxTracked = 20000
)

// trackedRequest is a request the page made.
type trackedRequest struct {
	url      string
	kind     network.ResourceType
	document bool
	reported bool
}

// pageEvents collects what a page does from the DevTools events, in order of arrival. Its methods
// run on the goroutine that reads the events, so they only record.
type pageEvents struct {
	proxy *guardProxy
	// changed has room for one wake-up of whoever waits for the page.
	changed chan struct{}

	mu        sync.Mutex
	mainFrame cdp.FrameID
	requests  map[network.RequestID]*trackedRequest
	// document is the main frame's latest response; documentURL its latest request.
	document    *network.Response
	documentURL string
	redirects   int
	loader      cdp.LoaderID
	lifecycle   map[cdp.LoaderID]map[string]bool
	crashed     bool

	count                             int
	pageErrorCount, consoleErrorCount int
	failedCount                       int
	pageErrors, consoleErrors         []string
	failed                            []spec.FailedRequest
}

func newPageEvents(proxy *guardProxy) *pageEvents {
	return &pageEvents{
		proxy: proxy, changed: make(chan struct{}, 1), requests: map[network.RequestID]*trackedRequest{},
		lifecycle: map[cdp.LoaderID]map[string]bool{},
	}
}

// handle records one DevTools event.
func (e *pageEvents) handle(event any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch event := event.(type) {
	case *network.EventRequestWillBeSent:
		e.requestSent(event)
	case *network.EventResponseReceived:
		e.responseReceived(event)
	case *network.EventLoadingFailed:
		e.loadingFailed(event)
	case *page.EventFrameNavigated:
		if event.Frame != nil && event.Frame.ParentID == "" {
			e.loader = event.Frame.LoaderID
			e.wake()
		}
	case *page.EventLifecycleEvent:
		if event.FrameID == e.mainFrame {
			if e.lifecycle[event.LoaderID] == nil {
				e.lifecycle[event.LoaderID] = map[string]bool{}
			}
			e.lifecycle[event.LoaderID][event.Name] = true
			e.wake()
		}
	case *runtime.EventExceptionThrown:
		e.pageErrorCount++
		e.pageErrors = keep(e.pageErrors, exceptionText(event.ExceptionDetails))
	case *runtime.EventConsoleAPICalled:
		if event.Type == "error" || event.Type == "assert" {
			e.consoleErrorCount++
			e.consoleErrors = keep(e.consoleErrors, argumentsText(event.Args))
		}
	case *cdplog.EventEntryAdded:
		// Network errors are listed as failed requests instead.
		if event.Entry != nil && event.Entry.Level == "error" && event.Entry.Source != "network" {
			e.consoleErrorCount++
			e.consoleErrors = keep(e.consoleErrors, event.Entry.Text)
		}
	case *inspector.EventTargetCrashed:
		e.crashed = true
		e.wake()
	}
}

func (e *pageEvents) requestSent(event *network.EventRequestWillBeSent) {
	if event.Request == nil {
		return
	}
	document := event.Type == network.ResourceTypeDocument && event.FrameID == e.mainFrame
	if document {
		if event.RedirectResponse != nil {
			e.redirects++
		}
		e.documentURL, e.document = event.Request.URL, nil
	}
	if event.RedirectResponse == nil {
		e.count++
	}
	if len(e.requests) < maxTracked {
		e.requests[event.RequestID] = &trackedRequest{url: event.Request.URL, kind: event.Type, document: document}
	}
}

func (e *pageEvents) responseReceived(event *network.EventResponseReceived) {
	request := e.requests[event.RequestID]
	if request == nil || event.Response == nil {
		return
	}
	if request.document {
		e.document = event.Response
		e.wake()
		return
	}
	if headerValue(event.Response.Headers, proxyErrorHeader) != "" {
		e.fail(request, 0, "")
		return
	}
	if event.Response.Status >= 400 {
		e.fail(request, int(event.Response.Status), "")
	}
}

func (e *pageEvents) loadingFailed(event *network.EventLoadingFailed) {
	request := e.requests[event.RequestID]
	if request == nil || request.document || event.Canceled {
		return
	}
	text := event.ErrorText
	if event.BlockedReason != "" {
		text = "blocked by the browser: " + string(event.BlockedReason)
	}
	e.fail(request, 0, text)
}

// fail lists a failed request; when the proxy couldn't reach its host, with the proxy's reason.
func (e *pageEvents) fail(request *trackedRequest, status int, text string) {
	if request.reported || isImplicitFavicon(request) {
		return
	}
	request.reported = true
	e.failedCount++
	if len(e.failed) >= maxListed {
		return
	}
	failure := spec.FailedRequest{
		URL: reportedURL(request.url), Type: strings.ToLower(string(request.kind)), Status: status, Error: text,
	}
	// The proxy's answer for a refused host can arrive as an ordinary 403 (an opaque response hides
	// its header).
	if outcome, ok := e.proxy.outcomeOf(request.url); ok && (outcome.refused() || status == 0 && outcome.err != nil) {
		failure.Error, failure.Blocked, failure.Status = outcome.err.Error(), outcome.refused(), 0
	}
	e.failed = append(e.failed, failure)
}

// isImplicitFavicon: the browser asks for /favicon.ico by itself when a page names no icon.
func isImplicitFavicon(request *trackedRequest) bool {
	return request.kind == network.ResourceTypeOther && strings.HasSuffix(request.url, "/favicon.ico")
}

// reached reports whether the current document fired event (a Page.lifecycleEvent name).
func (e *pageEvents) reached(event string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.loader != "" && e.lifecycle[e.loader][event]
}

func (e *pageEvents) hasCrashed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.crashed
}

// main is the main document's latest request and response (nil before one arrives).
func (e *pageEvents) main() (string, *network.Response, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.documentURL, e.document, e.redirects
}

func (e *pageEvents) uncaughtErrors() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pageErrorCount
}

// report copies the counts and lists into result.
func (e *pageEvents) report(result *spec.BrowserResult) {
	e.mu.Lock()
	defer e.mu.Unlock()
	result.Requests = e.count
	result.PageErrorCount, result.PageErrors = e.pageErrorCount, append([]string(nil), e.pageErrors...)
	result.ConsoleErrorCount, result.ConsoleErrors = e.consoleErrorCount, append([]string(nil), e.consoleErrors...)
	result.FailedRequestCount = e.failedCount
	result.FailedRequests = append([]spec.FailedRequest(nil), e.failed...)
}

func (e *pageEvents) wake() {
	select {
	case e.changed <- struct{}{}:
	default:
	}
}

func keep(list []string, text string) []string {
	if len(list) >= maxListed {
		return list
	}
	if len(text) > maxKeptText {
		text = strings.ToValidUTF8(text[:maxKeptText], "")
	}
	return append(list, text)
}

// exceptionText is an uncaught error as the console shows it, without the stack.
func exceptionText(details *runtime.ExceptionDetails) string {
	if details == nil {
		return "unknown error"
	}
	text := details.Text
	if details.Exception != nil {
		if described := objectText(details.Exception); described != "" {
			first, _, _ := strings.Cut(described, "\n")
			text = strings.TrimSpace(strings.TrimSuffix(details.Text, "Uncaught") + " " + first)
		}
	}
	if details.URL != "" {
		text += " (" + reportedURL(details.URL) + ")"
	}
	return text
}

func argumentsText(arguments []*runtime.RemoteObject) string {
	parts := make([]string, 0, len(arguments))
	for _, argument := range arguments {
		if text := objectText(argument); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, " ")
}

func objectText(object *runtime.RemoteObject) string {
	if object == nil {
		return ""
	}
	if len(object.Value) > 0 {
		var text string
		if json.Unmarshal(object.Value, &text) == nil {
			return text
		}
		return string(object.Value)
	}
	return object.Description
}

// reportedURL drops what can carry tokens (query, fragment, user) and the content of data: URLs.
func reportedURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "(unreadable URL)"
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "ws" && parsed.Scheme != "wss" {
		return parsed.Scheme + ":"
	}
	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}).String()
}

func headerValue(headers network.Headers, name string) string {
	for key, value := range headers {
		if strings.EqualFold(key, name) {
			if text, ok := value.(string); ok {
				return text
			}
		}
	}
	return ""
}
