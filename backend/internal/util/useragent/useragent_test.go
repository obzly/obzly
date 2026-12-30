package useragent

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

const chromeOnMac = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) " +
	"Chrome/149.0.0.0 Safari/537.36"

func Test_Parse_NamesBrowserSystemAndDevice(t *testing.T) {
	assert.Equal(t, Agent{Browser: "Chrome", BrowserVersion: "149", OS: "macOS", Device: "Desktop"},
		Parse(chromeOnMac, false))
	assert.Equal(t, Agent{Browser: "Safari", BrowserVersion: "26", OS: "iOS", Device: "Mobile"},
		Parse("Mozilla/5.0 (iPhone; CPU iPhone OS 26_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) "+
			"Version/26.1 Mobile/15E148 Safari/604.1", false))
	assert.Equal(t, Agent{Browser: Unknown, OS: Unknown, Device: Unknown}, Parse("something else", false))
}

func Test_IsBot_CrawlersScriptsAndObzlysOwnProbes(t *testing.T) {
	for ua, want := range map[string]bool{
		chromeOnMac:                   false,
		"":                            true,
		" - ":                         true,
		chromeOnMac + " obzly-probe":  true,
		"curl/8.9.1":                  true,
		"Mozilla/5.0 Googlebot/2.1":   true,
		"Mozilla/5.0 HeadlessChrome/": true,
	} {
		assert.Equal(t, want, IsBot(ua), ua)
	}
	assert.Equal(t, Agent{Browser: Crawlers, OS: Unknown, Device: "Bot", Bot: true}, Parse(chromeOnMac, true))
}

func Test_IsBot_WithHealthChecksToolsAndPhones_TellsThemFromVisitors(t *testing.T) {
	for _, ua := range []string{
		"ELB-HealthChecker/2.0",
		"Amazon-Route53-Health-Check-Service (ref 00000000-0000-0000-0000-000000000000)",
		"Envoy/HC", "Consul Health Check", "GoogleHC/1.0", "kube-probe/1.31", "Prometheus/2.53.0",
		"Blackbox Exporter/0.25.0", "Mozilla/5.0 (compatible; StatusCake)", "Site24x7", "k6/0.49.0 (https://k6.io/)",
		"ApacheBench/2.3", "axios/1.7.2", "PostmanRuntime/7.39.0",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; Claude-User/1.0; +Claude-User@anthropic.com)",
		"Mozilla/5.0 (compatible; Perplexity-User/1.0; +https://perplexity.ai/perplexity-user)",
		"Mozilla/5.0 (compatible; MistralAI-User/1.0)",
		"Mozilla/5.0 (compatible; MJ12bot/v1.4.8)", "ubot/1.0", "bot/1.0",
	} {
		assert.True(t, IsBot(ua), ua)
	}
	for _, ua := range []string{
		"okhttp/4.12.0",
		"ContosoShop/812 CFNetwork/1568.100.1 Darwin/24.0.0",
		"Mozilla/5.0 (Linux; Android 13; CUBOT P80) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 " +
			"Mobile Safari/537.36",
		"Mozilla/5.0 (Linux; Android 12; Lenovo K6 Note) AppleWebKit/537.36 Chrome/126.0.0.0 Mobile Safari/537.36",
	} {
		assert.False(t, IsBot(ua), ua)
		assert.False(t, Parse(ua, false).Bot, ua)
	}
}

func Test_CrawlerName_KnownOnesByNameOthersByTheirProduct(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)": "Googlebot",
		"Mozilla/5.0 (compatible; GPTBot/1.2; +https://openai.com/gptbot)":         "GPTBot",
		"ELB-HealthChecker/2.0": "AWS load balancer health check",
		"Mozilla/5.0 (compatible; ContosoBot/3.1; +https://example.com/bot)": "ContosoBot",
		"internal-monitor 2":                "internal-monitor",
		"python-requests/2.32.0":            "Python",
		"-":                                 NoUserAgent,
		"":                                  NoUserAgent,
		chromeOnMac + " obzly-probe/1.3.10": "Obzly probe",
	} {
		assert.Equal(t, want, CrawlerName(ua), ua)
	}
}
