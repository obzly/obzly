package rum_core

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// MaxPathLength bounds a stored page or request address, in characters.
	MaxPathLength = 512

	maskedID    = "{id}"
	maskedEmail = "{email}"

	minHexIDLength = 8
	minTokenLength = 20
)

// "4.17.21" and "3.4.0-beta.1": no mail server. The browser script has the same pattern.
var version = regexp.MustCompile(`(?i)^\d+(?:\.\d+){1,2}(?:-[a-z]+\d*(?:\.\d+)*)?$`)

// IsVersion tells a package ("lodash@4.17.21") from an email by what follows the @.
func IsVersion(domain string) bool {
	return domain != "" && domain[0] >= '0' && domain[0] <= '9' && version.MatchString(domain)
}

// MaskPath makes a page path safe to store: no query or hash, and segments
// that look like an id or an email replaced. The browser script masks the
// same way before sending (testdata/mask_paths.json holds the shared cases);
// this repeats it, because anyone can send events without the script.
func MaskPath(path string) string {
	if !strings.HasPrefix(path, "/") {
		return "/"
	}
	if end := strings.IndexAny(path, "?#"); end >= 0 {
		path = path[:end]
	}
	segments := strings.Split(path, "/")
	masked := false
	for i, segment := range segments {
		if replacement := maskSegment(segment); replacement != "" {
			segments[i], masked = replacement, true
		}
	}
	if masked {
		path = strings.Join(segments, "/")
	}
	return Truncate(path, MaxPathLength)
}

// MaskURL is MaskPath for a request's address: a path on the page's own site,
// or origin and path of another. False for anything else (data:, blob:, a
// malformed address).
func MaskURL(raw string) (string, bool) {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		return MaskPath(raw), true
	}
	scheme, rest, found := strings.Cut(raw, "://")
	if !found {
		return "", false
	}
	authority, path := rest, ""
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority, path = rest[:end], rest[end:]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	scheme, host, port, ok := parseOrigin(scheme + "://" + authority)
	if !ok || !validHost(host) {
		return "", false
	}
	return Truncate(joinOrigin(scheme, host, port)+MaskPath(path), MaxPathLength), true
}

// Truncate cuts s to at most limit characters, never inside one.
func Truncate(s string, limit int) string {
	if len(s) <= limit || utf8.RuneCountInString(s) <= limit {
		return s
	}
	count := 0
	for i := range s {
		if count == limit {
			return s[:i]
		}
		count++
	}
	return s
}

// maskSegment is what a path segment is replaced with, "" to keep it.
func maskSegment(segment string) string {
	decoded := segment
	if strings.IndexByte(segment, '%') >= 0 {
		if plain, err := url.PathUnescape(segment); err == nil {
			decoded = plain
		}
	}
	if name, domain, found := strings.Cut(decoded, "@"); found {
		if name != "" && IsVersion(domain) {
			return ""
		}
		return maskedEmail
	}
	if looksLikeID(decoded) {
		return maskedID
	}
	return ""
}

// looksLikeID: all digits, a UUID, hex with a digit, or a long token mixing
// letters and digits. The last covers a UUID too.
func looksLikeID(s string) bool {
	digits, hexLetters, otherLetters, others := 0, 0, 0, 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F':
			hexLetters++
		case r >= 'g' && r <= 'z' || r >= 'G' && r <= 'Z':
			otherLetters++
		default:
			others++
		}
	}
	if digits == 0 {
		return isUUID(s)
	}
	length := digits + hexLetters + otherLetters + others
	switch {
	case digits == length:
		return true
	case digits+hexLetters == length && length >= minHexIDLength:
		return true
	case length >= minTokenLength && hexLetters+otherLetters > 0:
		return true
	}
	return isUUID(s)
}

// isUUID covers the ones without a digit or without a letter.
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
