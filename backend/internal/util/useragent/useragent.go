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
	// NoUserAgent is CrawlerName's answer for a request without one.
	NoUserAgent = "No user agent"

	maxProductTokens = 12
)

// BotPattern marks crawlers, health checks, monitors, load tests, scanners
// and scripts by User-Agent. It runs in Go and in DuckDB (both RE2). "bot"
// spares Cubot phones, whose browsers name the device. okhttp is left out:
// it is what Android apps send for their users.
const BotPattern = `(?i)((?:^|[^u]|^u|[^c]u)bot|crawl|spider|slurp|bingpreview|facebookexternalhit|embedly|curl/|wget/|` +
	`python-requests|python-urllib|python-httpx|aiohttp|go-http-client|java/|httpclient|libwww|scrapy|headless|` +
	`phantomjs|pingdom|uptime|monitor|probe|check_http|zgrab|masscan|nmap|nikto|sqlmap|semrush|ahrefs|mj12|` +
	`petalbot|bytespider|gptbot|ccbot|preview|validator|lighthouse|` +
	`health-?_?check|route53|envoy/hc|consul health|googlehc|prometheus|blackbox|statuscake|site24x7|` +
	`\bk6/[0-9]|apachebench|axios/|postman|insomnia/|node-fetch|undici|` +
	`(?:claude|perplexity|mistralai|chatgpt)-user|claude-web|anthropic-ai|cohere-ai|meta-external)`

// knownCrawlers name crawlers by a lowercase part of their User-Agent,
// first match wins: search engines, AI, link previews, SEO tools, health
// checks and monitors, then scripts and load tests.
var knownCrawlers = []struct{ marker, name string }{
	{"googlebot", "Googlebot"}, {"google-inspectiontool", "Google Search Console"}, {"adsbot-google", "Google AdsBot"},
	{"bingbot", "Bingbot"}, {"bingpreview", "Bing preview"}, {"duckduckbot", "DuckDuckBot"},
	{"duckassistbot", "DuckAssistBot"}, {"yandexbot", "YandexBot"}, {"baiduspider", "Baiduspider"},
	{"applebot", "Applebot"}, {"petalbot", "PetalBot"}, {"slurp", "Yahoo Slurp"}, {"amazonbot", "Amazonbot"},
	{"gptbot", "GPTBot"}, {"oai-searchbot", "OAI-SearchBot"}, {"chatgpt-user", "ChatGPT-User"},
	{"claudebot", "ClaudeBot"}, {"claude-user", "Claude-User"}, {"claude-searchbot", "Claude-SearchBot"},
	{"claude-web", "Claude-Web"}, {"anthropic-ai", "Anthropic AI"}, {"perplexitybot", "PerplexityBot"},
	{"perplexity-user", "Perplexity-User"}, {"mistralai-user", "MistralAI-User"}, {"ccbot", "CCBot"},
	{"bytespider", "Bytespider"}, {"meta-external", "Meta AI"}, {"cohere-ai", "Cohere AI"},
	{"facebookexternalhit", "Facebook preview"}, {"twitterbot", "Twitterbot"}, {"linkedinbot", "LinkedInBot"},
	{"slackbot", "Slackbot"}, {"discordbot", "Discordbot"}, {"telegrambot", "TelegramBot"},
	{"semrush", "SemrushBot"}, {"ahrefs", "AhrefsBot"}, {"mj12bot", "MJ12bot"}, {"dotbot", "DotBot"},
	{"elb-healthchecker", "AWS load balancer health check"}, {"route53", "Route 53 health check"},
	{"googlehc", "Google Cloud health check"}, {"envoy/hc", "Envoy health check"},
	{"consul health", "Consul health check"}, {"kube-probe", "Kubernetes probe"}, {"obzly-probe", "Obzly probe"},
	{"blackbox", "Prometheus blackbox"}, {"prometheus", "Prometheus"}, {"pingdom", "Pingdom"},
	{"uptimerobot", "UptimeRobot"}, {"statuscake", "StatusCake"}, {"site24x7", "Site24x7"},
	{"headlesschrome", "Headless Chrome"}, {"lighthouse", "Lighthouse"}, {"curl/", "curl"}, {"wget/", "Wget"},
	{"python-", "Python"}, {"aiohttp", "Python"}, {"go-http-client", "Go HTTP client"},
	{"httpclient", "HTTP client library"}, {"java/", "Java"}, {"axios/", "axios"}, {"node-fetch", "Node.js"},
	{"undici", "Node.js"}, {"postman", "Postman"}, {"insomnia/", "Insomnia"}, {"k6/", "k6"},
	{"apachebench", "ApacheBench"},
}

// productTokens are a User-Agent's product names ("Name" of "Name/1.0").
var productTokens = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_.-]{1,39}`)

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

// CrawlerName names the crawler, monitor or script behind a User-Agent
// that IsBot marks: a known one by its usual name, any other by the product
// that calls itself one, else by the first product token.
func CrawlerName(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" || ua == "-" {
		return NoUserAgent
	}
	lower := strings.ToLower(ua)
	for _, known := range knownCrawlers {
		if strings.Contains(lower, known.marker) {
			return known.name
		}
	}
	for _, token := range productTokens.FindAllString(ua, maxProductTokens) {
		if IsBot(token + "/") {
			return token
		}
	}
	if first := productTokens.FindString(ua); first != "" {
		return first
	}
	return Unknown
}

func botAgent() Agent {
	return Agent{Browser: Crawlers, OS: Unknown, Device: "Bot", Bot: true}
}
