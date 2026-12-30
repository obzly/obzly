package control_plane_services

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_IsProxyPathAllowed(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{"logs query allowed", http.MethodPost, "/api/v1/logs/query", true},
		{"streamed logs search allowed", http.MethodPost, "/api/v1/logs/query/stream/abc", true},
		{"logs field values allowed", http.MethodPost, "/api/v1/logs/query/field-values/abc", true},
		{"logs context allowed", http.MethodPost, "/api/v1/logs/query/context/abc", true},
		{"streamed panel query allowed", http.MethodPost, "/api/v1/projects/dashboards/abc/query/stream", true},
		{"logs tail allowed", http.MethodGet, "/api/v1/logs/tail/abc", true},
		{"ai usage allowed", http.MethodGet, "/api/v1/ai-usage/overview/abc", true},
		{"llm apps overview allowed", http.MethodGet, "/api/v1/ai-usage/llm/overview/abc", true},
		{"llm apps calls allowed", http.MethodGet, "/api/v1/ai-usage/llm/calls/abc", true},
		{"ai budgets allowed", http.MethodPut, "/api/v1/projects/abc/ai-budgets/def", true},
		{"ai budget status allowed", http.MethodGet, "/api/v1/projects/abc/ai-budgets/status", true},
		{"ai model prices allowed", http.MethodPost, "/api/v1/projects/abc/ai-model-prices/fill-common", true},
		{"ai settings allowed", http.MethodPut, "/api/v1/projects/abc/ai-settings", true},
		{"ai content allowed", http.MethodGet, "/api/v1/projects/abc/ai-content", true},
		{"llm agents allowed", http.MethodGet, "/api/v1/ai-usage/llm/agents/abc", true},
		{"coding agents allowed", http.MethodGet, "/api/v1/ai-usage/coding-agents/abc", true},
		{"alert rule activity allowed", http.MethodGet, "/api/v1/projects/abc/alert-rules/activity", true},
		{"alerts summary allowed", http.MethodGet, "/api/v1/projects/abc/alerts/summary", true},
		{"incident notifications allowed", http.MethodPut, "/api/v1/projects/abc/incident-notifications", true},
		{"message templates allowed", http.MethodPost, "/api/v1/settings/message-templates/preview", true},
		{"ingestion status allowed", http.MethodGet, "/api/v1/projects/abc/ingestion-status", true},
		{"web analytics report allowed", http.MethodGet, "/api/v1/projects/abc/web-analytics/report", true},
		{"web analytics settings allowed", http.MethodPut, "/api/v1/projects/abc/web-analytics/settings", true},
		{"inventory allowed", http.MethodGet, "/api/v1/inventory/assets/abc", true},
		{"cloud cost allowed", http.MethodPost, "/api/v1/cloud-cost/explore", true},
		{"removing a connection's cost allowed", http.MethodDelete,
			"/api/v1/cloud-cost/connections/0b9f1c2d-0000-0000-0000-000000000000", true},
		{"posture allowed", http.MethodPatch, "/api/v1/posture/findings/0b9f1c2d-0000-0000-0000-000000000000", true},
		{"posture prefix only", http.MethodGet, "/api/v1/posturex", false},
		{"cost receiver never proxied", http.MethodPost, "/v1/cloud/cost", false},
		{"projects allowed", http.MethodGet, "/api/v1/projects", true},
		{"dashboards allowed", http.MethodGet, "/api/v1/dashboards/xyz", true},
		// A typo in these prefixes silently 404s a whole page through the control plane.
		{"service map allowed (real route is /service-map)", http.MethodGet, "/api/v1/service-map/abc", true},
		{"correlation sessions allowed", http.MethodGet, "/api/v1/correlation/sessions/abc", true},
		{"traces query allowed", http.MethodPost, "/api/v1/traces/query/abc", true},
		{"traces summary allowed", http.MethodPost, "/api/v1/traces/query/summary/abc", true},
		{"traces service errors allowed", http.MethodPost, "/api/v1/traces/query/service-errors/abc", true},
		{"incident impact allowed", http.MethodGet, "/api/v1/correlation/sessions/abc/def/impact", true},
		{"metrics query allowed", http.MethodPost, "/api/v1/metrics/query/abc", true},
		{"metric label names allowed", http.MethodPost, "/api/v1/metrics/query/label-names/abc", true},
		{"disk usage allowed", http.MethodGet, "/api/v1/disk/usage", true},
		{"audit logs allowed", http.MethodGet, "/api/v1/audit-logs/global", true},
		{
			"synthetic screenshot allowed", http.MethodGet,
			"/api/v1/projects/abc/synthetics/screenshots/def", true,
		},
		{"synthetic screenshot upload denied", http.MethodPost, "/v1/synthetics/screenshots", false},
		{"rum web apps allowed", http.MethodGet, "/api/v1/projects/abc/rum/apps", true},
		{"rum web app create allowed", http.MethodPost, "/api/v1/projects/abc/rum/apps", true},
		{"rum web app update allowed", http.MethodPut, "/api/v1/projects/abc/rum/apps/def", true},
		{"rum web app delete allowed", http.MethodDelete, "/api/v1/projects/abc/rum/apps/def", true},
		{"rum overview allowed", http.MethodGet, "/api/v1/projects/abc/rum/overview", true},
		{"rum pages allowed", http.MethodGet, "/api/v1/projects/abc/rum/pages", true},
		{"rum page allowed", http.MethodGet, "/api/v1/projects/abc/rum/page", true},
		{"rum errors allowed", http.MethodGet, "/api/v1/projects/abc/rum/errors", true},
		{"rum error group allowed", http.MethodGet, "/api/v1/projects/abc/rum/errors/def", true},
		{"rum sessions allowed", http.MethodGet, "/api/v1/projects/abc/rum/sessions", true},
		{"rum session allowed", http.MethodGet, "/api/v1/projects/abc/rum/sessions/def", true},
		{"rum receiver never proxied", http.MethodPost, "/v1/rum", false},
		{"rum config never proxied", http.MethodGet, "/v1/rum/config", false},
		{"rum registry never proxied", http.MethodGet, "/v1/rum/registry", false},
		{"rum outside a project denied", http.MethodGet, "/api/v1/rum/apps", false},
		{"project api keys allowed", http.MethodGet, "/api/v1/projects/api-keys/abc", true},
		{"users me GET allowed", http.MethodGet, "/api/v1/users/me", true},
		{"users me PUT denied", http.MethodPut, "/api/v1/users/me", false},
		{"users list denied", http.MethodGet, "/api/v1/users", false},
		{"users signin denied", http.MethodPost, "/api/v1/users/signin", false},
		{"auth denied", http.MethodPost, "/api/v1/auth/site/exchange", false},
		{"sso denied", http.MethodGet, "/api/v1/sso/connectors", false},
		{"logs receiving denied", http.MethodPost, "/api/v1/logs/receiving/abc", false},
		{"docs denied", http.MethodGet, "/api/v1/docs/swagger/index.html", false},
		{"system denied", http.MethodGet, "/api/v1/system/health", false},
		{
			"system upgrade-status allowed (admin-only Site readiness)",
			http.MethodGet,
			"/api/v1/system/upgrade-status",
			true,
		},
		{"system upgrade-status denied for non-GET", http.MethodPost, "/api/v1/system/upgrade-status", false},
		{"system usage allowed (admin-only Site ingest and storage)", http.MethodGet, "/api/v1/system/usage", true},
		{"system usage denied for non-GET", http.MethodPost, "/api/v1/system/usage", false},
		{"system health allowed (admin-only)", http.MethodGet, "/api/v1/system/site-health", true},
		{"system health denied for non-GET", http.MethodDelete, "/api/v1/system/site-health", false},
		{"system health alerts allowed (admin-only)", http.MethodPut, "/api/v1/system/site-health/alerts", true},
		{"system health alerts denied for non-PUT", http.MethodGet, "/api/v1/system/site-health/alerts", false},
		{"root otlp denied (outside /api/v1)", http.MethodPost, "/v1/logs", false},
		{"jaeger root denied (outside /api/v1)", http.MethodGet, "/jaeger/api/traces", false},
		{"unknown api path denied (not allowlisted)", http.MethodGet, "/api/v1/something-new", false},
		{"bare /api/v1 denied", http.MethodGet, "/api/v1", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsProxyPathAllowed(tc.method, tc.path))
		})
	}
}

func Test_ProxyStepUpRequired(t *testing.T) {
	const keys = "/api/v1/projects/api-keys/p1"
	cases := []struct {
		name   string
		method string
		path   string
		body   string
		want   bool
	}{
		{"create", http.MethodPost, keys, `{"name":"Contoso"}`, true},
		{"delete", http.MethodDelete, keys + "/k1", ``, true},
		{"bulk delete", http.MethodPost, keys + "/bulk-delete", `{"ids":["k1"]}`, true},
		{"status change", http.MethodPut, keys + "/k1", `{"status":"DISABLED"}`, true},
		{"scope change", http.MethodPut, keys + "/k1", `{"scopes":["read"]}`, true},
		{"status in other case", http.MethodPut, keys + "/k1", `{"STATUS":"DISABLED"}`, true},
		{"unreadable update", http.MethodPut, keys + "/k1", `not json`, true},
		{"rename only", http.MethodPut, keys + "/k1", `{"name":"Fabrikam"}`, false},
		{"list", http.MethodGet, keys, ``, false},
		{"verify", http.MethodPost, keys + "/verify", `{"token":"x"}`, false},
		{"other route", http.MethodPost, "/api/v1/projects/p1/dashboards", `{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ProxyStepUpRequired(tc.method, tc.path, []byte(tc.body)))
		})
	}
}

// The RUM key is public and can only send, so web apps need no step-up.
func Test_ProxyStepUpRequired_RUMWebApps_NotAsked(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		assert.False(t, ProxyStepUpRequired(method, "/api/v1/projects/abc/rum/apps/def", []byte(`{"enabled":true}`)))
	}
}

func Test_ProxyStepUpCode(t *testing.T) {
	code := ProxyStepUpCode([]byte(`{"name":"Contoso","mfaCode":"123456"}`))
	if assert.NotNil(t, code) {
		assert.Equal(t, "123456", *code)
	}
	assert.Nil(t, ProxyStepUpCode([]byte(`{"name":"Contoso"}`)))
	assert.Nil(t, ProxyStepUpCode(nil))
}
