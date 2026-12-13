package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

// connectPoll is how often a shared browser that doesn't answer is tried again, e.g. while its
// container restarts.
const connectPoll = 500 * time.Millisecond

// CheckURL refuses the address of a shared browser elsewhere than on this host: whoever reaches a
// DevTools port controls the browser, and the run's proxy listens on loopback only.
func CheckURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "ws" || parsed.Port() == "" {
		return errors.New("must look like http://127.0.0.1:9223")
	}
	if ip := net.ParseIP(parsed.Hostname()); parsed.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("must be a loopback address: run the browser in the probe's own pod or network")
	}
	return nil
}

// connect opens a page in the shared browser, in a session of its own: cookies, cache and proxy are
// this run's and go with it. It waits up to startTimeout for the browser to answer.
func (r *Runner) connect(ctx context.Context, proxy string, listeners ...func(event any)) (*session, error) {
	deadline := time.Now().Add(startTimeout)
	for {
		opened, err := r.tryConnect(ctx, proxy, listeners...)
		if err == nil {
			return opened, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return nil, fmt.Errorf("%w at %s: %w", ErrUnreachable, r.config.URL, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(connectPoll):
		}
	}
}

func (r *Runner) tryConnect(ctx context.Context, proxy string, listeners ...func(event any)) (*session, error) {
	allocator, cancelAllocator := remote.NewAllocator(ctx, r.config.URL, remote.WithDialTimeout(5*time.Second))
	options := append(contextOptions(listeners), chromedp.WithNewBrowserContext(
		func(params *target.CreateBrowserContextParams) {
			params.ProxyServer, params.ProxyBypassList = "http://"+proxy, noBypass
		}))
	tab, cancelTab := chromedp.NewContext(allocator, options...)
	opened := &session{ctx: tab, shared: true, output: &output{}, closed: func() {
		// Closes the page and its session; the connection going closes them too if that fails.
		cancelTab()
		cancelAllocator()
	}}
	if err := chromedp.Do(tab); err != nil {
		opened.close()
		return nil, err
	}
	return opened, nil
}

// checkShared refuses a shared browser that isn't started as SharedArgs says.
func (r *Runner) checkShared(s *session) error {
	line, err := chromedp.CallBrowser(s.ctx, browser.GetBrowserCommandLine, cdp.Empty{})
	if err != nil {
		return fmt.Errorf("%w: it doesn't show its command line (--enable-automation): %w", ErrOptions, err)
	}
	return checkCommandLine(line.Arguments, r.config.NoSandbox)
}
