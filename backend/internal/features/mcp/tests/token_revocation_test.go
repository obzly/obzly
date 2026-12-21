package mcp_server_tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	audit_logs "obzly/internal/features/audit_logs"
	users_enums "obzly/internal/features/users/enums"
	users_repositories "obzly/internal/features/users/repositories"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_AccessAndOAuthTokens_AfterPasswordChange_AreRejected(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()

	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	pat := createToken(t, router, user)
	require.Equal(t, http.StatusOK, postMCP(t, server.URL, pat))

	clientID := registerClient(t, server.URL)
	verifier := strings.Repeat("p", 60)
	code, _ := authorize(t, router, server.URL, user, clientID, verifier)
	oauthTokens := exchange(t, server.URL, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier},
	}, http.StatusOK)
	require.Equal(t, http.StatusOK, postMCP(t, server.URL, oauthTokens["access_token"].(string)))

	users_services.GetUserService().SetAuditLogWriter(audit_logs.GetAuditLogService())
	require.NoError(t, users_services.GetUserService().ChangeUserPasswordByEmail(user.Email, "a-new-password-123"))

	assert.Equal(t, http.StatusUnauthorized, postMCP(t, server.URL, pat))
	assert.Equal(t, http.StatusUnauthorized, postMCP(t, server.URL, oauthTokens["access_token"].(string)))
	exchange(t, server.URL, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID},
		"refresh_token": {oauthTokens["refresh_token"].(string)},
	}, http.StatusBadRequest)
}

// An account that signs in only through SSO keeps its access tokens only
// while it signs in there now and then, so removal at the identity provider
// ends them; a fresh SSO sign-in brings personal tokens back.
func Test_AccessAndOAuthTokens_OfSSOOnlyAccount_StopAfterNoSSOSignIn(t *testing.T) {
	access_tokens.SetSSOSignInMaxAge(30 * 24 * time.Hour)
	t.Cleanup(func() { access_tokens.SetSSOSignInMaxAge(30 * 24 * time.Hour) })
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()

	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	setSSOAccount(t, user.UserID, true, time.Now().UTC().Add(-29*24*time.Hour))
	pat := createToken(t, router, user)
	require.Equal(t, http.StatusOK, postMCP(t, server.URL, pat))
	clientID := registerClient(t, server.URL)
	verifier := strings.Repeat("s", 60)
	code, _ := authorize(t, router, server.URL, user, clientID, verifier)
	oauthTokens := exchange(t, server.URL, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {redirectURI}, "code_verifier": {verifier},
	}, http.StatusOK)
	require.Equal(t, http.StatusOK, postMCP(t, server.URL, oauthTokens["access_token"].(string)))

	setSSOAccount(t, user.UserID, true, time.Now().UTC().Add(-31*24*time.Hour))
	assert.Equal(t, http.StatusUnauthorized, postMCP(t, server.URL, pat))
	assert.Equal(t, http.StatusUnauthorized, postMCP(t, server.URL, oauthTokens["access_token"].(string)))
	exchange(t, server.URL, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {clientID},
		"refresh_token": {oauthTokens["refresh_token"].(string)},
	}, http.StatusBadRequest)

	setSSOAccount(t, user.UserID, true, time.Now().UTC())
	assert.Equal(t, http.StatusOK, postMCP(t, server.URL, pat))

	setSSOAccount(t, user.UserID, true, time.Now().UTC().Add(-365*24*time.Hour))
	access_tokens.SetSSOSignInMaxAge(0)
	assert.Equal(t, http.StatusOK, postMCP(t, server.URL, pat), "0 turns the rule off")
}

// An account with a password can sign in without the identity provider, so
// an old SSO sign-in doesn't end its tokens.
func Test_AccessToken_OfAccountWithPassword_IgnoresOldSSOSignIn(t *testing.T) {
	access_tokens.SetSSOSignInMaxAge(30 * 24 * time.Hour)
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()

	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	pat := createToken(t, router, user)
	setSSOAccount(t, user.UserID, false, time.Now().UTC().Add(-200*24*time.Hour))
	assert.Equal(t, http.StatusOK, postMCP(t, server.URL, pat))
}

func Test_AccessToken_AfterMFAReset_IsRejected(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()

	user := users_testing.CreateTestUser(users_enums.UserRoleMember)
	code := users_testing.EnableRealMFAForTestUser(user.UserID, user.Email)
	member, err := (&users_repositories.UserRepository{}).GetUserByID(user.UserID)
	require.NoError(t, err)
	created, err := access_tokens.GetAccessTokenService().Create(member,
		&access_tokens.CreateAccessTokenRequestDTO{Name: "mfa", ExpiresInDays: 30, MFACode: &code}, false)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, postMCP(t, server.URL, created.Token))

	_, err = users_services.GetUserService().ResetMFAByEmail(user.Email)
	require.NoError(t, err)

	assert.Equal(t, http.StatusUnauthorized, postMCP(t, server.URL, created.Token))
}

// A token created before MFA was required for everyone, by a Member who never
// set it up, doesn't let MCP calls skip the requirement; it works again once
// the Member has set MFA up.
func Test_MCP_TokenFromAMemberWithoutMFA_WorksOnceTheyHaveSetItUp(t *testing.T) {
	router := createRouter()
	server := httptest.NewServer(router)
	defer server.Close()

	signIn := users_testing.CreateTestUserWithoutMFA(users_enums.UserRoleMember)
	member, err := (&users_repositories.UserRepository{}).GetUserByID(signIn.UserID)
	require.NoError(t, err)
	created, err := access_tokens.GetAccessTokenService().Create(member,
		&access_tokens.CreateAccessTokenRequestDTO{Name: "legacy", ExpiresInDays: 30}, false)
	require.NoError(t, err)
	session := connect(t, server.URL, created.Token)

	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_projects", Arguments: map[string]any{},
	})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Contains(t, text(result), "MFA")

	users_testing.EnableRealMFAForTestUser(signIn.UserID, signIn.Email)
	callText(t, session, "list_projects", map[string]any{})
}

// setSSOAccount makes the user's last SSO sign-in lastSSO and, with ssoOnly,
// drops their password.
func setSSOAccount(t *testing.T, userID uuid.UUID, ssoOnly bool, lastSSO time.Time) {
	t.Helper()
	query := "UPDATE users SET last_sso_login_at = ? WHERE id = ?"
	if ssoOnly {
		query = "UPDATE users SET last_sso_login_at = ?, hashed_password = NULL WHERE id = ?"
	}
	require.NoError(t, storage.GetDb().Exec(query, lastSSO, userID).Error)
	// Raw SQL skips the repository, which keeps the per-request account cache current.
	users_repositories.ForgetCachedUser(userID)
}
