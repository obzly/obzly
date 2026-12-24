package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"obzly/internal/synthetics/browser"
	"obzly/internal/synthetics/checks"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
)

const (
	// browserRecheck is how soon a browser that failed its self-test is tried again: someone fixing
	// it is watching the install wizard.
	browserRecheck    = time.Minute
	screenshotTimeout = 15 * time.Second
)

// browserHost is the probe's browser, if it has one: started for each run, or running beside it.
// Browser checks go to it only once a self-test showed it works, and only while it does.
type browserHost struct {
	runner checks.BrowserRunner
	verify func(ctx context.Context) (string, error)
	// slots caps pages open at once, apart from the probe's other checks.
	slots chan struct{}
	log   *slog.Logger
	// changed tells the probe to poll the control plane now rather than at its next turn.
	changed chan struct{}
	recheck chan struct{}

	mu     sync.Mutex
	status spec.BrowserStatus
}

// newBrowserHost is nil without OBZLY_PROBE_CHROMIUM_PATH or OBZLY_PROBE_CHROMIUM_URL. Profiles live
// below the probe's own data directory, which is emptied of what a killed probe left.
func newBrowserHost(config settings, log *slog.Logger) (*browserHost, error) {
	if config.browserPath == "" && config.browserURL == "" {
		return nil, nil
	}
	directory := filepath.Join(config.dataDir, "browser")
	if err := os.RemoveAll(directory); err != nil {
		return nil, fmt.Errorf("emptying %s: %w", directory, err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	if err := os.Setenv("TMPDIR", directory); err != nil {
		return nil, err
	}
	runner := browser.New(browser.Config{
		Path: config.browserPath, URL: config.browserURL, NoSandbox: config.browserNoSandbox, Log: log,
	})
	return &browserHost{
		runner: runner, verify: runner.Verify, slots: make(chan struct{}, config.browserConcurrency), log: log,
		changed: make(chan struct{}, 1), recheck: make(chan struct{}, 1),
		status: spec.BrowserStatus{Name: spec.BrowserChromium, Problem: spec.BrowserProblemStarting},
	}, nil
}

// capable reports whether the browser works; false without one.
func (b *browserHost) capable() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status.Works()
}

// statuses is what the control plane is told about this instance's browsers; none without one.
func (b *browserHost) statuses() []spec.BrowserStatus {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return []spec.BrowserStatus{b.status}
}

// supervise tests the browser at start, after a run it couldn't start, and every browserRecheck while
// it doesn't work.
func (b *browserHost) supervise(ctx context.Context) {
	lastProblem := ""
	for ctx.Err() == nil {
		version, err := b.verify(ctx)
		if ctx.Err() != nil {
			return
		}
		b.set(version, browser.Problem(err))
		var retry <-chan time.Time
		if err == nil {
			lastProblem = ""
			b.log.Info("Browser checks are on", "browser", version)
		} else {
			retry = time.After(browserRecheck)
			if err.Error() != lastProblem {
				lastProblem = err.Error()
				b.log.Error("Browser checks are off: the browser doesn't work here", "error", err,
					"retryEvery", browserRecheck.String())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-retry:
		case <-b.recheck:
		}
	}
}

func (b *browserHost) set(version, problem string) {
	status := spec.BrowserStatus{Name: spec.BrowserChromium, Version: version, Problem: problem}
	b.mu.Lock()
	changed := b.status != status
	b.status = status
	b.mu.Unlock()
	if changed {
		notify(b.changed)
	}
}

// suspect has the browser tested again after a run that couldn't start it.
func (b *browserHost) suspect() { notify(b.recheck) }

func notify(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

// storeScreenshot moves a run's picture to the Site its results go to, so the log line only
// names it.
func storeScreenshot(
	ctx context.Context, out *report.Sender, destination spec.Destination, result *spec.RunResult, log *slog.Logger,
) {
	page := result.Browser
	if page == nil || len(page.Screenshot) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, screenshotTimeout)
	defer cancel()
	id, err := out.SendScreenshot(ctx, destination, page.Screenshot, result.Status != spec.StatusDown)
	page.Screenshot = nil
	if err != nil {
		page.ScreenshotNote = "the Site didn't take the screenshot"
		log.Warn("Failed to store a screenshot", "check", result.CheckID, "destination", destination.OTLPURL,
			"error", err)
		return
	}
	page.ScreenshotID = id
}
