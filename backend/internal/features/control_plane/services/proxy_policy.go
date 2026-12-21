package control_plane_services

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// proxyDenylist is checked before proxyAllowlist, so an over-broad allowlist entry can't
// expose these: a Site's local auth, SSO, raw ingest, admin/docs and /users/ (see
// ARCHITECTURE.md "Multi-site: control plane and Sites").
var proxyDenylist = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/auth/`),
	regexp.MustCompile(`^/api/v1/sso/`),
	regexp.MustCompile(`^/api/v1/logs/receiving/`),
	regexp.MustCompile(`^/api/v1/docs/`),
	regexp.MustCompile(`^/api/v1/system/`),
	regexp.MustCompile(`^/api/v1/users/`),
}

// proxyAllowlist is every Site-scoped route the frontend calls: the query/data surface,
// never identity/admin, which stays central.
var proxyAllowlist = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/disk(/|$)`),
	regexp.MustCompile(`^/api/v1/audit-logs(/|$)`),
	regexp.MustCompile(`^/api/v1/settings(/|$)`),
	regexp.MustCompile(`^/api/v1/plans(/|$)`),
	regexp.MustCompile(`^/api/v1/projects(/|$)`),
	regexp.MustCompile(`^/api/v1/api-keys(/|$)`),
	regexp.MustCompile(`^/api/v1/logs/query(/|$)`),
	regexp.MustCompile(`^/api/v1/logs/tail(/|$)`),
	regexp.MustCompile(`^/api/v1/traces/query(/|$)`),
	regexp.MustCompile(`^/api/v1/metrics/query(/|$)`),
	regexp.MustCompile(`^/api/v1/service-map(/|$)`),
	regexp.MustCompile(`^/api/v1/correlation(/|$)`),
	regexp.MustCompile(`^/api/v1/dashboards(/|$)`),
	regexp.MustCompile(`^/api/v1/ai-usage(/|$)`),
	regexp.MustCompile(`^/api/v1/inventory(/|$)`),
	regexp.MustCompile(`^/api/v1/cloud-cost(/|$)`),
	regexp.MustCompile(`^/api/v1/posture(/|$)`),
}

// IsProxyPathAllowed checks an already path.Clean-ed sub-path. GET /api/v1/users/me is
// the one exception to the /users/ deny entry; the frontend needs it per Site.
func IsProxyPathAllowed(method, cleanedPath string) bool {
	if cleanedPath != "/api/v1" && !strings.HasPrefix(cleanedPath, "/api/v1/") {
		return false
	}
	if cleanedPath == "/api/v1/users/me" && method == http.MethodGet {
		return true
	}
	// The only /system/ route the UI needs per Site: admin-only and read-only.
	if cleanedPath == "/api/v1/system/upgrade-status" && method == http.MethodGet {
		return true
	}
	// Settings → Overview's per-Site ingest and storage; admin-only, read-only.
	if cleanedPath == "/api/v1/system/usage" && method == http.MethodGet {
		return true
	}
	// Settings → Health and where its alert goes; admin-only.
	if cleanedPath == "/api/v1/system/site-health" && method == http.MethodGet ||
		cleanedPath == "/api/v1/system/site-health/alerts" && method == http.MethodPut {
		return true
	}
	for _, re := range proxyDenylist {
		if re.MatchString(cleanedPath) {
			return false
		}
	}
	for _, re := range proxyAllowlist {
		if re.MatchString(cleanedPath) {
			return true
		}
	}
	return false
}

// apiKeyWritePath is a project's API keys (create, bulk-delete, verify) or one key.
var apiKeyWritePath = regexp.MustCompile(`^/api/v1/projects/api-keys/[^/]+(/[^/]+)?$`)

// ProxyStepUpRequired reports whether a proxied Site request is a sensitive
// action the control plane must confirm with the user's step-up first: an API
// key created, deleted, re-enabled, disabled or given other scopes (the same
// actions the Site's api_keys service asks a local session to confirm).
func ProxyStepUpRequired(method, cleanedPath string, body []byte) bool {
	if !apiKeyWritePath.MatchString(cleanedPath) || strings.HasSuffix(cleanedPath, "/verify") {
		return false
	}
	switch method {
	case http.MethodPost, http.MethodDelete:
		return true
	case http.MethodPut:
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return true
		}
		// The Site decodes keys case-insensitively, so "STATUS" counts too.
		for key := range fields {
			if strings.EqualFold(key, "status") || strings.EqualFold(key, "scopes") {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// ProxyStepUpCode is the mfaCode of a proxied JSON body, if any.
func ProxyStepUpCode(body []byte) *string {
	var request struct {
		MFACode *string `json:"mfaCode"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil
	}
	return request.MFACode
}
