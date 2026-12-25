package rum_receiving_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"obzly/internal/features/cloudcost"
	logs_receiving "obzly/internal/features/logs/receiving"
	"obzly/internal/features/otlp"
	otlp_logs "obzly/internal/features/otlp/logs"
	otlp_metrics "obzly/internal/features/otlp/metrics"
	otlp_traces "obzly/internal/features/otlp/traces"
	"obzly/internal/features/posture"
	projects_controllers "obzly/internal/features/projects/controllers"
	projects_testing "obzly/internal/features/projects/testing"
	prometheus_remotewrite "obzly/internal/features/prometheus/remotewrite"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/features/screenshots"
	users_enums "obzly/internal/features/users/enums"
	users_testing "obzly/internal/features/users/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
)

// The key is in every visitor's page, so it must open nothing but /v1/rum.
func Test_RUMKey_IsRefusedByEveryOtherReceiver(t *testing.T) {
	key := rum_core.KeyPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	router := gin.New()
	otlpRoutes := router.Group("/", otlp.RelayMiddleware())
	otlp_logs.GetHTTPController().RegisterRoutes(otlpRoutes)
	otlp_traces.GetHTTPController().RegisterRoutes(otlpRoutes)
	otlp_metrics.GetHTTPController().RegisterRoutes(otlpRoutes)
	prometheus_remotewrite.GetHTTPController().RegisterRoutes(router)
	cloudcost.GetController().RegisterReceiver(router)
	posture.GetController().RegisterReceiver(router)
	screenshots.GetController().RegisterReceiver(router)
	receivers := router.Routes()
	assert.GreaterOrEqual(t, len(receivers), 7)

	for _, route := range receivers {
		for header, value := range map[string]string{"X-API-Key": key, "Authorization": "Bearer " + key} {
			req := httptest.NewRequest(route.Method, route.Path+"?key="+key, strings.NewReader("{}"))
			req.Header.Set(header, value)
			req.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			assert.Equal(t, http.StatusUnauthorized, recorder.Code, "%s %s with %s: %s",
				route.Method, route.Path, header, recorder.Body.String())
		}
	}

	// The older log API names the project in its path; it checks a key where
	// the project requires one.
	api := projects_testing.CreateTestRouter(projects_controllers.GetProjectController(),
		logs_receiving.GetReceivingController())
	project := projects_testing.CreateSecureTestProject("RUM key "+uuid.NewString()[:8],
		users_testing.CreateTestUser(users_enums.UserRoleMember), api)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/logs/receiving/"+project.ID.String(),
		strings.NewReader(`{"logs":[{"level":"INFO","message":"x"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", key)
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, req)
	assert.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())

	for _, service := range []string{"logs.v1.Logs", "trace.v1.Trace", "metrics.v1.Metrics"} {
		_, err := otlp.AuthorizeStream(context.Background(), &tap.Info{
			FullMethodName: "/opentelemetry.proto.collector." + service + "Service/Export",
			Header:         metadata.Pairs(otlp.APIKeyMetadataKey, key),
		})
		assert.Equal(t, codes.Unauthenticated, status.Code(err), service)
	}
}
