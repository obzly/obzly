package rum_core

import (
	"errors"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
)

// ErrInvalidOrigin: not an allowed site in the form https://host[:port].
var ErrInvalidOrigin = errors.New("must look like https://www.example.com or https://*.example.com, without a path " +
	"(http:// only for localhost)")

const maxHostLength = 253

// NormalizeOrigin checks and canonicalizes one allowed site: scheme, host and
// port only, lower case, no default port, an optional leading "*." label.
func NormalizeOrigin(raw string) (string, error) {
	scheme, host, port, ok := parseOrigin(strings.TrimSpace(raw))
	if !ok {
		return "", ErrInvalidOrigin
	}
	name, wildcard := strings.CutPrefix(host, "*.")
	// "*.com" would allow the whole internet.
	if !validHost(name) || wildcard && !strings.Contains(name, ".") {
		return "", ErrInvalidOrigin
	}
	if scheme == "http" && host != "localhost" && host != "127.0.0.1" {
		return "", ErrInvalidOrigin
	}
	return joinOrigin(scheme, host, port), nil
}

// OriginAllowed reports whether a request's Origin header is one of allowed
// (NormalizeOrigin's form). Scheme, host and port must all match; "*." stands
// for one or more labels, so it doesn't cover the bare domain itself.
func OriginAllowed(origin string, allowed []string) bool {
	scheme, host, port, ok := parseOrigin(origin)
	if !ok || !validHost(host) {
		return false
	}
	sent := joinOrigin(scheme, host, port)
	for _, entry := range allowed {
		if entry == sent {
			return true
		}
		entryScheme, entryHost, entryPort, ok := parseOrigin(entry)
		suffix, wildcard := strings.CutPrefix(entryHost, "*")
		if ok && wildcard && len(suffix) > 1 && suffix[0] == '.' && entryScheme == scheme && entryPort == port &&
			len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// parseOrigin splits scheme://host[:port], lower-cased, with a scheme's
// default port as "". Anything more (path, userinfo, query) isn't an origin.
func parseOrigin(raw string) (scheme, host, port string, ok bool) {
	scheme, rest, found := strings.Cut(raw, "://")
	scheme = strings.ToLower(scheme)
	if !found || scheme != "http" && scheme != "https" {
		return "", "", "", false
	}
	host, port, hasPort := strings.Cut(rest, ":")
	if hasPort {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return "", "", "", false
		}
		port = strconv.FormatUint(number, 10)
		if scheme == "http" && number == 80 || scheme == "https" && number == 443 {
			port = ""
		}
	}
	if host == "" {
		return "", "", "", false
	}
	// Browsers send an international name in its ASCII form.
	if strings.IndexFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		name, wildcard := strings.CutPrefix(host, "*.")
		ascii, err := idna.Lookup.ToASCII(name)
		if err != nil {
			return "", "", "", false
		}
		host = ascii
		if wildcard {
			host = "*." + ascii
		}
	}
	return scheme, strings.ToLower(host), port, true
}

func joinOrigin(scheme, host, port string) string {
	if port == "" {
		return scheme + "://" + host
	}
	return scheme + "://" + host + ":" + port
}

func validHost(host string) bool {
	if host == "" || len(host) > maxHostLength {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}
