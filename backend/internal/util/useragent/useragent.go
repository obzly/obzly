// Package useragent tells browsers, systems, devices and crawlers from
// User-Agent headers, for Web analytics and real user monitoring.
package useragent

import (
	"regexp"
	"strings"
	"sync"

	"github.com/medama-io/go-useragent"
)

const (
	Crawlers = "Crawlers"
	Unknown  = "Other"
)

// BotPattern marks crawlers, monitors, scanners and scripts by User-Agent.
const BotPattern = `(?i)(bot|crawl|spider|slurp|bingpreview|facebookexternalhit|embedly|curl/|wget/|python-requests|` +
	`python-urllib|aiohttp|go-http-client|java/|okhttp|httpclient|libwww|scrapy|headless|phantomjs|pingdom|uptime|` +
	`monitor|probe|check_http|zgrab|masscan|nmap|nikto|sqlmap|semrush|ahrefs|mj12|petalbot|bytespider|gptbot|ccbot|` +
	`preview|validator|lighthouse)`

// Agent is what a User-Agent says about its browser, system and device.
type Agent struct {
	Browser string
	// BrowserVersion is the major version, "" if unknown.
	BrowserVersion string
	OS, Device     string
	Bot            bool
}

var (
	botRegexp = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(BotPattern) })
	// The parser loads its definitions on first use.
	parser = sync.OnceValue(useragent.NewParser)
)

// IsBot applies BotPattern; no User-Agent at all is a script too.
func IsBot(ua string) bool {
	ua = strings.TrimSpace(ua)
	return ua == "" || ua == "-" || botRegexp().MatchString(ua)
}

// Parse classifies a User-Agent. bot is IsBot's answer, which Web analytics
// already has from its scan.
func Parse(ua string, bot bool) Agent {
	if bot {
		return botAgent()
	}
	parsed := parser().Parse(ua)
	if parsed.IsBot() {
		return botAgent()
	}
	result := Agent{
		Browser: string(parsed.Browser()), BrowserVersion: parsed.BrowserVersionMajor(),
		OS: string(parsed.OS()), Device: string(parsed.Device()),
	}
	if result.Browser == "" {
		result.Browser = Unknown
	}
	switch result.OS {
	case "":
		result.OS = Unknown
	case "MacOS":
		result.OS = "macOS"
	}
	if result.Device == "" {
		result.Device = Unknown
	}
	return result
}

func botAgent() Agent {
	return Agent{Browser: Crawlers, OS: Unknown, Device: "Bot", Bot: true}
}
