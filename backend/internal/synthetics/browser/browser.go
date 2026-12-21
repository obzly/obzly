// Package browser runs browser checks: it loads a page in headless Chromium over the DevTools
// protocol. The browser is one the probe starts for each run (Config.Path), or one that runs beside it
// and gives each run a session of its own (Config.URL). Either way a run has its own egress proxy.
// Only obzly-probe imports it. See docs/SYNTHETICS.md "Browser checks".
package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/chromedp"

	"obzly/internal/synthetics/spec"
)

const (
	// startTimeout bounds starting Chromium; it doesn't count towards a check's timeout.
	startTimeout = 20 * time.Second
	// verifyTimeout bounds the start-up self-test.
	verifyTimeout = 45 * time.Second
	// minSharedMemory: below this Chromium keeps shared memory in the temporary directory instead.
	minSharedMemory = 256 << 20
	// agentSuffix names the probe in every request's User-Agent, so sites can tell its traffic.
	agentSuffix = " obzly-probe"
	// maxOutputKept bounds what is kept of Chromium's own output, for start failures.
	maxOutputKept = 16 << 10
)

// ErrUnreachable: the shared browser doesn't answer.
var ErrUnreachable = errors.New("no browser answers")

// ErrOptions: the browser could reach the network without the run's proxy, which applies the address
// rules.
var ErrOptions = errors.New("the browser isn't kept behind the probe's proxy; start it with the options in " +
	"deploy/probe/compose.browser.yaml")

// ErrSandboxOff: a shared browser runs without its sandbox, and the probe wasn't told to accept that.
var ErrSandboxOff = errors.New("the browser runs without its sandbox: start it without --no-sandbox, or set " +
	"OBZLY_PROBE_BROWSER_SANDBOX=off to accept that")

// ErrSandbox: Chromium couldn't set up its sandbox. It is never turned off without being asked.
var ErrSandbox = errors.New("the browser's sandbox can't start here: allow unprivileged user namespaces " +
	"(docs/SYNTHETICS.md, Browser checks), or set OBZLY_PROBE_BROWSER_SANDBOX=off to run pages without it")

// Problem is the code (spec.BrowserProblem...) the control plane shows for a failed Verify.
func Problem(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrSandbox), errors.Is(err, ErrSandboxOff):
		return spec.BrowserProblemSandbox
	case errors.Is(err, ErrOptions):
		return spec.BrowserProblemOptions
	case errors.Is(err, ErrUnreachable):
		return spec.BrowserProblemUnreachable
	default:
		return spec.BrowserProblemFailed
	}
}

// chromeVersion: Edge names itself Edg.
var chromeVersion = regexp.MustCompile(`(?:Chrome|Edg)/(\d+)`)

// Config is how to run Chromium.
type Config struct {
	// Path is the Chromium executable; unused with URL.
	Path string
	// URL is the DevTools address of a browser that runs beside the probe, started with SharedArgs.
	URL string
	// NoSandbox turns Chromium's own sandbox off, or accepts a shared browser without it
	// (OBZLY_PROBE_BROWSER_SANDBOX=off).
	NoSandbox bool
	Log       *slog.Logger
}

// Runner implements checks.BrowserRunner.
type Runner struct {
	config Config

	mu      sync.Mutex
	version string
}

// New is a runner for config; call Verify before relying on it.
func New(config Config) *Runner {
	if config.Log == nil {
		config.Log = slog.New(slog.DiscardHandler)
	}
	return &Runner{config: config}
}

// Verify opens a page once, as a run would, and returns the browser's version or why it can't run
// here: no browser, no sandbox, or a way around the proxy.
func (r *Runner) Verify(ctx context.Context) (string, error) {
	if r.config.URL == "" {
		if _, err := exec.LookPath(r.config.Path); err != nil {
			return "", fmt.Errorf("no browser at %s: %w", r.config.Path, err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	leaks, err := newLeakTest()
	if err != nil {
		return "", fmt.Errorf("preparing the browser's self-test: %w", err)
	}
	defer leaks.close()
	session, err := r.start(ctx, leaks.proxy.Addr().String(), spec.ViewportDesktop)
	if err != nil {
		return "", err
	}
	defer session.close()
	version, err := chromedp.CallBrowser(session.ctx, browser.GetVersion, cdp.Empty{})
	if err != nil {
		return "", fmt.Errorf("asking Chromium for its version: %w", err)
	}
	if session.shared {
		if err := r.checkShared(session); err != nil {
			return "", err
		}
	}
	if err := leaks.run(session.ctx); err != nil {
		return "", errors.Join(err, session.output.cause())
	}
	r.mu.Lock()
	r.version = version.Product
	r.mu.Unlock()
	return version.Product, nil
}

// session is one open page: in a Chromium of its own, or in the shared one.
type session struct {
	ctx    context.Context
	shared bool
	output *output
	closed func()
}

func (s *session) close() { s.closed() }

// lost reports whether the shared browser went away under the page, as when its container restarts.
// A call can fail with the lost connection before chromedp cancels the page's context, so the
// connection's own signal is checked too.
func (s *session) lost() bool {
	if !s.shared {
		return false
	}
	if s.ctx.Err() != nil {
		return true
	}
	c := chromedp.FromContext(s.ctx)
	if c == nil || c.Browser == nil {
		return false
	}
	select {
	case <-c.Browser.LostConnection:
		return true
	default:
		return false
	}
}

// start opens a page whose only way out is the proxy.
func (r *Runner) start(
	ctx context.Context, proxy, viewport string, listeners ...func(event any),
) (*session, error) {
	if r.config.URL != "" {
		return r.connect(ctx, proxy, listeners...)
	}
	return r.launch(ctx, proxy, viewport, listeners...)
}

// launch starts a Chromium whose only way out is the proxy, with an empty profile and none of the
// probe's environment. listeners see every event of its page.
func (r *Runner) launch(
	ctx context.Context, proxy, viewport string, listeners ...func(event any),
) (*session, error) {
	// Short: Chromium's socket path below it has to fit in 107 bytes.
	home, err := os.MkdirTemp("", "run-")
	if err != nil {
		return nil, fmt.Errorf("preparing the browser's directory: %w", err)
	}
	output := &output{}
	options := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(r.config.Path),
		// Set either way: chromedp would turn the sandbox off by itself for root.
		chromedp.Flag(noSandbox, r.config.NoSandbox),
		chromedp.NoInheritEnv,
		chromedp.Env("HOME="+home, "TMPDIR="+home, "PATH=/usr/local/bin:/usr/bin:/bin",
			"LANG=en_US.UTF-8", "TZ=UTC"),
		chromedp.StartTimeout(startTimeout),
		chromedp.CombinedOutput(output),
		chromedp.UserAgent(r.userAgent(viewport)),
		chromedp.Flag("disable-dev-shm-usage", sharedMemory() < minSharedMemory),
		chromedp.ProxyServer("http://"+proxy),
		chromedp.Flag("proxy-bypass-list", noBypass),
	)
	for _, flag := range slices.Concat(pageFlags, egressFlags) {
		options = append(options, flag.option())
	}
	allocator, cancelAllocator := chromedp.NewExecAllocator(ctx, options...)
	tab, cancelTab := chromedp.NewContext(allocator, contextOptions(listeners)...)
	started := &session{ctx: tab, output: output, closed: func() {
		// Cancelling kills Chromium and waits until its processes and profile are gone.
		cancelTab()
		cancelAllocator()
		removeAll(home)
	}}
	if err := chromedp.Do(tab); err != nil {
		started.close()
		if cause := output.cause(); cause != nil {
			return nil, cause
		}
		return nil, fmt.Errorf("starting Chromium: %w", err)
	}
	return started, nil
}

// removeAll retries for a moment: a process that is still ending may write to directory meanwhile.
func removeAll(directory string) {
	for range 100 {
		if os.RemoveAll(directory) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func contextOptions(listeners []func(event any)) []chromedp.ContextOption {
	options := []chromedp.ContextOption{
		// Events newer than the generated protocol, and a page closing mid-command, are not problems.
		chromedp.WithErrorf(func(string, ...any) {}), chromedp.WithLogf(func(string, ...any) {}),
	}
	for _, listener := range listeners {
		options = append(options, chromedp.WithListener(listener))
	}
	return options
}

// userAgent is a regular Chrome's for viewport, plus agentSuffix.
func (r *Runner) userAgent(viewport string) string {
	r.mu.Lock()
	version := r.version
	r.mu.Unlock()
	major := "140"
	if match := chromeVersion.FindStringSubmatch(version); match != nil {
		major = match[1]
	}
	platform, mobile := "X11; Linux x86_64", ""
	if viewport == spec.ViewportMobile {
		platform, mobile = "Linux; Android 10; K", " Mobile"
	}
	return fmt.Sprintf("Mozilla/5.0 (%s) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s.0.0.0%s Safari/537.36%s",
		platform, major, mobile, agentSuffix)
}

// output keeps the start of what Chromium prints, to explain a start failure.
type output struct {
	mu   sync.Mutex
	kept bytes.Buffer
}

func (o *output) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if room := maxOutputKept - o.kept.Len(); room > 0 {
		o.kept.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}

// cause is why Chromium said it couldn't start, if it did.
func (o *output) cause() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	text := o.kept.String()
	if strings.Contains(text, "No usable sandbox") || strings.Contains(text, "Failed to move to new namespace") ||
		strings.Contains(text, "sandbox_linux") || strings.Contains(text, "suid_sandbox") ||
		strings.Contains(text, "credentials.cc") {
		return ErrSandbox
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "FATAL") || strings.Contains(line, "error while loading shared libraries") {
			return fmt.Errorf("the browser stopped: %s", strings.TrimSpace(line))
		}
	}
	return nil
}
