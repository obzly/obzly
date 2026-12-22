package logs_receiving

import (
	"net/http"
	"strings"
)

// OriginHost is the host a browser says its request comes from, by Origin or
// else Referer, without scheme and port. Empty for any other sender.
func OriginHost(header http.Header) string {
	origin := header.Get("Origin")
	if origin == "" {
		origin = header.Get("Referer")
	}
	origin = strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://")
	if end := strings.IndexAny(origin, "/?:"); end != -1 {
		origin = origin[:end]
	}
	return origin
}
