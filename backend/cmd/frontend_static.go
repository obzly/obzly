package main

import (
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// frontendDir holds the UI build; the image build writes a .br and a .gz copy
// next to each of its text files (scripts/precompress-frontend.mjs).
const frontendDir = "./ui/build"

const (
	// rumScriptPrefix is the browser script that other people's sites load
	// (frontend/rum). Its address is in their pages and never changes with a
	// release, unlike /assets/.
	rumScriptPrefix = "/rum/v1/"
	// rumScriptCache: a day, so a fix still reaches visitors soon, then an old
	// copy may be used once more while the browser fetches the new one, so no
	// page waits for it. Turning a web app off works within minutes instead: the
	// script asks for its settings on every page.
	rumScriptCache = "public, max-age=86400, stale-while-revalidate=86400"
)

// frontendAnswer is what frontendFallback answers a page request with.
type frontendAnswer struct {
	// file is "" for a JSON 404 (an asset the build doesn't have).
	file         string
	cacheControl string
	// precompressible: the build's .br/.gz copies may stand in for file
	// (never for runtime-config.js, which is written at each start).
	precompressible bool
	// anyOrigin lets pages of other sites load file with crossorigin set, which
	// keeps the browser from hiding their own errors that pass through it.
	anyOrigin bool
}

var (
	// gzipExcludedExtensions and gzipExcludedPaths are the gzip middleware's
	// exclusions (gzipResponse replaces its own test).
	gzipExcludedExtensions = map[string]bool{
		".png": true, ".gif": true, ".jpeg": true, ".jpg": true, ".ico": true, ".svg": true, ".pdf": true,
		".mp4": true,
	}
	// /sites/ (the control-plane proxy) and /ingest/ (its OTLP relay): a Site's
	// response may already be gzipped and would be corrupted by a second gzip.
	// /v1/rum: the gzip writer hides the connection its read deadline is set on.
	gzipExcludedPaths = regexp.MustCompile(`^/sites/|^/ingest/|^/mcp$|^/v1/rum`)
	// precompressedEncodings in order of preference, with their file suffix.
	precompressedEncodings = []struct{ name, suffix string }{{"br", ".br"}, {"gzip", ".gz"}}
)

// gzipResponse decides whether the gzip middleware compresses a response:
// its own rules, except a UI file served from a precompressed copy, which
// would otherwise be compressed twice.
func gzipResponse(staticDir, runtimeConfigFile string) func(c *gin.Context) bool {
	return func(c *gin.Context) bool {
		request := c.Request
		if !strings.Contains(request.Header.Get("Accept-Encoding"), "gzip") ||
			strings.Contains(request.Header.Get("Connection"), "Upgrade") ||
			gzipExcludedExtensions[filepath.Ext(request.URL.Path)] || gzipExcludedPaths.MatchString(request.URL.Path) {
			return false
		}
		// A matched route is never the UI fallback.
		if c.FullPath() != "" {
			return true
		}
		answer := resolveFrontendFile(staticDir, runtimeConfigFile, filepath.Clean("/"+request.URL.Path))
		if answer.file == "" || !answer.precompressible {
			return true
		}
		variant, _ := precompressedVariant(answer.file, request.Header.Get("Accept-Encoding"))
		return variant == ""
	}
}

// resolveFrontendFile maps a cleaned page request path to the UI file that
// answers it: the file itself, else index.html (the UI's own routes), except
// under /assets/ and /rum/v1/, where a missing file is a 404.
func resolveFrontendFile(staticDir, runtimeConfigFile, requestPath string) frontendAnswer {
	filePath := filepath.Join(staticDir, requestPath)
	isRuntimeConfig := requestPath == "/runtime-config.js"
	if isRuntimeConfig && runtimeConfigFile != "" {
		filePath = runtimeConfigFile
	}
	// With a slash: cleaning took it off the folder's own address.
	isRUMScript := strings.HasPrefix(requestPath+"/", rumScriptPrefix)
	if info, err := os.Stat(filePath); err == nil && !info.IsDir() {
		if isRUMScript {
			return frontendAnswer{file: filePath, cacheControl: rumScriptCache, precompressible: true, anyOrigin: true}
		}
		return frontendAnswer{file: filePath, cacheControl: cacheControlFor(requestPath),
			precompressible: !isRuntimeConfig}
	}
	// A page from before an upgrade asks for chunks the new build no longer has.
	// A 404 makes its import fail (the UI then reloads once); index.html would
	// arrive as a broken script, on a customer's page for the RUM one.
	if strings.HasPrefix(requestPath, "/assets/") || isRUMScript {
		return frontendAnswer{cacheControl: "no-cache"}
	}
	// index.html itself: never cached, see cacheControlFor.
	return frontendAnswer{file: filepath.Join(staticDir, "index.html"), cacheControl: cacheControlFor("/index.html"),
		precompressible: true}
}

// serveFrontendFile sends a UI file, from its precompressed copy when the
// client accepts one, so it isn't compressed again on every request.
func serveFrontendFile(c *gin.Context, answer frontendAnswer) {
	c.Header("Cache-Control", answer.cacheControl)
	c.Header("Vary", "Accept-Encoding")
	if answer.anyOrigin {
		c.Header("Access-Control-Allow-Origin", "*")
	}
	if answer.precompressible {
		if variant, encoding := precompressedVariant(answer.file, c.GetHeader("Accept-Encoding")); variant != "" {
			if file, err := os.Open(variant); err == nil {
				defer func() { _ = file.Close() }()
				if info, err := file.Stat(); err == nil {
					contentType := mime.TypeByExtension(filepath.Ext(answer.file))
					if contentType == "" {
						contentType = "application/octet-stream"
					}
					c.Header("Content-Type", contentType)
					c.Header("Content-Encoding", encoding)
					http.ServeContent(c.Writer, c.Request, "", info.ModTime(), file)
					return
				}
			}
		}
	}
	c.File(answer.file)
}

// precompressedVariant is filePath's precompressed copy the Accept-Encoding
// header allows (brotli first) and its encoding, or "". A copy older than
// the file (a build replaced without its copies) is ignored.
func precompressedVariant(filePath, acceptEncoding string) (string, string) {
	if acceptEncoding == "" {
		return "", ""
	}
	var original os.FileInfo
	for _, encoding := range precompressedEncodings {
		if !acceptsEncoding(acceptEncoding, encoding.name) {
			continue
		}
		variant, err := os.Stat(filePath + encoding.suffix)
		if err != nil || !variant.Mode().IsRegular() {
			continue
		}
		if original == nil {
			if original, err = os.Stat(filePath); err != nil {
				return "", ""
			}
		}
		if !variant.ModTime().Before(original.ModTime()) {
			return filePath + encoding.suffix, encoding.name
		}
	}
	return "", ""
}

// acceptsEncoding reads an Accept-Encoding header: coding is accepted when
// listed (or matched by "*") with a q-value above 0; its own entry wins
// over "*".
func acceptsEncoding(header, coding string) bool {
	wildcard := false
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		if name != coding && name != "*" {
			continue
		}
		quality := 1.0
		for _, param := range strings.Split(params, ";") {
			key, value, ok := strings.Cut(param, "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
					quality = parsed
				}
			}
		}
		if name == coding {
			return quality > 0
		}
		wildcard = quality > 0
	}
	return wildcard
}
