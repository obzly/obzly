package users_controllers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	users_services "obzly/internal/features/users/services"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// GitHub and Google callbacks are limited per address like the other
// sign-in routes, each provider on its own.
func Test_OAuthCallbackRate_LimitsEachProviderPerAddress(t *testing.T) {
	service := users_services.GetUserService()
	id := uuid.New()
	address := fmt.Sprintf("2001:db8:%x:%x::1", id[0:2], id[2:4])

	allowed := 0
	var err error
	for range 500 {
		if err = service.CheckOAuthCallbackRate("github", address); err != nil {
			break
		}
		allowed++
	}

	require.ErrorIs(t, err, users_services.ErrLoginRateLimited)
	assert.GreaterOrEqual(t, allowed, 20, "normal sign-ins pass")
	require.NoError(t, service.CheckOAuthCallbackRate("google", address))
	require.NoError(t, service.CheckOAuthCallbackRate("github", "2001:db8:ffff::1"))
}

// An account id that is empty can't identify anyone: it must not sign in
// (or link) whatever account was stored with an empty id.
func Test_GoogleOAuth_WithEmptyAccountID_Refused(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "mock", "token_type": "Bearer"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "", "email": "no-id-" + uuid.NewString()[:8] + "@example.com", "verified_email": true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockServer.Close()

	response, err := users_services.GetUserService().HandleGoogleOAuthWithMockEndpoint(
		"test-code", "http://localhost:3000/auth/callback",
		oauth2.Endpoint{AuthURL: mockServer.URL + "/auth", TokenURL: mockServer.URL + "/token"},
		mockServer.URL+"/userinfo",
	)

	require.Error(t, err)
	assert.Nil(t, response)
	assert.Contains(t, err.Error(), "no account id")
}
