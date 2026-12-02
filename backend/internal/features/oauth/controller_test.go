package oauth

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"obzly/internal/storage"
	"obzly/internal/util/rate_limit"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubLimiter struct{ err error }

// Registration is open to anyone, so without Valkey it must refuse rather
// than run unlimited.
func Test_Register_WhenRateLimiterFails_ReturnsServiceUnavailable(t *testing.T) {
	router := createOAuthTestRouter(stubLimiter{errors.New("valkey down")})

	resp := test_utils.MakePostRequest(t, router, "/oauth/register", "", RegisterRequest{
		RedirectURIs: []string{"https://app.example.com/cb"}, ClientName: "Contoso Agent",
	}, http.StatusServiceUnavailable)

	assert.Contains(t, string(resp.Body), "temporarily_unavailable")
}

func Test_Register_WithOversizedFields_ReturnsBadRequest(t *testing.T) {
	router := createOAuthTestRouter(stubLimiter{})
	long := "https://app.example.com/" + strings.Repeat("a", maxClientURIChars)

	test_utils.MakePostRequest(t, router, "/oauth/register", "", RegisterRequest{
		RedirectURIs: []string{long},
	}, http.StatusBadRequest)
	test_utils.MakePostRequest(t, router, "/oauth/register", "", RegisterRequest{
		RedirectURIs: []string{"https://app.example.com/cb"}, ClientURI: long,
	}, http.StatusBadRequest)
	test_utils.MakePostRequest(t, router, "/oauth/register", "", RegisterRequest{
		RedirectURIs: []string{"https://app.example.com/cb"}, ClientURI: "javascript:alert(1)",
	}, http.StatusBadRequest)
	test_utils.MakePostRequest(t, router, "/oauth/register", "", RegisterRequest{
		RedirectURIs: []string{"https://app.example.com/cb"}, ClientName: strings.Repeat("x", 64<<10),
	}, http.StatusBadRequest)
}

func Test_Register_WhenTooManyClientsWait_ReturnsServiceUnavailable(t *testing.T) {
	router := createOAuthTestRouter(stubLimiter{})
	pending, err := oauthService.repository.CountUnusedClientsSince(time.Now().UTC().Add(-unusedClientLifetime))
	require.NoError(t, err)
	original := maxUnusedClients
	maxUnusedClients = pending + 1
	t.Cleanup(func() { maxUnusedClients = original })
	request := RegisterRequest{RedirectURIs: []string{"https://app.example.com/cb"}, ClientName: "Fabrikam Agent"}

	var registered RegisterResponse
	test_utils.MakePostRequestAndUnmarshal(t, router, "/oauth/register", "", request, http.StatusCreated, &registered)
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM oauth_clients WHERE client_id = ?", registered.ClientID) })
	test_utils.MakePostRequest(t, router, "/oauth/register", "", request, http.StatusServiceUnavailable)
}

// A client nobody ever got a token for is deleted after a day; used and
// recent ones stay.
func Test_DeleteUnusedClients_DeletesOnlyDayOldNeverUsedClients(t *testing.T) {
	now := time.Now().UTC()
	used := now.Add(-47 * time.Hour)
	clients := map[string]*RegisteredClient{
		"stale":  {CreatedAt: now.Add(-25 * time.Hour)},
		"recent": {CreatedAt: now.Add(-time.Hour)},
		"used":   {CreatedAt: now.Add(-48 * time.Hour), UsedAt: &used},
	}
	for name, client := range clients {
		client.ClientID = registeredClientPrefix + name + "-" + uuid.NewString()[:8]
		client.ClientName, client.RedirectURIs = name, `["https://app.example.com/cb"]`
		require.NoError(t, oauthService.repository.CreateClient(client))
		id := client.ClientID
		t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM oauth_clients WHERE client_id = ?", id) })
	}

	require.NoError(t, oauthService.deleteUnusedClients(t.Context()))

	for name, client := range clients {
		stored, err := oauthService.repository.GetClient(client.ClientID)
		require.NoError(t, err)
		assert.Equal(t, name != "stale", stored != nil, name)
	}
}

func (l stubLimiter) CheckRateLimit(uuid.UUID, int, int) (*rate_limit.RateLimitResult, error) {
	if l.err != nil {
		return nil, l.err
	}
	return &rate_limit.RateLimitResult{Allowed: true}, nil
}

func createOAuthTestRouter(limiter rateLimiter) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	(&OAuthController{oauthService, limiter}).RegisterPublicRoutes(router)
	return router
}
