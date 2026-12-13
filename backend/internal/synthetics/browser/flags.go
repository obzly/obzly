package browser

import (
	"fmt"
	"slices"
	"strings"

	"github.com/chromedp/chromedp"
)

// flag is a Chromium command line switch; an empty value is a switch without one.
type flag struct{ name, value string }

// egressFlags shut the ways around the proxy a run gives its page: the browser's own DNS, QUIC (so
// WebTransport) and WebRTC's UDP. A shared browser without them is refused (checkCommandLine).
var egressFlags = []flag{
	{"host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"},
	{"dns-prefetch-disable", ""},
	{"disable-quic", ""},
	{"force-webrtc-ip-handling-policy", "disable_non_proxied_udp"},
	{"webrtc-ip-handling-policy", "disable_non_proxied_udp"},
	{"no-pings", ""},
	{"disable-component-update", ""},
	{"disable-domain-reliability", ""},
	{"disable-features", strings.Join([]string{
		"Translate", "AsyncDns", "DnsOverHttps", "MediaRouter", "DialMediaRouteProvider", "OptimizationHints",
		"AutofillServerCommunication", "CertificateTransparencyComponentUpdater", "InterestFeedContentSuggestions",
		"NetworkPrediction", "WebTransport",
	}, ",")},
}

// pageFlags make pages look and behave the same on every run.
var pageFlags = []flag{{"disable-gpu", ""}, {"hide-scrollbars", ""}, {"mute-audio", ""}, {"lang", "en-US"}}

// sharedFlags are what a browser the probe doesn't start itself needs besides. nowhereProxy is where
// anything outside a run goes; a run's session brings its own proxy.
var sharedFlags = []flag{
	{"headless", ""},
	{"remote-debugging-port", "9223"},
	{"user-data-dir", "/tmp/profile"},
	{"proxy-server", "http://" + nowhereProxy},
	{"proxy-bypass-list", noBypass},
	// Lets the probe read the browser's command line, and refuse one that isn't locked down.
	{"enable-automation", ""},
	{"no-first-run", ""},
	// Else it copies pages' URLs and console messages to the container's log.
	{"enable-logging", "none"},
	{"no-default-browser-check", ""},
	{"disable-background-networking", ""},
	{"disable-background-timer-throttling", ""},
	{"disable-backgrounding-occluded-windows", ""},
	{"disable-renderer-backgrounding", ""},
	{"disable-breakpad", ""},
	{"disable-default-apps", ""},
	{"disable-extensions", ""},
	{"disable-hang-monitor", ""},
	{"disable-sync", ""},
	{"metrics-recording-only", ""},
	{"password-store", "basic"},
	{"force-color-profile", "srgb"},
}

const (
	nowhereProxy = "127.0.0.1:9"
	// noBypass sends loopback through the proxy too, which Chromium otherwise leaves out.
	noBypass  = "<-loopback>"
	noSandbox = "no-sandbox"
)

// SharedArgs is the command line of a browser that runs beside the probe (Config.URL). The Helm chart
// and deploy/probe/compose.browser.yaml carry the same list, which a test compares.
func SharedArgs() []string {
	var args []string
	for _, flag := range slices.Concat(sharedFlags, pageFlags, egressFlags) {
		args = append(args, flag.String())
	}
	return args
}

func (f flag) String() string {
	if f.value == "" {
		return "--" + f.name
	}
	return "--" + f.name + "=" + f.value
}

func (f flag) option() chromedp.ExecAllocatorOption {
	if f.value == "" {
		return chromedp.Flag(f.name, true)
	}
	return chromedp.Flag(f.name, f.value)
}

// checkCommandLine refuses a shared browser that runs without its sandbox unasked, or without a flag
// that keeps its pages behind the proxy.
func checkCommandLine(args []string, sandboxOff bool) error {
	has := func(name string) bool {
		return slices.ContainsFunc(args, func(arg string) bool {
			return arg == "--"+name || strings.HasPrefix(arg, "--"+name+"=")
		})
	}
	if !sandboxOff && (has(noSandbox) || has("disable-setuid-sandbox") && has("disable-namespace-sandbox")) {
		return ErrSandboxOff
	}
	var missing []string
	for _, flag := range egressFlags {
		if !slices.Contains(args, flag.String()) {
			missing = append(missing, "--"+flag.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: it was started without %s", ErrOptions, strings.Join(missing, ", "))
	}
	return nil
}
