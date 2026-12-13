package spec

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_ParseBrowsers_ReadsWhatFormatBrowsersWrites(t *testing.T) {
	browsers := []BrowserStatus{
		{Name: BrowserChromium, Version: "Chrome/160.0.8195.19"}, {Name: "other", Problem: BrowserProblemSandbox},
	}
	assert.Equal(t, browsers, ParseBrowsers(FormatBrowsers(browsers)))
}

func Test_ParseBrowsers_LeavesOutWhatIsMalformed(t *testing.T) {
	for _, text := range []string{
		"", "chromium", "chromium;version=", "chromium;color=red", "<b>;version=1", "chromium;version=1 2",
		"chromium;version=" + strings.Repeat("9", 65),
	} {
		assert.Empty(t, ParseBrowsers(text), text)
	}
	assert.Len(t, ParseBrowsers(strings.Repeat("chromium;version=1,", 50)), maxBrowsers)
}
