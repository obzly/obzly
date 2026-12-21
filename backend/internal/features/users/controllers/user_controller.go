package users_controllers

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"obzly/internal/config"
	"obzly/internal/features/sharedconfig"
	user_dto "obzly/internal/features/users/dto"
	mfa_services "obzly/internal/features/users/mfa/services"
	user_middleware "obzly/internal/features/users/middleware"
	users_models "obzly/internal/features/users/models"
	users_services "obzly/internal/features/users/services"
	sso_dto "obzly/internal/features/users/sso/dto"
	sso_services "obzly/internal/features/users/sso/services"
	"obzly/internal/util/logger"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type UserController struct {
	userService     *users_services.UserService
	settingsService *users_services.SettingsService
}

func (c *UserController) RegisterRoutes(router *gin.RouterGroup) {
	router.POST("/users/signup", c.SignUp)
	// Browser sessions: authorized by the refresh cookie, not a bearer token.
	router.POST("/users/session/refresh", c.RefreshSession)
	router.POST("/users/session/end", c.EndSession)
	router.POST("/users/signin", c.SignIn)

	// Admin password setup (no auth required)
	router.GET("/users/admin/has-password", c.IsAdminHasPassword)
	router.POST("/users/admin/set-password", c.SetAdminPassword)

	// OAuth callbacks
	router.GET("/auth/oauth/state", c.GenerateOAuthState)
	router.POST("/auth/github/callback", c.HandleGitHubOAuth)
	router.POST("/auth/google/callback", c.HandleGoogleOAuth)

	// Portal-configured SSO, alongside the fixed GitHub/Google flow.
	router.GET("/auth/sso/connectors", c.ListSSOConnectors)
	router.POST("/auth/sso/callback", c.HandleSSOCallback)

	// Multi-site token exchange, called server-to-server by a control plane. Public:
	// the assertion itself is what's verified.
	router.POST("/auth/site/exchange", c.ExchangeCentralAssertion)
}

// RegisterSessionRoutes holds what a signed-in user may do before they satisfy MFA:
// sign out. Behind the MFA gate, such a session could never be revoked.
func (c *UserController) RegisterSessionRoutes(router *gin.RouterGroup) {
	router.POST("/users/logout", c.SignOut)
	router.POST("/users/logout-all", c.SignOutEverywhere)
}

func (c *UserController) RegisterProtectedRoutes(router *gin.RouterGroup) {
	router.GET("/users/me", c.GetCurrentUser)
	router.PUT("/users/me", c.UpdateUserInfo)
	router.PUT("/users/me/preferences", c.UpdateUIPreferences)
	router.PUT("/users/change-password", c.ChangePassword)
	router.POST("/users/invite", c.InviteUser)
}

// SignUp
// @Summary Register a new user
// @Description Register a new user with email and password
// @Tags users
// @Accept json
// @Produce json
// @Param request body users_dto.SignUpRequestDTO true "User signup data"
// @Success 200
// @Failure 400
// @Failure 429 {object} map[string]string "Rate limit exceeded"
// @Router /users/signup [post]
func (c *UserController) SignUp(ctx *gin.Context) {
	var request user_dto.SignUpRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	err := c.userService.SignUp(&request, ctx.ClientIP())
	if err != nil {
		if errors.Is(err, users_services.ErrSignUpRateLimited) {
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"message": "User created successfully"})
}

// SignIn
// @Summary Authenticate a user
// @Description Authenticate a user with email and password
// @Tags users
// @Accept json
// @Produce json
// @Param request body users_dto.SignInRequestDTO true "User signin data"
// @Success 200 {object} users_dto.SignInResponseDTO
// @Failure 400
// @Failure 429 {object} map[string]string "Rate limit exceeded"
// @Router /users/signin [post]
func (c *UserController) SignIn(ctx *gin.Context) {
	var request user_dto.SignInRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	response, err := c.userService.SignIn(&request, ctx.ClientIP())
	if err != nil {
		if errors.Is(err, users_services.ErrLoginRateLimited) {
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if response.Token, err = user_middleware.DeliverSession(ctx, c.userService, response.Token); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start the session"})
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// SignOut
// @Summary Log out
// @Description Revokes the presented access token so it can no longer be used - see users_services.UserService.SignOut
// @Tags users
// @Produce json
// @Security BearerAuth
// @Success 200
// @Router /users/logout [post]
func (c *UserController) SignOut(ctx *gin.Context) {
	token := ctx.GetHeader("Authorization")
	if len(token) > 7 && token[:7] == "Bearer " {
		token = token[7:]
	}

	if err := c.userService.SignOut(token); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to log out"})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"message": "Logged out successfully"})
}

// SignOutEverywhere
// @Summary Sign out of every session
// @Description Ends every session of the caller, this one included: other browsers and devices are signed out within seconds. Personal access tokens and OAuth apps are not sessions and keep working; revoke them on their own pages.
// @Tags users
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /users/logout-all [post]
func (c *UserController) SignOutEverywhere(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	if err := c.userService.SignOutEverywhere(user, bearerToken(ctx)); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to sign out everywhere"})
		return
	}
	user_middleware.ClearRefreshCookie(ctx)

	ctx.JSON(http.StatusOK, gin.H{"message": "Signed out of every session"})
}

// RefreshSession
// @Summary Renew a browser session
// @Description For the web UI: rotates the refresh cookie and returns a new short-lived access token. Requires the X-Obzly-Session: cookie header. Without a cookie, a bearer token from before browser sessions is exchanged once for one (and stops working).
// @Tags users
// @Produce json
// @Param X-Obzly-Session header string true "cookie"
// @Success 200 {object} users_dto.SignInResponseDTO
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 503 {object} map[string]string
// @Router /users/session/refresh [post]
func (c *UserController) RefreshSession(ctx *gin.Context) {
	if !user_middleware.WantsBrowserSession(ctx) || !user_middleware.SameOriginRequest(ctx) {
		ctx.JSON(http.StatusForbidden, gin.H{"error": "Session refresh is only for the web UI"})
		return
	}

	var session *users_services.BrowserSession
	var err error
	if cookie := user_middleware.RefreshCookie(ctx); cookie != "" {
		session, err = c.userService.RefreshBrowserSession(cookie)
	} else if token := bearerToken(ctx); token != "" {
		session, err = c.userService.StartBrowserSession(token, true)
	} else {
		err = users_services.ErrRefreshInvalid
	}
	if errors.Is(err, users_services.ErrAuthUnavailable) {
		ctx.Header("Retry-After", "5")
		ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": "Sign-in check is temporarily unavailable"})
		return
	}
	if err != nil {
		user_middleware.ClearRefreshCookie(ctx)
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": users_services.ErrRefreshInvalid.Error()})
		return
	}

	user_middleware.SetRefreshCookie(ctx, session)
	ctx.JSON(http.StatusOK, user_dto.SignInResponseDTO{
		UserID: session.UserID, Email: session.Email, Token: session.AccessToken,
	})
}

// EndSession
// @Summary End a browser session
// @Description For the web UI's sign-out: revokes the refresh cookie's session and the presented access token, and clears the cookie.
// @Tags users
// @Produce json
// @Success 200 {object} map[string]string
// @Router /users/session/end [post]
func (c *UserController) EndSession(ctx *gin.Context) {
	if !user_middleware.WantsBrowserSession(ctx) || !user_middleware.SameOriginRequest(ctx) {
		ctx.JSON(http.StatusForbidden, gin.H{"error": "Session sign-out is only for the web UI"})
		return
	}
	if err := c.userService.EndBrowserSession(user_middleware.RefreshCookie(ctx)); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to log out"})
		return
	}
	if token := bearerToken(ctx); token != "" {
		if err := c.userService.SignOut(token); err != nil {
			ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to log out"})
			return
		}
	}
	user_middleware.ClearRefreshCookie(ctx)

	ctx.JSON(http.StatusOK, gin.H{"message": "Logged out successfully"})
}

// Admin password endpoints
func (c *UserController) IsAdminHasPassword(ctx *gin.Context) {
	hasPassword, err := c.userService.IsRootAdminHasPassword()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check admin password status"})
		return
	}

	settings, err := c.settingsService.GetSettings()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check registration status"})
		return
	}

	response := user_dto.IsAdminHasPasswordResponseDTO{
		HasPassword:           hasPassword,
		IsRegistrationEnabled: settings.IsAllowExternalRegistrations,
	}
	if !hasPassword {
		response.RootAdminLogin = config.GetEnv().EffectiveRootAdminEmail()
	}
	ctx.JSON(http.StatusOK, response)
}

func (c *UserController) SetAdminPassword(ctx *gin.Context) {
	var request user_dto.SetAdminPasswordRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	if err := c.userService.SetRootAdminPassword(request.Password, request.BootstrapToken); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, gin.H{"message": "Admin password set successfully"})
}

// ChangePassword
// @Summary Change user password
// @Description Change the password for the currently authenticated user
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body users_dto.ChangePasswordRequestDTO true "New password data"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Router /users/change-password [put]
func (c *UserController) ChangePassword(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var request user_dto.ChangePasswordRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	if request.NewPassword == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "New password is required"})
		return
	}

	if len(request.NewPassword) < 8 {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "New password must be at least 8 characters long"})
		return
	}

	err := c.userService.ChangeUserPassword(user.ID, request.CurrentPassword, request.NewPassword, request.MFACode)
	if err != nil {
		switch {
		case errors.Is(err, users_services.ErrCurrentPasswordIncorrect):
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		case errors.Is(err, users_services.ErrMFACodeRequired), errors.Is(err, users_services.ErrMFACodeInvalid):
			ctx.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		case errors.Is(err, mfa_services.ErrTooManyAttempts),
			errors.Is(err, users_services.ErrPasswordCheckRateLimited):
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		default:
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}

	// The change ended every session; the caller, who just proved the password, keeps theirs.
	c.respondWithNewSession(ctx, user.ID, "Password changed successfully")
}

// InviteUser
// @Summary Invite a new user
// @Description Invite a new user to the system with optional project assignment
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body users_dto.InviteUserRequestDTO true "User invitation data"
// @Success 200 {object} users_dto.InviteUserResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Router /users/invite [post]
func (c *UserController) InviteUser(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var request user_dto.InviteUserRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	response, err := c.userService.InviteUser(&request, user)
	if err != nil {
		if err.Error() == "insufficient permissions to invite users" {
			ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	response.EmailSent = sendInviteEmail(ctx, user.Name, response)

	ctx.JSON(http.StatusOK, response)
}

// sendInviteEmail mails the invite link when email and PUBLIC_URL are set up; the
// inviter still sees the link either way.
func sendInviteEmail(ctx *gin.Context, inviter string, invite *user_dto.InviteUserResponseDTO) bool {
	link, ok := inviteLink(config.GetEnv().PublicURL, invite.InviteToken, invite.Email)
	if !ok {
		return false
	}
	if relay, err := sharedconfig.CurrentSMTP(); err != nil || relay == nil {
		return false
	}
	body := fmt.Sprintf("%s invited you to Obzly.\n\nSet up your account: %s\n\nThe link works once.", inviter, link)
	if err := sharedconfig.SendMail(
		ctx.Request.Context(),
		[]string{invite.Email},
		"You're invited to Obzly",
		body,
	); err != nil {
		logger.GetLogger().Warn("Failed to email an invite; the inviter can share the link", "error", err)
		return false
	}
	return true
}

// GetCurrentUser
// @Summary Get current user profile
// @Description Get the profile information of the currently authenticated user
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 200 {object} users_dto.UserProfileResponseDTO
// @Failure 401 {object} map[string]string
// @Router /users/me [get]
func (c *UserController) GetCurrentUser(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	profile := c.userService.GetCurrentUserProfile(user)
	ctx.JSON(http.StatusOK, profile)
}

// UpdateUserInfo
// @Summary Update current user information
// @Description Update name and/or email for the currently authenticated user
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body users_dto.UpdateUserInfoRequestDTO true "User info update data"
// @Success 200 {object} map[string]string
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 422 {object} map[string]string "MFA code required or invalid"
// @Failure 429 {object} map[string]string
// @Router /users/me [put]
func (c *UserController) UpdateUserInfo(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var request user_dto.UpdateUserInfoRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	if request.Name == nil && request.Email == nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "No fields to update"})
		return
	}

	emailChanged, err := c.userService.UpdateUserInfo(user.ID, &request)
	if err != nil {
		switch {
		case errors.Is(err, users_services.ErrCurrentPasswordIncorrect):
			ctx.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
		case errors.Is(err, users_services.ErrMFACodeRequired), errors.Is(err, users_services.ErrMFACodeInvalid):
			ctx.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		case errors.Is(err, mfa_services.ErrTooManyAttempts),
			errors.Is(err, users_services.ErrPasswordCheckRateLimited):
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		default:
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}

	if emailChanged {
		// Every other session ended with the email change; this one continues.
		c.respondWithNewSession(ctx, user.ID, "User info updated successfully")
		return
	}
	ctx.JSON(http.StatusOK, gin.H{"message": "User info updated successfully"})
}

// UpdateUIPreferences
// @Summary Save the current user's UI preferences
// @Description Saves the caller's own theme choice (mode, light and dark theme, colour-blind charts) so it
// follows them to any browser. Theme ids are validated: light ids only for light, dark ids only for dark.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body users_dto.UpdateUIPreferencesRequestDTO true "Preferences"
// @Success 200 {object} users_models.UIPreferences
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /users/me/preferences [put]
func (c *UserController) UpdateUIPreferences(ctx *gin.Context) {
	user, ok := user_middleware.GetUserFromContext(ctx)
	if !ok {
		ctx.JSON(http.StatusUnauthorized, gin.H{"error": "User not authenticated"})
		return
	}

	var request user_dto.UpdateUIPreferencesRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	prefs, err := c.userService.UpdateUIPreferences(user, &request)
	if err != nil {
		if errors.Is(err, users_models.ErrInvalidThemePreferences) {
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		logger.GetLogger().Error("saving UI preferences failed", "error", err)
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save preferences"})
		return
	}

	ctx.JSON(http.StatusOK, prefs)
}

// GenerateOAuthState
// @Summary Mint a signed CSRF state token for the legacy GitHub/Google OAuth flow
// @Description Called by the frontend right before redirecting to the provider - see oauth_state.go's doc comment
// @Tags auth
// @Produce json
// @Param provider query string true "github or google"
// @Success 200 {object} users_dto.GenerateOAuthStateResponseDTO
// @Failure 400 {object} map[string]string
// @Router /auth/oauth/state [get]
func (c *UserController) GenerateOAuthState(ctx *gin.Context) {
	provider := ctx.Query("provider")

	state, err := c.userService.GenerateOAuthState(provider)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, user_dto.GenerateOAuthStateResponseDTO{State: state})
}

// HandleGitHubOAuth
// @Summary Handle GitHub OAuth callback
// @Description Exchange GitHub authorization code for JWT token
// @Tags auth
// @Accept json
// @Produce json
// @Param request body users_dto.OAuthCallbackRequestDTO true "OAuth callback data"
// @Success 200 {object} users_dto.OAuthCallbackResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 501 {object} map[string]string
// @Failure 429 {object} map[string]string "Rate limit exceeded"
// @Router /auth/github/callback [post]
func (c *UserController) HandleGitHubOAuth(ctx *gin.Context) {
	env := config.GetEnv()
	if env.GitHubClientID == "" || env.GitHubClientSecret == "" {
		ctx.JSON(http.StatusNotImplemented, gin.H{"error": "GitHub OAuth is not configured"})
		return
	}

	var request user_dto.OAuthCallbackRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	if err := c.userService.CheckOAuthCallbackRate("github", ctx.ClientIP()); err != nil {
		writeOAuthCallbackRateError(ctx, err)
		return
	}

	response, err := c.userService.HandleGitHubOAuth(request.Code, request.RedirectUri, request.State)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if response.Token, err = user_middleware.DeliverSession(ctx, c.userService, response.Token); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start the session"})
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// HandleGoogleOAuth
// @Summary Handle Google OAuth callback
// @Description Exchange Google authorization code for JWT token
// @Tags auth
// @Accept json
// @Produce json
// @Param request body users_dto.OAuthCallbackRequestDTO true "OAuth callback data"
// @Success 200 {object} users_dto.OAuthCallbackResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 501 {object} map[string]string
// @Failure 429 {object} map[string]string "Rate limit exceeded"
// @Router /auth/google/callback [post]
func (c *UserController) HandleGoogleOAuth(ctx *gin.Context) {
	env := config.GetEnv()
	if env.GoogleClientID == "" || env.GoogleClientSecret == "" {
		ctx.JSON(http.StatusNotImplemented, gin.H{"error": "Google OAuth is not configured"})
		return
	}

	var request user_dto.OAuthCallbackRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	if err := c.userService.CheckOAuthCallbackRate("google", ctx.ClientIP()); err != nil {
		writeOAuthCallbackRateError(ctx, err)
		return
	}

	response, err := c.userService.HandleGoogleOAuth(request.Code, request.RedirectUri, request.State)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if response.Token, err = user_middleware.DeliverSession(ctx, c.userService, response.Token); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start the session"})
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// ListSSOConnectors
// @Summary List enabled SSO connectors for the login page
// @Description Public endpoint - every enabled, portal-configured OIDC SSO connector, each with a ready-to-use authorization URL
// @Tags auth
// @Produce json
// @Param redirectUri query string true "The URI the identity provider should redirect back to after sign-in"
// @Success 200 {object} sso_dto.ListPublicConnectorsResponseDTO
// @Failure 400 {object} map[string]string
// @Router /auth/sso/connectors [get]
func (c *UserController) ListSSOConnectors(ctx *gin.Context) {
	redirectUri := ctx.Query("redirectUri")
	if redirectUri == "" {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "redirectUri is required"})
		return
	}

	response, err := sso_services.GetConnectorService().ListPublicConnectors(redirectUri)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// HandleSSOCallback
// @Summary Handle a portal-configured SSO connector's callback
// @Description Exchange an authorization code for a JWT token via the connector named in the signed state parameter
// @Tags auth
// @Accept json
// @Produce json
// @Param request body sso_dto.SSOCallbackRequestDTO true "SSO callback data"
// @Success 200 {object} users_dto.OAuthCallbackResponseDTO
// @Failure 400 {object} map[string]string
// @Failure 429 {object} map[string]string "Rate limit exceeded"
// @Router /auth/sso/callback [post]
func (c *UserController) HandleSSOCallback(ctx *gin.Context) {
	var request sso_dto.SSOCallbackRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	response, err := c.userService.HandleSSOCallback(&request, ctx.ClientIP())
	if err != nil {
		if errors.Is(err, users_services.ErrLoginRateLimited) {
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
			return
		}
		ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if response.Token, err = user_middleware.DeliverSession(ctx, c.userService, response.Token); err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start the session"})
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// ExchangeCentralAssertion
// @Summary Exchange a control-plane assertion for a Site session
// @Description Server-to-server only - see users_services.UserService.ExchangeCentralAssertion
// @Tags auth
// @Accept json
// @Produce json
// @Param request body users_dto.SiteExchangeRequestDTO true "Signed assertion"
// @Success 200 {object} users_dto.SignInResponseDTO
// @Failure 400
// @Failure 403
// @Failure 404
// @Failure 409
// @Failure 429
// @Router /auth/site/exchange [post]
func (c *UserController) ExchangeCentralAssertion(ctx *gin.Context) {
	var request user_dto.SiteExchangeRequestDTO
	if err := ctx.ShouldBindJSON(&request); err != nil {
		ctx.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request format"})
		return
	}

	response, err := c.userService.ExchangeCentralAssertion(request.Assertion, ctx.ClientIP())
	if err != nil {
		switch {
		case errors.Is(err, users_services.ErrCentralExchangeDisabled):
			// 404, not 400/403: a standalone install should look like it has no such endpoint.
			ctx.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		case errors.Is(err, users_services.ErrLoginRateLimited):
			ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		case errors.Is(err, users_services.ErrCentralExchangeForbidden),
			errors.Is(err, users_services.ErrCentralExchangeAccountNotLinkable),
			errors.Is(err, users_services.ErrCentralExchangeEmailNotVerified):
			ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		case errors.Is(err, users_services.ErrCentralExchangeReplayed):
			ctx.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		default:
			ctx.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}

	ctx.JSON(http.StatusOK, response)
}

// respondWithNewSession answers a request that ended all of the user's
// sessions (password or email change) with a new one for this client, carrying
// over how the current session satisfied MFA.
func (c *UserController) respondWithNewSession(ctx *gin.Context, userID uuid.UUID, message string) {
	user, err := c.userService.GetUserByID(userID)
	if err == nil {
		var response *user_dto.SignInResponseDTO
		response, err = c.userService.GenerateAccessTokenWithOptions(user, users_services.AccessTokenOptions{
			ExtraClaims: user_middleware.SessionExtraClaims(ctx), NotASignIn: true,
		})
		if err == nil {
			var token string
			if token, err = user_middleware.DeliverSession(ctx, c.userService, response.Token); err == nil {
				ctx.JSON(http.StatusOK, gin.H{"message": message, "token": token, "userId": user.ID})
				return
			}
		}
	}
	logger.GetLogger().Warn("Failed to issue a new session after ending the others", "user", userID, "error", err)
	ctx.JSON(http.StatusOK, gin.H{"message": message + "; sign in again"})
}

func bearerToken(ctx *gin.Context) string {
	token := ctx.GetHeader("Authorization")
	if len(token) > 7 && strings.EqualFold(token[:7], "Bearer ") {
		return token[7:]
	}
	return ""
}

// inviteLink builds the emailed link on PUBLIC_URL only. The request's Host would let
// whoever sends the invite pick where the token goes, in a mail from this deployment.
// The token is in the fragment, which browsers never send to a server or proxy.
func inviteLink(publicURL, token, email string) (string, bool) {
	if publicURL == "" {
		return "", false
	}
	return fmt.Sprintf("%s/#invite=%s&email=%s", strings.TrimRight(publicURL, "/"),
		url.QueryEscape(token), url.QueryEscape(email)), true
}

func writeOAuthCallbackRateError(ctx *gin.Context, err error) {
	if errors.Is(err, users_services.ErrLoginRateLimited) {
		ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
		return
	}
	ctx.JSON(http.StatusServiceUnavailable, gin.H{"error": "Sign-in is temporarily unavailable, try again shortly"})
}
