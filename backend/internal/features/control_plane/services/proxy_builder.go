package control_plane_services

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"time"

	control_plane_models "obzly/internal/features/control_plane/models"
	"obzly/internal/util/logger"
)

// statusClientClosedRequest (nginx's 499) is logged for a proxied request
// whose client went away before the Site answered.
const statusClientClosedRequest = 499

// proxyTransport is shared by every proxied request (it pools per host). No overall
// Timeout because Live Tail streams; cancellation comes from the inbound request's
// context. Built on newHardenedTransport, so every dial is egress-checked.
var proxyTransport = func() *http.Transport {
	t := newHardenedTransport()
	t.ResponseHeaderTimeout = siteResponseHeaderTimeout
	return t
}()

// siteResponseHeaderTimeout is longer than a Site's own query deadline (170s), so a slow
// search ends with the Site's 408, not a 502 here. Load balancers need an idle timeout
// at least this long.
const siteResponseHeaderTimeout = 180 * time.Second

// siteResponseHeaders are the only Site response headers that reach the browser. A
// Site's answer is served on the control plane's origin, so anything else (CSP, HSTS,
// CORS, Clear-Site-Data, NEL, Refresh, Link...) would let a Site set policy for it.
var siteResponseHeaders = map[string]bool{
	"Content-Type":        true,
	"Content-Length":      true,
	"Content-Encoding":    true,
	"Content-Disposition": true,
	"Retry-After":         true,
	"X-Accel-Buffering":   true,
	"X-Request-Id":        true,
	"Etag":                true,
	"Last-Modified":       true,
}

// BuildReverseProxy returns a one-shot reverse proxy for one request to site, sending
// token as the Bearer credential. The caller must already have set req.URL.Path to the
// Site-relative path. clientIP (gin's ClientIP, honoring TRUSTED_PROXIES) is forwarded
// as X-Forwarded-For so the Site sees the real user, not the proxy in front of us.
func BuildReverseProxy(site *control_plane_models.Site, token, clientIP string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(site.ApiURL)
	if err != nil {
		return nil, fmt.Errorf("invalid site api url: %w", err)
	}

	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// Never forward a browser-supplied credential, cookie or forwarding header;
			// only the Site token this control plane minted is injected.
			for _, header := range []string{
				"Authorization", "Proxy-Authorization", "Cookie", "X-Api-Key",
				"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded",
				"X-Real-Ip", "X-Original-Url", "X-Rewrite-Url",
				// Nothing on a Site upgrades; a tunnel would bypass the path policy.
				"Upgrade", "Connection",
			} {
				r.Out.Header.Del(header)
			}
			r.SetXForwarded()
			if clientIP != "" {
				r.Out.Header.Set("X-Forwarded-For", clientIP)
			}

			r.Out.URL.Scheme = target.Scheme
			r.Out.URL.Host = target.Host
			r.Out.Host = target.Host
			r.Out.Header.Set("Authorization", "Bearer "+token)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return errors.New("site tried to switch protocols")
			}
			for name := range resp.Header {
				if !siteResponseHeaders[name] {
					resp.Header.Del(name)
				}
			}
			replaceRedirect(resp, site.ID)
			replaceNonJSONServerError(resp, site.ID)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				// The browser left (a new time range, another page): not
				// the Site failing, so not a 502, which hid real ones.
				logger.GetLogger().Debug("site proxy request canceled by the client", "site", site.ID)
				w.WriteHeader(statusClientClosedRequest)
				return
			}
			logger.GetLogger().Warn("site proxy request failed", "site", site.ID, "error", err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"site unreachable"}`))
		},
		// Flush after every write so Live Tail's NDJSON stream isn't buffered.
		FlushInterval: -1,
		Transport:     proxyTransport,
	}, nil
}

// replaceRedirect turns a Site's 3xx into a 502. Site API routes never redirect, and
// the browser would follow one on the control plane's origin with the user's
// Authorization header, replaying the request against any route the Location names.
// 304 is no redirect (it has no Location) and passes.
func replaceRedirect(resp *http.Response, siteID string) {
	if resp.StatusCode < 300 || resp.StatusCode >= 400 || resp.StatusCode == http.StatusNotModified {
		return
	}
	status := resp.StatusCode
	replaceBody(resp, http.StatusBadGateway, fmt.Sprintf(
		"site %s answered with a redirect (HTTP %d), which the control plane does not follow", siteID, status,
	))
}

// replaceNonJSONServerError replaces a Site's non-JSON 5xx body (e.g. an ingress HTML
// page) with a short JSON error, keeping the status code.
func replaceNonJSONServerError(resp *http.Response, siteID string) {
	if resp.StatusCode < 500 {
		return
	}
	if mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil &&
		(mediaType == "application/json" || mediaType == "application/problem+json") {
		return
	}

	replaceBody(resp, resp.StatusCode, fmt.Sprintf(
		"site %s is unavailable (HTTP %d from the site) - it may be restarting or deploying", siteID, resp.StatusCode,
	))
}

func replaceBody(resp *http.Response, status int, message string) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	body := fmt.Sprintf(`{"error":%s}`, strconv.Quote(message))
	resp.StatusCode = status
	resp.Status = fmt.Sprintf("%d %s", status, http.StatusText(status))
	resp.Body = io.NopCloser(bytes.NewReader([]byte(body)))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Disposition")
}
