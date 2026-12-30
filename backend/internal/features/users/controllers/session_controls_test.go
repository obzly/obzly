package users_controllers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	users_dto "obzly/internal/features/users/dto"
	users_enums "obzly/internal/features/users/enums"
	mfa_controllers "obzly/internal/features/users/mfa/controllers"
	mfa_dto "obzly/internal/features/users/mfa/dto"
	users_middleware "obzly/internal/features/users/middleware"
	users_repositories "obzly/internal/features/users/repositories"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	test_utils "obzly/internal/util/testing"
)

// "Sign out everywhere" ends every session of the caller, on every replica:
// the cut-off is in Postgres, not only Valkey. Other users keep theirs.
func Test_SignOutEverywhere_EndsEverySessionOfTheUserOnly(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	other := users_testing.CreateTestUser(users_enums.UserRoleMember)
	secondDevice := newSessionToken(t, user.UserID)
	// The cut-off counts whole seconds, like a token's iat.
	time.Sleep(1100 * time.Millisecond)

	test_utils.MakePostRequest(t, router, "/api/v1/users/logout-all", "Bearer "+user.Token, nil, http.StatusOK)

	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+user.Token, http.StatusUnauthorized)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+secondDevice, http.StatusUnauthorized)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+other.Token, http.StatusOK)

	// Signing in again afterwards works.
	fresh := newSessionToken(t, user.UserID)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+fresh, http.StatusOK)
}

// The per-request account cache must not let a "sign out everywhere" made on
// this replica wait out its lifetime.
func Test_SignOutEverywhere_WhenTheAccountIsCached_TakesEffectAtOnce(t *testing.T) {
	restore := users_repositories.SetAuthUserCacheTTLForTests(time.Minute)
	t.Cleanup(restore)
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	secondDevice := newSessionToken(t, user.UserID)
	time.Sleep(1100 * time.Millisecond)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+secondDevice, http.StatusOK)

	test_utils.MakePostRequest(t, router, "/api/v1/users/logout-all", "Bearer "+user.Token, nil, http.StatusOK)

	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+secondDevice, http.StatusUnauthorized)
}

// A browser on a version before browser sessions kept a 30-day token in
// localStorage; its first refresh exchanges it once for a cookie session.
func Test_RefreshSession_WithALegacyToken_ExchangesItOnce(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)

	response, cookie := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	require.NotEmpty(t, response.Token)
	assert.Equal(t, user.UserID, response.UserID)
	require.NotNil(t, cookie)
	assert.True(t, cookie.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)
	assert.Equal(t, users_middleware.RefreshCookiePath, cookie.Path)
	assertShortLived(t, response.Token)

	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+response.Token, http.StatusOK)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+user.Token, http.StatusUnauthorized)
	refreshSession(t, router, "", "Bearer "+user.Token, http.StatusUnauthorized)
}

// Each refresh replaces the cookie; the access token keeps the sign-in time, so
// "recent sign-in" checks aren't renewed by refreshing.
func Test_RefreshSession_RotatesTheCookieAndKeepsTheSignInTime(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	signedInAt := users_services.SessionSignedInAt(claimsOf(t, user.Token))
	_, first := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	response, second := refreshSession(t, router, first.Value, "", http.StatusOK)

	require.NotNil(t, second)
	assert.NotEqual(t, first.Value, second.Value)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+response.Token, http.StatusOK)
	assert.Equal(t, signedInAt, users_services.SessionSignedInAt(claimsOf(t, response.Token)))
}

// A replaced refresh token presented again (after the two-tab grace) means
// someone copied it: the whole session ends, the newest cookie too.
func Test_RefreshSession_WhenAReplacedTokenIsReused_EndsTheSession(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	_, first := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)
	_, second := refreshSession(t, router, first.Value, "", http.StatusOK)
	ageRefreshTokens(t, user.UserID, time.Minute)

	_, cleared := refreshSession(t, router, first.Value, "", http.StatusUnauthorized)

	require.NotNil(t, cleared)
	assert.Equal(t, "", cleared.Value, "the dead cookie is cleared")
	refreshSession(t, router, second.Value, "", http.StatusUnauthorized)
}

// Two tabs refreshing with the same cookie at once both succeed.
func Test_RefreshSession_WhenTwoTabsRefreshTogether_BothSucceed(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	_, first := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	refreshSession(t, router, first.Value, "", http.StatusOK)
	_, other := refreshSession(t, router, first.Value, "", http.StatusOK)

	refreshSession(t, router, other.Value, "", http.StatusOK)
}

// At the very same moment, each reads the cookie's token as unused.
func Test_RefreshSession_WhenManyTabsRefreshAtTheSameMoment_AllSucceed(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	_, cookie := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	for range 5 {
		codes := make([]int, 8)
		start := make(chan struct{})
		var tabs sync.WaitGroup
		for i := range codes {
			tabs.Go(func() {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/users/session/refresh", nil)
				req.Header.Set(users_middleware.SessionModeHeader, "cookie")
				req.Header.Set("Cookie", users_middleware.RefreshCookieName+"="+cookie.Value)
				recorder := httptest.NewRecorder()
				<-start
				router.ServeHTTP(recorder, req)
				codes[i] = recorder.Code
			})
		}
		close(start)
		tabs.Wait()
		for _, code := range codes {
			require.Equal(t, http.StatusOK, code)
		}
		_, cookie = refreshSession(t, router, cookie.Value, "", http.StatusOK)
	}
}

// Signing out, and signing out everywhere, end the cookie session too.
func Test_RefreshSession_AfterSignOutOrSignOutEverywhere_IsRefused(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	session, cookie := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: "POST", URL: "/api/v1/users/session/end", AuthToken: "Bearer " + session.Token,
		Headers: map[string]string{
			users_middleware.SessionModeHeader: "cookie",
			"Cookie":                           users_middleware.RefreshCookieName + "=" + cookie.Value,
		},
		ExpectedStatus: http.StatusOK,
	})
	refreshSession(t, router, cookie.Value, "", http.StatusUnauthorized)
	test_utils.MakeGetRequest(t, router, "/api/v1/users/me", "Bearer "+session.Token, http.StatusUnauthorized)

	second := newSessionToken(t, user.UserID)
	session, cookie = refreshSession(t, router, "", "Bearer "+second, http.StatusOK)
	test_utils.MakePostRequest(t, router, "/api/v1/users/logout-all", "Bearer "+session.Token, nil, http.StatusOK)
	refreshSession(t, router, cookie.Value, "", http.StatusUnauthorized)
}

// A password change ends the browser sessions as well as session tokens.
func Test_RefreshSession_AfterThePasswordChanged_IsRefused(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	_, cookie := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	require.NoError(t, (&users_repositories.UserRepository{}).UpdateUserPassword(user.UserID, "$2a$10$other"))

	refreshSession(t, router, cookie.Value, "", http.StatusUnauthorized)
}

// The refresh endpoint is for the web UI only: without its header (which a
// cross-site form can't send) it refuses, so it can't be driven by CSRF.
func Test_RefreshSession_WithoutTheSessionHeader_IsForbidden(t *testing.T) {
	router := createUserTestRouter()
	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	_, cookie := refreshSession(t, router, "", "Bearer "+user.Token, http.StatusOK)

	test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: "POST", URL: "/api/v1/users/session/refresh",
		Headers:        map[string]string{"Cookie": users_middleware.RefreshCookieName + "=" + cookie.Value},
		ExpectedStatus: http.StatusForbidden,
	})
}

// The web UI's MFA sign-in gets a short access token in the body and the
// refresh token only in the HttpOnly cookie.
func Test_MFALoginVerify_WithTheSessionHeader_StartsABrowserSession(t *testing.T) {
	router := createUserTestRouter()
	mfa_controllers.GetMFAController().RegisterPublicRoutes(router.Group("/api/v1"))
	email := "browser-session-" + uuid.New().String() + "@example.com"
	password := "testpassword123"
	test_utils.MakePostRequest(t, router, "/api/v1/users/signup", "",
		users_dto.SignUpRequestDTO{Email: email, Password: password, Name: "Test User"}, http.StatusOK)
	_, secret := signInAndSetUpMFA(t, router, email, password)
	var signIn users_dto.SignInResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/users/signin", "",
		users_dto.SignInRequestDTO{Email: email, Password: password}, http.StatusOK, &signIn)
	// The setup consumed this 30-second step's code.
	code, err := totp.GenerateCode(secret, time.Now().Add(30*time.Second))
	require.NoError(t, err)

	resp := test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: "POST", URL: "/api/v1/users/mfa/login-verify",
		Body:           mfa_dto.LoginVerifyRequestDTO{MFAToken: signIn.MFAToken, Code: code},
		Headers:        map[string]string{users_middleware.SessionModeHeader: "cookie"},
		ExpectedStatus: http.StatusOK,
	})

	var session users_dto.SignInResponseDTO
	require.NoError(t, json.Unmarshal(resp.Body, &session))
	assertShortLived(t, session.Token)
	cookie := refreshCookieFrom(resp.Headers)
	require.NotNil(t, cookie)
	assert.NotContains(t, string(resp.Body), cookie.Value, "the refresh token never reaches scripts")
	refreshSession(t, router, cookie.Value, "", http.StatusOK)
}

func refreshSession(
	t *testing.T,
	router *gin.Engine,
	cookie, authorization string,
	expectedStatus int,
) (*users_dto.SignInResponseDTO, *http.Cookie) {
	t.Helper()
	headers := map[string]string{users_middleware.SessionModeHeader: "cookie"}
	if cookie != "" {
		headers["Cookie"] = users_middleware.RefreshCookieName + "=" + cookie
	}
	resp := test_utils.MakeRequest(t, router, test_utils.RequestOptions{
		Method: "POST", URL: "/api/v1/users/session/refresh", AuthToken: authorization,
		Headers: headers, ExpectedStatus: expectedStatus,
	})
	var response users_dto.SignInResponseDTO
	if resp.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(resp.Body, &response))
	}
	return &response, refreshCookieFrom(resp.Headers)
}

func refreshCookieFrom(headers http.Header) *http.Cookie {
	for _, cookie := range (&http.Response{Header: headers}).Cookies() {
		if cookie.Name == users_middleware.RefreshCookieName {
			return cookie
		}
	}
	return nil
}

// newSessionToken is another sign-in of the same account, as on a second device.
func newSessionToken(t *testing.T, userID uuid.UUID) string {
	t.Helper()
	user, err := users_services.GetUserService().GetUserByID(userID)
	require.NoError(t, err)
	response, err := users_services.GetUserService().GenerateAccessToken(user)
	require.NoError(t, err)
	return response.Token
}

// ageRefreshTokens moves the user's refresh tokens' use back past the two-tab grace.
func ageRefreshTokens(t *testing.T, userID uuid.UUID, by time.Duration) {
	t.Helper()
	require.NoError(t, storage.GetDb().Exec(
		"UPDATE session_refresh_tokens SET used_at = used_at - make_interval(secs => ?) "+
			"WHERE user_id = ? AND used_at IS NOT NULL", by.Seconds(), userID,
	).Error)
}

func claimsOf(t *testing.T, token string) jwt.MapClaims {
	t.Helper()
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(strings.TrimPrefix(token, "Bearer "), claims)
	require.NoError(t, err)
	return claims
}

func assertShortLived(t *testing.T, token string) {
	t.Helper()
	claims := claimsOf(t, token)
	exp, _ := claims["exp"].(float64)
	assert.LessOrEqual(t, time.Until(time.Unix(int64(exp), 0)), users_services.BrowserAccessTokenTTL)
}

// An admin ends a member's MFA lockout once the owner confirms it was them;
// another admin's lockout needs the root admin.
func Test_ClearSignInLockouts_EndsAnMFALockout_AndOnlyRootClearsAnAdmins(t *testing.T) {
	router := createE2ETestRouter()
	user := createUserWithPassword(t, users_enums.UserRoleMember, "memberpass123")
	code := users_testing.EnableRealMFAForTestUser(user.ID, user.Email)
	var signIn users_dto.SignInResponseDTO
	test_utils.MakePostRequestAndUnmarshal(t, router, "/api/v1/users/signin", "",
		users_dto.SignInRequestDTO{Email: user.Email, Password: "memberpass123"}, http.StatusOK, &signIn)
	for range 5 {
		test_utils.MakePostRequest(t, router, "/api/v1/users/mfa/login-verify", "",
			mfa_dto.LoginVerifyRequestDTO{MFAToken: signIn.MFAToken, Code: wrongCode(code)}, 0)
	}
	test_utils.MakePostRequest(t, router, "/api/v1/users/mfa/login-verify", "",
		mfa_dto.LoginVerifyRequestDTO{MFAToken: signIn.MFAToken, Code: code}, http.StatusTooManyRequests)

	member := users_testing.CreateTestUser(users_enums.UserRoleMember)
	test_utils.MakePostRequest(t, router, "/api/v1/users/"+user.ID.String()+"/clear-lockouts",
		"Bearer "+member.Token, nil, http.StatusForbidden)
	admin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	test_utils.MakePostRequest(t, router, "/api/v1/users/"+user.ID.String()+"/clear-lockouts",
		"Bearer "+admin.Token, nil, http.StatusOK)

	test_utils.MakePostRequest(t, router, "/api/v1/users/mfa/login-verify", "",
		mfa_dto.LoginVerifyRequestDTO{MFAToken: signIn.MFAToken, Code: code}, http.StatusOK)

	otherAdmin := users_testing.CreateTestUser(users_enums.UserRoleAdmin)
	test_utils.MakePostRequest(t, router, "/api/v1/users/"+otherAdmin.UserID.String()+"/clear-lockouts",
		"Bearer "+admin.Token, nil, http.StatusForbidden)
}

func wrongCode(code string) string {
	if code == "000000" {
		return "111111"
	}
	return "000000"
}
