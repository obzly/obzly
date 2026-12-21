package sharedconfig

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
)

// Saving another host with the password left empty is refused over HTTP, so the
// stored password never reaches the new server (Test sends with what is saved).
func Test_PutSMTP_WhenTheHostChangesWithoutThePassword_ReturnsBadRequestAndKeepsTheRelay(t *testing.T) {
	require.NoError(t, DeleteSMTP(ownSource()))
	t.Cleanup(func() { _ = DeleteSMTP(ownSource()) })
	router := smtpTestRouter(t)

	status, _ := putSMTP(t, router, SMTP{
		Host: "smtp.example.com", Port: 587, TLS: "starttls", From: "alerts@example.com", Username: "u", Password: "p",
	})
	require.Equal(t, http.StatusOK, status)

	status, body := putSMTP(t, router, SMTP{
		Host: "mail.fabrikam.example", Port: 587, TLS: "starttls", From: "alerts@example.com", Username: "u",
	})

	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "enter the password again")
	stored, err := StoredSMTP(ownSource())
	require.NoError(t, err)
	assert.Equal(t, "smtp.example.com", stored.Host)
	assert.NotEmpty(t, stored.PasswordEncrypted)
}

func smtpTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	admin := &users_models.User{ID: uuid.New(), Role: users_enums.UserRoleAdmin}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1", func(c *gin.Context) { c.Set("user", admin); c.Next() })
	GetController().RegisterRoutes(protected)
	return router
}

func putSMTP(t *testing.T, router *gin.Engine, settings SMTP) (int, string) {
	t.Helper()
	body, err := json.Marshal(settings)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPut, "/api/v1/settings/smtp", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}
