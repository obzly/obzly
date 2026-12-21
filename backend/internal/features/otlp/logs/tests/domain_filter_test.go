package otlp_logs_tests

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	api_keys "obzly/internal/features/api_keys"
	"obzly/internal/features/ingestrelay"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

// Collectors and server SDKs send no Origin: turning the filter on refused
// every OTLP log of the project.
func Test_OtlpHttpExport_DomainFilterOnWithoutOrigin_Accepted(t *testing.T) {
	fixture := setUpDomainFilterFixture(t)

	recorder := postOtlpLogs(t, fixture, fixture.ApiKey.Token, BuildExportRequest("from a collector"))

	assert.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
}

func Test_OtlpGrpcExport_DomainFilterOn_Accepted(t *testing.T) {
	fixture := setUpDomainFilterFixture(t)
	client := dialOtlpGrpc(t)

	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-api-key", fixture.ApiKey.Token)
	_, err := client.Export(ctx, BuildExportRequest("from a collector"))

	require.NoError(t, err)
}

func Test_OtlpHttpExport_DomainFilterOnFromABrowser_OnlyAllowedDomainsAccepted(t *testing.T) {
	fixture := setUpDomainFilterFixture(t)

	for name, tc := range map[string]struct {
		header, value string
		status        int
	}{
		"allowed origin":  {"Origin", "https://shop.example.com:8443", http.StatusOK},
		"allowed referer": {"Referer", "https://shop.example.com/cart?id=1", http.StatusOK},
		"other origin":    {"Origin", "https://example.net", http.StatusBadRequest},
		"other referer":   {"Referer", "https://example.net/page", http.StatusBadRequest},
		"opaque origin":   {"Origin", "null", http.StatusBadRequest},
	} {
		recorder := postOtlpLogsWithHeaders(t, fixture, map[string]string{tc.header: tc.value})
		assert.Equal(t, tc.status, recorder.Code, name)
	}
}

func Test_OtlpHttpExport_DomainFilterOnWithInvalidApiKey_Unauthorized(t *testing.T) {
	fixture := setUpDomainFilterFixture(t)

	recorder := postOtlpLogs(t, fixture, "lb_not-a-real-key", BuildExportRequest("should be rejected"))

	assert.Equal(t, http.StatusUnauthorized, recorder.Code)
}

func Test_OtlpHttpExport_RelayedFromABrowser_DomainFilterJudgesItsOrigin(t *testing.T) {
	cp := newRelaySigner(t)
	fixture := setUpDomainFilterFixture(t)
	token := cp.token(t, relaySiteID, "203.0.113.7", nil)

	for origin, status := range map[string]int{
		"":                         http.StatusOK,
		"https://shop.example.com": http.StatusOK,
		"https://example.net":      http.StatusBadRequest,
	} {
		recorder := postOtlpLogsWithHeaders(t, fixture, map[string]string{
			ingestrelay.Header: token, "Origin": origin,
		})
		assert.Equal(t, status, recorder.Code, "origin %q", origin)
	}
}

// setUpDomainFilterFixture is a project that allows only shop.example.com,
// with a key that may also be used through the relay.
func setUpDomainFilterFixture(t *testing.T) *TestFixture {
	t.Helper()
	router := CreateOtlpTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	project := projects_testing.CreateTestProjectWithConfiguration(
		"OTLP Domain Filter "+uuid.NewString()[:8], user, router,
		&projects_testing.ProjectConfigurationDTO{
			IsFilterByDomain: true, AllowedDomains: []string{"shop.example.com"},
		})
	key := api_keys.CreateTestApiKeyWithScopes("Collector", project.ID, user.Token, router,
		api_keys.ScopeIngest, api_keys.ScopeRelay)
	return &TestFixture{Router: router, User: user, ApiKey: key, ProjectID: project.ID.String()}
}

func postOtlpLogsWithHeaders(
	t *testing.T,
	fixture *TestFixture,
	headers map[string]string,
) *httptest.ResponseRecorder {
	t.Helper()
	body, err := proto.Marshal(BuildExportRequest("from a browser"))
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-API-Key", fixture.ApiKey.Token)
	for name, value := range headers {
		if value != "" {
			req.Header.Set(name, value)
		}
	}
	recorder := httptest.NewRecorder()
	fixture.Router.ServeHTTP(recorder, req)
	return recorder
}
