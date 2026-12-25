package webanalytics

import (
	"regexp"
	"strings"
)

const (
	directReferrer = "(direct or none)"
	otherHost      = "(other hosts)"
)

// scannerPaths: 404s that are vulnerability scanners probing for software
// the site doesn't run.
var scannerPaths = regexp.MustCompile(`(?i)(wp-login|wp-admin|wp-content|wp-includes|xmlrpc\.php|/\.env|/\.git|` +
	`phpmyadmin|/cgi-bin/|\.php$|/admin\.|/vendor/phpunit|/boaform|/actuator|/\.aws|/\.ssh|/config\.json|` +
	`/server-status|/owa/|/autodiscover|/solr/|/HNAP1|\.asp$|\.aspx$|/shell|/eval-stdin)`)

// searchReferrers: referring hosts that are search engines.
var searchReferrers = regexp.MustCompile(`(?i)(^|\.)(google|bing|duckduckgo|yahoo|yandex|baidu|ecosia|qwant|` +
	`startpage|brave|search)\.`)

// notFoundTag tells a scanner's probe from a broken link.
func notFoundTag(path string, referred int64) string {
	switch {
	case scannerPaths.MatchString(path):
		return "scanner"
	case referred > 0:
		return "broken link"
	default:
		return ""
	}
}

// referrerTag marks search engines.
func referrerTag(host string) string {
	if host != directReferrer && searchReferrers.MatchString(host) {
		return "search"
	}
	return ""
}

// staticExtensionsText is the setting's stored form.
func staticExtensionsText(extensions []string) string {
	return strings.Join(extensions, " ")
}
