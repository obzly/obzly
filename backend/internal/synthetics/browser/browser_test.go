package browser

import (
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/checks"
	"obzly/internal/synthetics/spec"
)

// testRunner needs a real Chromium: OBZLY_TEST_BROWSER_PATH names one to start (CI uses the runner's
// Chrome), OBZLY_TEST_BROWSER_URL a shared one that runs (CI: .github/scripts/test-browser-sidecar.sh).
func testRunner(t *testing.T) *Runner {
	t.Helper()
	if address := os.Getenv("OBZLY_TEST_BROWSER_URL"); address != "" {
		return New(Config{URL: address, NoSandbox: os.Getenv("OBZLY_TEST_BROWSER_SANDBOX") == "off"})
	}
	path := os.Getenv("OBZLY_TEST_BROWSER_PATH")
	if path == "" {
		t.Skip("OBZLY_TEST_BROWSER_PATH isn't set")
	}
	// Its own temporary directory, so leftovers are visible; t.TempDir is too long for Chromium's socket.
	directory, err := os.MkdirTemp("/tmp", "obzly-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	t.Setenv("TMPDIR", directory)
	return New(Config{Path: path, NoSandbox: os.Getenv("OBZLY_TEST_BROWSER_SANDBOX") == "off"})
}

// allowLoopbackV4 stands in for an egress policy: 127.0.0.1 is allowed, ::1 is "internal".
func allowLoopbackV4(ip net.IP) error {
	if ip.To4() == nil {
		return fmt.Errorf("refusing to connect to %s: internal address", ip)
	}
	return nil
}

func serve(t *testing.T, pages map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, ok := pages[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

// internalServer listens on ::1, which allowLoopbackV4 refuses, and counts what reaches it.
func internalServer(t *testing.T) (string, *atomic.Int64) {
	t.Helper()
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	var hits atomic.Int64
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = writer.Write([]byte("internal"))
		})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return listener.Addr().String(), &hits
}

func browserCheck(url string, change func(*spec.Definition)) spec.Definition {
	definition := spec.Definition{
		Type: spec.TypeBrowser, Request: &spec.HTTPRequest{Method: http.MethodGet, URL: url},
		Browser: &spec.BrowserOptions{Viewport: spec.ViewportDesktop, WaitFor: spec.WaitLoad},
	}
	if change != nil {
		change(&definition)
	}
	return definition
}

func runCheck(t *testing.T, runner *Runner, definition spec.Definition, timeout time.Duration) spec.RunResult {
	t.Helper()
	if timeout == 0 {
		timeout = 15 * time.Second
	}
	definition.TimeoutSeconds = max(1, int(timeout.Seconds()))
	run := &checks.Runner{Browser: runner, Policy: allowLoopbackV4}
	return run.Run(t.Context(), spec.ProbeCheck{Definition: definition})
}

// assertNothingLeft checks that no Chromium process and no profile outlives a run, or no session and
// page in a shared browser.
func assertNothingLeft(t *testing.T) {
	t.Helper()
	if address := os.Getenv("OBZLY_TEST_BROWSER_URL"); address != "" {
		assert.Eventually(t, func() bool { return len(sharedTargets(t, address)) == 0 }, 10*time.Second,
			100*time.Millisecond, "pages left open")
		return
	}
	left, err := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "*"))
	require.NoError(t, err)
	assert.Empty(t, left, "temporary files left behind")
	assert.Empty(t, processesNaming(os.Getenv("TMPDIR")), "Chromium processes left running")
}

// sharedTargets lists the pages open in sessions of a shared browser.
func sharedTargets(t *testing.T, address string) []string {
	t.Helper()
	var found []string
	inShared(t, address, func(ctx context.Context) {
		contexts, err := chromedp.CallBrowser(ctx, target.GetBrowserContexts, cdp.Empty{})
		require.NoError(t, err)
		own := chromedp.FromContext(ctx).Target.TargetID
		for _, id := range contexts.BrowserContextIDs {
			found = append(found, "session "+string(id))
		}
		targets, err := chromedp.CallBrowser(ctx, target.GetTargets, target.GetTargetsParams{})
		require.NoError(t, err)
		for _, info := range targets.TargetInfos {
			if info.TargetID != own && info.URL != "about:blank" {
				found = append(found, info.URL)
			}
		}
	})
	return found
}

// inShared runs do with a page of the shared browser's own session.
func inShared(t *testing.T, address string, do func(ctx context.Context)) {
	t.Helper()
	allocator, cancel := remote.NewAllocator(t.Context(), address)
	defer cancel()
	ctx, cancelTab := chromedp.NewContext(allocator, contextOptions(nil)...)
	defer cancelTab()
	require.NoError(t, chromedp.Do(ctx))
	do(ctx)
}

// processesNaming lists the running processes whose command line contains text.
func processesNaming(text string) []string {
	var found []string
	commands, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, path := range commands {
		if command, err := os.ReadFile(path); err == nil && strings.Contains(string(command), text) {
			found = append(found, string(command))
		}
	}
	if len(commands) == 0 {
		output, _ := exec.Command("pgrep", "-f", text).Output()
		found = strings.Fields(string(output))
	}
	return found
}

func Test_Verify_ReportsVersionAndLeavesNothing(t *testing.T) {
	runner := testRunner(t)
	version, err := runner.Verify(t.Context())
	require.NoError(t, err)
	assert.Regexp(t, chromeVersion, version)
	assertNothingLeft(t)
}

func Test_Verify_WhenBrowserIsMissing_SaysSo(t *testing.T) {
	_, err := New(Config{Path: "/nowhere/chromium"}).Verify(t.Context())
	assert.ErrorContains(t, err, "/nowhere/chromium")
}

func Test_Load_WhenPagePasses_ReportsVitalsAndNoScreenshot(t *testing.T) {
	runner := testRunner(t)
	server := serve(t, map[string]string{
		"/": `<title>Contoso shop</title><h1 id="hero">Welcome to Contoso</h1><script src="/missing.js"></script>`,
	})
	result := runCheck(t, runner, browserCheck(server.URL+"/?token=abc", func(definition *spec.Definition) {
		definition.Assertions = []spec.Assertion{
			{Kind: spec.AssertStatus, Op: spec.OpEquals, Value: "200"},
			{Kind: spec.AssertElement, Op: spec.OpExists, Path: "#hero"},
			{Kind: spec.AssertText, Op: spec.OpContains, Value: "Welcome"},
			{Kind: spec.AssertTitle, Op: spec.OpContains, Value: "Contoso"},
			{Kind: spec.AssertLoadTime, Op: spec.OpBelow, Number: 10000},
			{Kind: spec.AssertPageErrors, Op: spec.OpNone},
		}
	}), 0)
	require.Equal(t, spec.StatusUp, result.Status, "%+v", result)
	page := result.Browser
	require.NotNil(t, page)
	assert.Equal(t, 200, result.HTTPStatus)
	assert.Equal(t, "Contoso shop", page.Title)
	assert.Equal(t, server.URL+"/", page.FinalURL, "no query string")
	assert.Positive(t, page.LoadMs)
	require.NotNil(t, page.FCPMs)
	require.NotNil(t, page.LCPMs)
	require.NotNil(t, page.CLS)
	require.NotNil(t, page.TTFBMs)
	assert.Equal(t, 1, page.FailedRequestCount)
	require.Len(t, page.FailedRequests, 1)
	assert.Equal(t, 404, page.FailedRequests[0].Status)
	assert.Empty(t, page.Screenshot)
	assertNothingLeft(t)
}

func Test_Load_WhenAssertionFails_KeepsScreenshotAndErrors(t *testing.T) {
	runner := testRunner(t)
	server := serve(t, map[string]string{
		"/": `<body style="background:#fff"><h1>Checkout</h1><script>
			alert("hello"); console.error("cart is", "broken"); setTimeout(() => { throw new Error("boom") }, 0)
		</script>`,
	})
	result := runCheck(t, runner, browserCheck(server.URL, func(definition *spec.Definition) {
		definition.Assertions = []spec.Assertion{
			{Kind: spec.AssertElement, Op: spec.OpExists, Path: "#pay"},
			{Kind: spec.AssertPageErrors, Op: spec.OpNone, Severity: spec.SeverityWarn},
		}
	}), 0)
	require.Equal(t, spec.StatusDown, result.Status, "%+v", result)
	assert.Equal(t, spec.ReasonAssertion, result.Reason)
	page := result.Browser
	assert.Equal(t, []string{"cart is broken"}, page.ConsoleErrors)
	require.Len(t, page.PageErrors, 1)
	assert.Contains(t, page.PageErrors[0], "Error: boom")
	require.NotEmpty(t, page.Screenshot, page.ScreenshotNote)
	assert.LessOrEqual(t, len(page.Screenshot), spec.MaxScreenshotBytes)
	picture, err := jpeg.DecodeConfig(strings.NewReader(string(page.Screenshot)))
	require.NoError(t, err)
	assert.Equal(t, 1366, picture.Width)
	assertNothingLeft(t)

	off := false
	result = runCheck(t, runner, browserCheck(server.URL, func(definition *spec.Definition) {
		definition.Browser.Screenshot = &off
		definition.Assertions = []spec.Assertion{{Kind: spec.AssertElement, Op: spec.OpExists, Path: "#pay"}}
	}), 0)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Empty(t, result.Browser.Screenshot)
}

func Test_Load_WhenPageAsksForInternalAddresses_BlocksThem(t *testing.T) {
	runner := testRunner(t)
	internal, hits := internalServer(t)
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = udp.Close() }()
	var datagrams atomic.Int64
	go func() {
		buffer := make([]byte, 2048)
		for {
			if _, _, err := udp.ReadFrom(buffer); err != nil {
				return
			}
			datagrams.Add(1)
		}
	}()
	page := fmt.Sprintf(`<h1>Page</h1><img src="http://%[1]s/a.png"><iframe src="http://%[1]s/frame"></iframe>
		<script>
			window.done = Promise.allSettled([
				fetch("http://%[1]s/fetch", {mode: "no-cors"}),
				fetch("https://%[1]s/tls", {mode: "no-cors"}),
				new Promise((resolve) => { new WebSocket("ws://%[1]s/ws").onerror = resolve }),
				new Promise((resolve) => {
					const peer = new RTCPeerConnection({iceServers: [{urls: "stun:%[2]s"}]});
					peer.createDataChannel("x");
					peer.createOffer().then((offer) => peer.setLocalDescription(offer));
					setTimeout(resolve, 2000);
				}),
				(async () => {
					const transport = new WebTransport("https://%[2]s/");
					transport.closed.catch(() => {});
					await transport.ready;
				})(),
			]).then(() => document.body.insertAdjacentHTML("beforeend", "<p id=done>done</p>"));
		</script>`, internal, udp.LocalAddr())
	server := serve(t, map[string]string{"/": page})
	result := runCheck(t, runner, browserCheck(server.URL, func(definition *spec.Definition) {
		definition.Browser.WaitFor, definition.Browser.Selector = spec.WaitSelector, "#done"
	}), 0)
	require.Equal(t, spec.StatusUp, result.Status, "%+v", result)
	assert.Zero(t, hits.Load(), "something reached the internal server")
	assert.Zero(t, datagrams.Load(), "WebRTC or WebTransport sent UDP around the proxy")
	blocked := map[string]bool{}
	for _, failed := range result.Browser.FailedRequests {
		if failed.Blocked {
			blocked[failed.URL] = true
			assert.Contains(t, failed.Error, "refusing")
		}
	}
	assert.True(t, blocked["http://"+internal+"/a.png"], "%+v", result.Browser.FailedRequests)
	assert.True(t, blocked["http://"+internal+"/fetch"], "%+v", result.Browser.FailedRequests)
	assert.True(t, blocked["https://"+internal+"/tls"], "%+v", result.Browser.FailedRequests)
}

func Test_Load_WhenPageRedirectsToInternalAddress_IsBlocked(t *testing.T) {
	runner := testRunner(t)
	internal, hits := internalServer(t)
	server := httptest.NewServer(http.RedirectHandler("http://"+internal+"/admin", http.StatusFound))
	defer server.Close()
	result := runCheck(t, runner, browserCheck(server.URL, nil), 0)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Equal(t, spec.ReasonBlocked, result.Reason, result.Error)
	assert.Zero(t, hits.Load())
}

func Test_Load_WhenPageNeverFinishes_TimesOutAndLeavesNothing(t *testing.T) {
	runner := testRunner(t)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/slow.js" {
			select {
			case <-release:
			case <-request.Context().Done():
			}
			return
		}
		_, _ = writer.Write([]byte(`<!doctype html><h1>Half</h1><script src="/slow.js"></script>`))
	}))
	defer server.Close()
	defer close(release)
	started := time.Now()
	result := runCheck(t, runner, browserCheck(server.URL, nil), 2*time.Second)
	assert.Less(t, time.Since(started), 20*time.Second)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Equal(t, spec.ReasonTimeout, result.Reason)
	assert.Equal(t, "timed out after 2s waiting for the page to load", result.Error)
	assert.NotEmpty(t, result.Browser.Screenshot, result.Browser.ScreenshotNote)
	assertNothingLeft(t)
}

func Test_Load_WhenScriptNeverYields_IsKilled(t *testing.T) {
	runner := testRunner(t)
	server := serve(t, map[string]string{
		"/": `<h1>Busy</h1><script>addEventListener("load", () => setTimeout(() => { for (;;); }, 0))</script>`,
	})
	started := time.Now()
	result := runCheck(t, runner, browserCheck(server.URL, nil), 3*time.Second)
	assert.Less(t, time.Since(started), 30*time.Second)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Equal(t, spec.ReasonTimeout, result.Reason, result.Error)
	assertNothingLeft(t)
}

func Test_Load_WhenCallerStops_KillsChromium(t *testing.T) {
	runner := testRunner(t)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	definition := browserCheck(server.URL, nil)
	definition.TimeoutSeconds = 30
	started := time.Now()
	(&checks.Runner{Browser: runner, Policy: allowLoopbackV4}).Run(ctx, spec.ProbeCheck{Definition: definition})
	assert.Less(t, time.Since(started), 15*time.Second)
	assertNothingLeft(t)
}

func Test_Load_SendsHeadersToThePageOriginOnly(t *testing.T) {
	runner := testRunner(t)
	var mu sync.Mutex
	seen := map[string]string{}
	agents := map[string]string{}
	record := func(request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen[request.URL.Path] = request.Header.Get("X-Api-Key")
		agents[request.URL.Path] = request.UserAgent()
	}
	third := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) { record(request) }))
	defer third.Close()
	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		record(request)
		switch request.URL.Path {
		case "/leave":
			http.Redirect(writer, request, third.URL+"/landed.png", http.StatusFound)
		case "/":
			_, _ = fmt.Fprintf(writer, `<h1>x</h1><img src="/own.png"><img src="%s/third.png"><img src="/leave">`, third.URL)
		}
	}))
	defer origin.Close()
	result := runCheck(t, runner, browserCheck(origin.URL, func(definition *spec.Definition) {
		definition.Request.Headers = map[string]string{"X-Api-Key": "s3cret"}
		definition.Browser.Viewport = spec.ViewportMobile
	}), 0)
	require.Equal(t, spec.StatusUp, result.Status, "%+v", result)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "s3cret", seen["/"])
	assert.Equal(t, "s3cret", seen["/own.png"])
	assert.Contains(t, seen, "/third.png")
	assert.Empty(t, seen["/third.png"])
	assert.Contains(t, seen, "/landed.png")
	assert.Empty(t, seen["/landed.png"], "the header followed a redirect to another host")
	assert.Contains(t, agents["/"], "obzly-probe")
	assert.Contains(t, agents["/"], "Mobile")
	assert.NotContains(t, agents["/"], "Headless")
}

func Test_Load_WhenCertificateIsInvalid_FailsUnlessNotVerified(t *testing.T) {
	runner := testRunner(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(`<h1>Secure</h1>`))
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	defer server.Close()
	result := runCheck(t, runner, browserCheck(server.URL, nil), 0)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Equal(t, spec.ReasonCertificate, result.Reason, result.Error)

	off := false
	result = runCheck(t, runner, browserCheck(server.URL, func(definition *spec.Definition) {
		definition.TLS = &spec.TLSOptions{Verify: &off}
	}), 0)
	assert.Equal(t, spec.StatusUp, result.Status, "%+v", result)
	require.NotNil(t, result.TLS)
	assert.False(t, result.TLS.Verified)
}

func Test_Load_WhenServerIsDown_SaysConnectionRefused(t *testing.T) {
	runner := testRunner(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	result := runCheck(t, runner, browserCheck("http://"+address, nil), 0)
	assert.Equal(t, spec.StatusDown, result.Status)
	assert.Equal(t, spec.ReasonConnectionRefused, result.Reason, result.Error)
	assert.Empty(t, result.Browser.Screenshot)
	assert.NotEmpty(t, result.Browser.ScreenshotNote)
}

func Test_Load_RunsKeepApart(t *testing.T) {
	runner := testRunner(t)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, err := request.Cookie("seen"); err == nil {
			_, _ = writer.Write([]byte(`<title>again</title>`))
			return
		}
		http.SetCookie(writer, &http.Cookie{Name: "seen", Value: "1", Path: "/"})
		_, _ = writer.Write([]byte(`<title>first</title>`))
	}))
	defer server.Close()
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			result := runCheck(t, runner, browserCheck(server.URL, nil), 0)
			assert.Equal(t, spec.StatusUp, result.Status, "%+v", result)
			assert.Equal(t, "first", result.Browser.Title, "a cookie of another run came along")
		})
	}
	group.Wait()
	assertNothingLeft(t)
}

// Needs a shared browser that is started again when it stops, as a container is.
func Test_Load_WhenSharedBrowserStops_LoadsThePageAgain(t *testing.T) {
	address := os.Getenv("OBZLY_TEST_BROWSER_URL")
	if address == "" {
		t.Skip("OBZLY_TEST_BROWSER_URL isn't set")
	}
	runner := testRunner(t)
	asked := make(chan struct{}, 8)
	var loads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/" {
			return
		}
		if loads.Add(1) == 1 {
			asked <- struct{}{}
			<-request.Context().Done()
			return
		}
		_, _ = writer.Write([]byte(`<title>back</title>`))
	}))
	defer server.Close()
	go func() {
		<-asked
		inShared(t, address, func(ctx context.Context) { _, _ = chromedp.CallBrowser(ctx, browser.Crash, cdp.Empty{}) })
	}()
	result := runCheck(t, runner, browserCheck(server.URL, nil), 0)
	assert.Equal(t, spec.StatusUp, result.Status, "%+v", result)
	assert.Equal(t, "back", result.Browser.Title)
	assert.Equal(t, int64(2), loads.Load())
}

func Test_Verify_WhenNoSharedBrowserAnswers_SaysSo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := New(Config{URL: "http://127.0.0.1:9"}).Verify(ctx)
	require.ErrorIs(t, err, ErrUnreachable)
	assert.ErrorContains(t, err, "127.0.0.1:9")
}

func Test_CheckCommandLine_RefusesABrowserThatIsNotLockedDown(t *testing.T) {
	args := SharedArgs()
	require.NoError(t, checkCommandLine(args, false))
	withoutSandbox := append(slices.Clone(args), "--no-sandbox")
	assert.ErrorIs(t, checkCommandLine(withoutSandbox, false), ErrSandboxOff)
	assert.NoError(t, checkCommandLine(withoutSandbox, true))
	for _, flag := range egressFlags {
		left := slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == flag.String() })
		err := checkCommandLine(left, false)
		assert.ErrorIs(t, err, ErrOptions, flag.name)
		assert.ErrorContains(t, err, "--"+flag.name)
	}
}

// The flags keep pages behind the proxy, so what users install must have them all.
func Test_SharedArgs_AreWhatTheChartAndComposeFileStartTheBrowserWith(t *testing.T) {
	item := regexp.MustCompile(`(?m)^\s*- '?(--[^'\n]+?)'?$`)
	for path, from := range map[string]string{
		"deploy/helm/obzly-probe/templates/_helpers.tpl": `define "obzly-probe.chromiumArgs"`,
		"deploy/probe/compose.browser.yaml":              "    command:\n",
	} {
		content, err := os.ReadFile(filepath.Join("../../../..", path))
		require.NoError(t, err)
		_, list, found := strings.Cut(string(content), from)
		require.True(t, found, path)
		var args []string
		for _, match := range item.FindAllStringSubmatch(list, -1) {
			args = append(args, match[1])
		}
		assert.Equal(t, SharedArgs(), args, path)
	}
}

// CI tests the Compose file's browser; the chart's must be the same one.
func Test_TheChartAndComposeFile_PinTheSameBrowser(t *testing.T) {
	compose, err := os.ReadFile("../../../../deploy/probe/compose.browser.yaml")
	require.NoError(t, err)
	values, err := os.ReadFile("../../../../deploy/helm/obzly-probe/values.yaml")
	require.NoError(t, err)
	image := regexp.MustCompile(`image: chromedp/headless-shell:(\S+@sha256:[0-9a-f]{64})`).FindSubmatch(compose)
	require.NotNil(t, image)
	assert.Contains(t, string(values), "tag: "+string(image[1])+"\n")
}

func Test_CheckURL_OnlyTakesALoopbackAddress(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:9223", "ws://localhost:9223", "http://[::1]:9223"} {
		assert.NoError(t, CheckURL(address), address)
	}
	for _, address := range []string{"", "127.0.0.1:9223", "http://127.0.0.1", "https://127.0.0.1:9223",
		"http://chromium:9223", "http://192.0.2.10:9223"} {
		assert.Error(t, CheckURL(address), address)
	}
}

func Test_OutputCause_RecognisesSandboxFailure(t *testing.T) {
	kept := &output{}
	_, _ = kept.Write([]byte("[1:1:FATAL:zygote_host_impl_linux.cc(128)] No usable sandbox! If you are running on Ubuntu 23.10+\n"))
	assert.True(t, errors.Is(kept.cause(), ErrSandbox))
	assert.NoError(t, (&output{}).cause())
}
