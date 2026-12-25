package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var hostNamePattern = regexp.MustCompile(
	`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// ParseRumPublicHosts is RUM_PUBLIC_HOSTS as bare lower-case host names. An entry
// that could never match a request (a URL, a wildcard) is an error: it would leave
// sign-in open on a host the operator believes is closed. So is publicURL's own
// host, where nobody could sign in any more.
func ParseRumPublicHosts(raw, publicURL string) ([]string, error) {
	appHost := ""
	if parsed, err := url.Parse(publicURL); err == nil {
		appHost = HostName(parsed.Host)
	}
	var hosts []string
	for entry := range strings.SplitSeq(raw, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		host := HostName(entry)
		switch {
		case strings.Contains(entry, "/") || !hostNamePattern.MatchString(host):
			return nil, fmt.Errorf("%q is not a host name like rum.example.com", entry)
		case host == appHost:
			return nil, fmt.Errorf("%q is the host of PUBLIC_URL, where people sign in", entry)
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

// HostName is a Host header's name: lower case, without port or trailing dot.
func HostName(host string) string {
	// The first colon, not the last: "rum.example.com:1:2" must not pass for
	// another host.
	if name, _, hasPort := strings.Cut(host, ":"); hasPort && !strings.HasPrefix(host, "[") {
		host = name
	}
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
}
