package access_tokens

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"obzly/internal/config"
	audit_logs "obzly/internal/features/audit_logs"
	users_enums "obzly/internal/features/users/enums"
	mfa_services "obzly/internal/features/users/mfa/services"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	cache_utils "obzly/internal/util/cache"

	"github.com/google/uuid"
)

// AccessTokenService manages personal access tokens, which authenticate a user
// on the MCP endpoint and the Prometheus/Jaeger read APIs (readauth).
type AccessTokenService struct {
	repository                *AccessTokenRepository
	userRepository            *users_repositories.UserRepository
	auditLogService           *audit_logs.AuditLogService
	mfaService                *mfa_services.Service
	lastUsedThrottleCacheUtil *cache_utils.CacheUtil[bool]
}

const (
	TokenPrefix      = "obz_pat_"
	OAuthTokenPrefix = "obz_oat_"
	ScopeMCPRead     = "mcp:read"
	// ScopeMCPWrite is opt-in: it adds the MCP write tools to a token that
	// always has ScopeMCPRead too.
	ScopeMCPWrite    = "mcp:write"
	maxActivePerUser = 20
	tokenRandomBytes = 32
	// ActivityDays is how far back a token's MCP call counts go.
	ActivityDays     = 30
	recentCallsLimit = 50
)

var (
	writeEnabledOverride atomic.Pointer[bool]
	ssoSignInAgeOverride atomic.Pointer[time.Duration]
)

var (
	ErrInvalidToken    = errors.New("invalid or expired access token")
	ErrMFACodeRequired = errors.New("MFA code required to create an access token")
	ErrMFACodeInvalid  = errors.New("invalid MFA code")
	ErrTooManyTokens   = fmt.Errorf("at most %d active access tokens per user - revoke one first", maxActivePerUser)
	ErrTokenNotFound   = errors.New("access token not found")
	// ErrSSOSignInRequired is an ErrInvalidToken that says how to fix it.
	ErrSSOSignInRequired = fmt.Errorf(
		"%w: sign in to Obzly through your identity provider again to keep using access tokens", ErrInvalidToken)
	// ErrWriteRequiresMFA: write access needs a creating session that passed MFA.
	ErrWriteDisabled    = errors.New("write access for MCP is turned off on this server")
	ErrWriteRequiresMFA = errors.New(
		"write access needs two-factor authentication: turn it on in your profile (or sign in through a " +
			"provider that enforces it), then create the token again")
	// ErrWriteNotGranted: the write toolset needs the write access chosen at creation.
	ErrWriteNotGranted = errors.New("changes (the write toolset) need write access, which is chosen when a " +
		"token is created - create a new token for it")
)

// Create issues a personal access token. sessionSatisfiesMFA is whether the
// creating session passed MFA elsewhere (control plane, trusted IdP).
func (s *AccessTokenService) Create(
	user *users_models.User,
	request *CreateAccessTokenRequestDTO,
	sessionSatisfiesMFA bool,
) (*CreateAccessTokenResponseDTO, error) {
	if request.Write && !WriteEnabled() {
		return nil, ErrWriteDisabled
	}
	if err := s.requireMFAIfEnabled(user, request.MFACode); err != nil {
		return nil, err
	}
	mfaSatisfied := user.MFAEnabled || sessionSatisfiesMFA
	if request.Write && !mfaSatisfied {
		return nil, ErrWriteRequiresMFA
	}
	if slices.Contains(request.Toolsets, ToolsetWrite) && !request.Write {
		return nil, ErrWriteNotGranted
	}
	scope, err := NewScope(request.Sites, request.Projects, request.Toolsets, request.Write)
	if err != nil {
		return nil, err
	}
	scopes := ScopeMCPRead
	if request.Write {
		scopes = ScopeMCPRead + " " + ScopeMCPWrite
	}

	now := time.Now().UTC()
	active, err := s.repository.ListActiveByUser(user.ID, now)
	if err != nil {
		return nil, fmt.Errorf("failed to list access tokens: %w", err)
	}
	if len(active) >= maxActivePerUser {
		return nil, ErrTooManyTokens
	}

	fullToken, err := generateToken(TokenPrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to generate token: %w", err)
	}

	token := &AccessToken{
		ID:          uuid.New(),
		UserID:      user.ID,
		Name:        strings.TrimSpace(request.Name),
		TokenPrefix: fullToken[:len(TokenPrefix)+6] + "...",
		TokenHash:   hashToken(fullToken),
		Scopes:      scopes,
		ExpiresAt:   now.AddDate(0, 0, request.ExpiresInDays),
		CreatedAt:   now,
		Kind:        KindPersonal,
		// A Member's token must not later stand in for MFA once they
		// are promoted to Admin.
		MFASatisfied: mfaSatisfied,
	}
	token.ScopeSites, token.ScopeProjects, token.Toolsets = scope.Columns()
	if err := s.repository.Create(token); err != nil {
		return nil, fmt.Errorf("failed to create access token: %w", err)
	}

	access := "read-only"
	if request.Write {
		access = "read and write"
	}
	s.auditLogService.WriteAuditLog(
		fmt.Sprintf("Access token created: %s (%s), %s, %s", token.Name, token.TokenPrefix, access,
			scope.Describe()), &user.ID, nil,
	)

	return &CreateAccessTokenResponseDTO{Token: fullToken, AccessToken: toDTO(token)}, nil
}

func (s *AccessTokenService) List(user *users_models.User) (*ListAccessTokensResponseDTO, error) {
	tokens, err := s.repository.ListActiveByUser(user.ID, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("failed to list access tokens: %w", err)
	}

	ids := make([]uuid.UUID, 0, len(tokens))
	for _, token := range tokens {
		ids = append(ids, token.ID)
	}
	activity, err := s.Activity(user.ID, ids)
	if err != nil {
		return nil, fmt.Errorf("failed to read token activity: %w", err)
	}

	response := &ListAccessTokensResponseDTO{
		AccessTokens:   make([]AccessTokenDTO, 0, len(tokens)),
		WriteAvailable: WriteEnabled(),
		Toolsets:       Toolsets,
		ActivityDays:   ActivityDays,
	}
	for _, token := range tokens {
		dto := toDTO(token)
		dto.Activity = activity[token.ID]
		response.AccessTokens = append(response.AccessTokens, dto)
	}
	return response, nil
}

// Update replaces the scope of one of the user's tokens. Widening it is as
// sensitive as creating a token, so it asks for the MFA code the same way.
func (s *AccessTokenService) Update(
	user *users_models.User, tokenID uuid.UUID, request *UpdateAccessTokenRequestDTO,
) (*AccessTokenDTO, error) {
	token, err := s.repository.GetActiveByUser(user.ID, tokenID, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("failed to read access token: %w", err)
	}
	if token == nil {
		return nil, ErrTokenNotFound
	}
	if err := s.requireMFAIfEnabled(user, request.MFACode); err != nil {
		return nil, err
	}
	canWrite := HasScope(splitScopes(token.Scopes), ScopeMCPWrite)
	wantsWrite := slices.Contains(request.Toolsets, ToolsetWrite)
	if wantsWrite && !canWrite {
		return nil, ErrWriteNotGranted
	}
	scope, err := NewScope(request.Sites, request.Projects, request.Toolsets, wantsWrite)
	if err != nil {
		return nil, err
	}
	sites, projects, toolsets := scope.Columns()
	if err := s.repository.UpdateScope(token.ID, sites, projects, toolsets); err != nil {
		return nil, fmt.Errorf("failed to update access token: %w", err)
	}
	token.ScopeSites, token.ScopeProjects, token.Toolsets = sites, projects, toolsets

	s.auditLogService.WriteAuditLog(
		fmt.Sprintf("Access token scope changed: %s (%s), %s", token.Name, token.TokenPrefix, scope.Describe()),
		&user.ID, nil,
	)
	dto := toDTO(token)
	return &dto, nil
}

// Activity sums the user's MCP calls over the last ActivityDays days per
// token or OAuth grant id; ids without calls are left out.
func (s *AccessTokenService) Activity(userID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]*TokenActivityDTO, error) {
	rows, err := s.auditLogService.TokenActivity(userID, ids, time.Now().UTC().AddDate(0, 0, -ActivityDays))
	if err != nil {
		return nil, err
	}
	activity := make(map[uuid.UUID]*TokenActivityDTO, len(rows))
	for id, row := range rows {
		lastCallAt := row.LastCallAt
		activity[id] = &TokenActivityDTO{Calls: row.Calls, Failed: row.Failed, LastCallAt: &lastCallAt}
	}
	return activity, nil
}

// RecentCalls is the user's newest MCP calls made with one of their tokens or
// connected apps (by grant id); other users' entries never match.
func (s *AccessTokenService) RecentCalls(userID, grantID uuid.UUID) (*TokenActivityResponseDTO, error) {
	calls, err := s.auditLogService.RecentTokenCalls(userID, grantID, recentCallsLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to read token activity: %w", err)
	}
	return &TokenActivityResponseDTO{Calls: calls}, nil
}

func (s *AccessTokenService) Revoke(user *users_models.User, tokenID uuid.UUID) error {
	revoked, err := s.repository.Revoke(user.ID, tokenID, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("failed to revoke access token: %w", err)
	}
	if !revoked {
		return ErrTokenNotFound
	}

	s.auditLogService.WriteAuditLog(fmt.Sprintf("Access token revoked: %s", tokenID), &user.ID, nil)
	return nil
}

// IssueOAuth creates a short-lived OAuth access token bound to audience.
func (s *AccessTokenService) IssueOAuth(
	userID uuid.UUID, clientID, clientName, audience, scopes string, familyID uuid.UUID, ttl time.Duration,
	mfaSatisfied bool, scope TokenScope,
) (string, time.Time, error) {
	fullToken, err := generateToken(OAuthTokenPrefix)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("failed to generate token: %w", err)
	}

	now := time.Now().UTC()
	_ = s.repository.DeleteExpiredOAuth(userID, now)

	token := &AccessToken{
		ID:           uuid.New(),
		UserID:       userID,
		Name:         clientName,
		TokenPrefix:  fullToken[:len(OAuthTokenPrefix)+6] + "...",
		TokenHash:    hashToken(fullToken),
		Scopes:       scopes,
		ExpiresAt:    now.Add(ttl),
		CreatedAt:    now,
		Kind:         KindOAuth,
		ClientID:     &clientID,
		Audience:     &audience,
		FamilyID:     &familyID,
		MFASatisfied: mfaSatisfied,
	}
	token.ScopeSites, token.ScopeProjects, token.Toolsets = scope.Columns()
	if err := s.repository.Create(token); err != nil {
		return "", time.Time{}, fmt.Errorf("failed to store access token: %w", err)
	}
	return fullToken, token.ExpiresAt, nil
}

func (s *AccessTokenService) RevokeFamily(familyID uuid.UUID) error {
	return s.repository.RevokeFamily(familyID, time.Now().UTC())
}

// Authenticate resolves a token to its active user. Revocation, expiry, password
// changes and deactivation apply immediately (no cache); OAuth tokens must match audience.
func (s *AccessTokenService) Authenticate(rawToken, audience string) (*users_models.User, *AccessToken, error) {
	if !strings.HasPrefix(rawToken, TokenPrefix) && !strings.HasPrefix(rawToken, OAuthTokenPrefix) {
		return nil, nil, ErrInvalidToken
	}

	token, err := s.repository.GetByHash(hashToken(rawToken))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to look up access token: %w", err)
	}
	now := time.Now().UTC()
	if token == nil || !token.IsActive(now) {
		return nil, nil, ErrInvalidToken
	}
	if token.Kind == KindOAuth && (token.Audience == nil || !strings.EqualFold(*token.Audience, audience)) {
		return nil, nil, ErrInvalidToken
	}

	user, err := s.userRepository.GetUserByID(token.UserID)
	if err != nil || user == nil || user.Status != users_enums.UserStatusActive {
		return nil, nil, ErrInvalidToken
	}
	// Password changes revoke tokens; this also covers ones that predate it.
	if token.CreatedAt.Before(user.PasswordCreationTime) {
		return nil, nil, ErrInvalidToken
	}
	if user.SSOSignInTooOld(now, SSOSignInMaxAge()) {
		return nil, nil, ErrSSOSignInRequired
	}

	s.recordLastUsed(token.ID)
	return user, token, nil
}

// requireMFAIfEnabled is the shared step-up check, kept to the code (as
// before) and with this feature's own messages.
func (s *AccessTokenService) requireMFAIfEnabled(user *users_models.User, code *string) error {
	err := s.mfaService.RequireStepUp(user, mfa_services.StepUp{Code: code})
	switch {
	case errors.Is(err, mfa_services.ErrStepUpCodeRequired):
		return ErrMFACodeRequired
	case errors.Is(err, mfa_services.ErrStepUpCodeInvalid):
		return ErrMFACodeInvalid
	default:
		return err
	}
}

// recordLastUsed writes last_used_at at most once per throttle window.
func (s *AccessTokenService) recordLastUsed(tokenID uuid.UUID) {
	key := tokenID.String()
	if s.lastUsedThrottleCacheUtil.Get(key) != nil {
		return
	}
	marker := true
	s.lastUsedThrottleCacheUtil.Set(key, &marker)

	go func() {
		_ = s.repository.UpdateLastUsedAt(tokenID, time.Now().UTC())
	}()
}

func generateToken(prefix string) (string, error) {
	random := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(random), nil
}

// HashToken is the stored form of any opaque token (SHA-256, hex).
func HashToken(token string) string {
	return hashToken(token)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// WriteEnabled is MCP_WRITE_ENABLED: off, nobody is given mcp:write and tokens
// that already hold it are served read-only.
func WriteEnabled() bool {
	if override := writeEnabledOverride.Load(); override != nil {
		return *override
	}
	return config.GetEnv().MCPWriteEnabled
}

// SetWriteEnabled overrides MCP_WRITE_ENABLED for tests.
func SetWriteEnabled(enabled bool) {
	writeEnabledOverride.Store(&enabled)
}

// SSOSignInMaxAge is SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS (see User.SSOSignInTooOld).
func SSOSignInMaxAge() time.Duration {
	if override := ssoSignInAgeOverride.Load(); override != nil {
		return *override
	}
	return config.GetEnv().SSOTokenSignInMaxAge
}

// SetSSOSignInMaxAge overrides SSO_TOKEN_SIGN_IN_MAX_AGE_DAYS for tests.
func SetSSOSignInMaxAge(maxAge time.Duration) {
	ssoSignInAgeOverride.Store(&maxAge)
}

// HasScope reports whether a space-separated scope list holds scope.
func HasScope(scopes []string, scope string) bool {
	return slices.Contains(scopes, scope)
}

func splitScopes(scopes string) []string {
	return strings.Fields(scopes)
}
