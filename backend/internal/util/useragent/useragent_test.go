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
