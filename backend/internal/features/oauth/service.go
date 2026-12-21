package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	access_tokens "obzly/internal/features/access_tokens"
	audit_logs "obzly/internal/features/audit_logs"
	users_enums "obzly/internal/features/users/enums"
	mfa_services "obzly/internal/features/users/mfa/services"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	cache_utils "obzly/internal/util/cache"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const (
	accessTokenTTL    = time.Hour
	refreshTokenTTL   = 30 * 24 * time.Hour
	familyLifetime    = 90 * 24 * time.Hour
	codeTTL           = 60 * time.Second
	refreshPrefix     = "obz_ort_"
	codeKeyPrefix     = "oauth_code:"
	readScope         = access_tokens.ScopeMCPRead
	writeScope        = access_tokens.ScopeMCPWrite
	registeredIDBytes = 16

	registeredClientPrefix = "obz_dcr_"
	// unusedClientLifetime: a registered client that never gets a token is
	// deleted after this; maxUnusedClients caps how many may wait meanwhile.
	unusedClientLifetime = 24 * time.Hour
	clientCleanupEvery   = time.Hour
)

// maxUnusedClientsPerSource caps one source (registrationSource) so it can't
// fill maxUnusedClients, the ceiling for everyone.
var (
	maxUnusedClients          int64 = 20000
	maxUnusedClientsPerSource int64 = 50
)

var codeVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

type OAuthService struct {
	repository         *OAuthRepository
	userRepository     *users_repositories.UserRepository
	accessTokenService *access_tokens.AccessTokenService
	auditLogService    *audit_logs.AuditLogService
	valkey             valkey.Client
	metadataCache      *cache_utils.CacheUtil[client]
	mfaService         *mfa_services.Service
}

// AuthorizeRequest is the authorization request the consent page forwards.
type AuthorizeRequest struct {
	ResponseType        string `json:"response_type"`
	ClientID            string `json:"client_id"`
	RedirectURI         string `json:"redirect_uri"`
	Scope               string `json:"scope"`
	State               string `json:"state"`
	CodeChallenge       string `json:"code_challenge"`
	CodeChallengeMethod string `json:"code_challenge_method"`
	Resource            string `json:"resource"`
}

// AuthorizeError: Fatal errors are shown to the user (the redirect target
// can't be trusted); the others are sent back to the client's redirect_uri.
type AuthorizeError struct {
	Code        string
	Description string
	Fatal       bool
}

func (e *AuthorizeError) Error() string {
	return e.Description
}

type ConsentInfo struct {
	ClientID         string `json:"clientId"`
	ClientName       string `json:"clientName"`
	ClientURI        string `json:"clientUri,omitempty"`
	RedirectHost     string `json:"redirectHost"`
	Scope            string `json:"scope"`
	VerifiedIdentity bool   `json:"verifiedIdentity"`
	// WriteRequested: the client asked for mcp:write. It is granted only when
	// the user also ticks the consent page's write toggle.
	WriteRequested bool `json:"writeRequested"`
	// WriteNeedsMFA: write was requested but the signed-in session hasn't
	// passed MFA, so it can't be granted (set by the controller).
	WriteNeedsMFA bool `json:"writeNeedsMfa"`
	// Toolsets the user can choose from; core is always granted.
	Toolsets []access_tokens.ToolsetInfo `json:"toolsets"`
}

// ScopeChoice is what the user chose on the consent page: sites and projects
// (empty = all) and toolsets added to core.
type ScopeChoice struct {
	Sites    []string `json:"sites"`
	Projects []string `json:"projects"`
	Toolsets []string `json:"toolsets"`
}

// ErrWriteNeedsMFA: write access was approved by a session that hasn't passed MFA.
var errWriteNeedsMFA = &AuthorizeError{
	"access_denied", "write access needs two-factor authentication: turn it on in your profile first", true,
}

// ValidateAuthorize checks an authorization request for the consent page.
func (s *OAuthService) ValidateAuthorize(
	ctx context.Context, request *AuthorizeRequest, issuer, resource string,
) (*ConsentInfo, *client, *AuthorizeError) {
	if request.ClientID == "" {
		return nil, nil, &AuthorizeError{"invalid_request", "client_id is missing", true}
	}
	c, err := s.resolveClient(ctx, request.ClientID)
	if err != nil {
		return nil, nil, &AuthorizeError{"invalid_client", "Unknown or invalid client: " + err.Error(), true}
	}
	if request.RedirectURI == "" || !redirectMatches(c.RedirectURIs, request.RedirectURI) {
		return nil, nil, &AuthorizeError{"invalid_request", "redirect_uri is not registered for this client", true}
	}

	switch {
	case request.ResponseType != "code":
		return nil, c, &AuthorizeError{"unsupported_response_type", "only response_type=code is supported", false}
	case request.CodeChallenge == "" || request.CodeChallengeMethod != "S256":
		return nil, c, &AuthorizeError{"invalid_request", "PKCE with code_challenge_method=S256 is required", false}
	case request.Resource != "" && !strings.EqualFold(strings.TrimRight(request.Resource, "/"), resource):
		return nil, c, &AuthorizeError{"invalid_target", "resource must be " + resource, false}
	}
	scope, ok := normalizeScope(request.Scope)
	if !ok {
		return nil, c, &AuthorizeError{
			"invalid_scope", "supported scopes are " + readScope + " and " + writeScope, false,
		}
	}

	// Write turned off (MCP_WRITE_ENABLED): a client asking for it gets a
	// read-only grant and the consent page offers no write toggle.
	if !access_tokens.WriteEnabled() {
		scope = readScope
	}

	redirect, _ := url.Parse(request.RedirectURI)
	return &ConsentInfo{
		ClientID: c.ID, ClientName: c.Name, ClientURI: c.URI, RedirectHost: redirect.Host,
		Scope: scope, VerifiedIdentity: c.MetadataDocument, WriteRequested: scope != readScope,
		Toolsets: access_tokens.Toolsets,
	}, c, nil
}

// Decide records the decision; proof is the approving session's step-up
// (an approval mints a long-lived token, like creating an access token), and
// proof.SatisfiedElsewhere whether it passed MFA elsewhere (see
// access_tokens.AccessToken.MFASatisfied). mcp:write is granted only when the
// client requested it and the user ticked allowWrite; otherwise the grant is
// read-only. choice limits the grant. Errors are an *AuthorizeError or a
// step-up error (mfa_services.IsStepUpError).
func (s *OAuthService) Decide(
	ctx context.Context, user *users_models.User, request *AuthorizeRequest, approve, allowWrite bool,
	issuer, resource string, proof mfa_services.StepUp, choice ScopeChoice,
) (string, error) {
	info, c, authErr := s.ValidateAuthorize(ctx, request, issuer, resource)
	if authErr != nil {
		if authErr.Fatal {
			return "", authErr
		}
		return errorRedirect(request, issuer, authErr.Code, authErr.Description), nil
	}
	if !approve {
		return errorRedirect(request, issuer, "access_denied", "the user denied access"), nil
	}
	if err := s.mfaService.RequireStepUp(user, proof); err != nil {
		return "", err
	}
	mfaSatisfied := user.MFAEnabled || proof.SatisfiedElsewhere
	scope := readScope
	if info.WriteRequested && allowWrite {
		if !mfaSatisfied {
			return "", errWriteNeedsMFA
		}
		scope = readScope + " " + writeScope
	}
	grant, err := access_tokens.NewScope(choice.Sites, choice.Projects, choice.Toolsets, scope != readScope)
	if err != nil {
		return "", &AuthorizeError{"invalid_request", err.Error(), true}
	}

	code, err := randomToken(32)
	if err != nil {
		return "", &AuthorizeError{"server_error", "failed to create code", true}
	}
	payload, _ := json.Marshal(authorizationCode{
		UserID: user.ID, ClientID: c.ID, ClientName: c.Name, RedirectURI: request.RedirectURI,
		CodeChallenge: request.CodeChallenge, Scope: scope, Resource: resource,
		MFASatisfied: mfaSatisfied, Grant: &grant,
	})
	if err := s.valkey.Do(ctx, s.valkey.B().Set().Key(codeKeyPrefix+hashValue(code)).
		Value(string(payload)).Ex(codeTTL).Build()).Error(); err != nil {
		return "", &AuthorizeError{"server_error", "failed to store code", true}
	}

	access := "read-only"
	if scope != readScope {
		access = "read and write"
	}
	s.auditLogService.WriteAuditLog(
		fmt.Sprintf("OAuth app authorized for MCP: %s, %s, %s", c.Name, access, grant.Describe()), &user.ID, nil,
	)

	query := url.Values{"code": {code}, "iss": {issuer}}
	if request.State != "" {
		query.Set("state", request.State)
	}
	return appendQuery(request.RedirectURI, query), nil
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

type TokenError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
}

func (e *TokenError) Error() string {
	return e.Description
}

// ExchangeCode implements grant_type=authorization_code with PKCE.
func (s *OAuthService) ExchangeCode(
	ctx context.Context, clientID, code, redirectURI, verifier, resource string,
) (*TokenResponse, *TokenError) {
	if code == "" || clientID == "" || redirectURI == "" {
		return nil, &TokenError{"invalid_request", "code, client_id and redirect_uri are required"}
	}
	raw, err := s.valkey.Do(ctx, s.valkey.B().Getdel().Key(codeKeyPrefix+hashValue(code)).Build()).ToString()
	if err != nil {
		return nil, &TokenError{"invalid_grant", "the authorization code is invalid, expired or already used"}
	}
	var grant authorizationCode
	if json.Unmarshal([]byte(raw), &grant) != nil {
		return nil, &TokenError{"invalid_grant", "the authorization code is invalid"}
	}

	switch {
	case grant.ClientID != clientID:
		return nil, &TokenError{"invalid_grant", "the code was issued to another client"}
	case grant.RedirectURI != redirectURI:
		return nil, &TokenError{"invalid_grant", "redirect_uri does not match the authorization request"}
	case !codeVerifierPattern.MatchString(verifier) || pkceChallenge(verifier) != grant.CodeChallenge:
		return nil, &TokenError{"invalid_grant", "code_verifier does not match the code challenge"}
	case resource != "" && !strings.EqualFold(strings.TrimRight(resource, "/"), grant.Resource):
		return nil, &TokenError{"invalid_target", "resource does not match the authorization request"}
	}

	user, err := s.userRepository.GetUserByID(grant.UserID)
	if err != nil || user == nil || user.Status != users_enums.UserStatusActive {
		return nil, &TokenError{"invalid_grant", "the account is not active"}
	}

	now := time.Now().UTC()
	scope := access_tokens.TokenScope{Toolsets: []string{access_tokens.ToolsetAll}}
	if grant.Grant != nil {
		scope = *grant.Grant
	}
	response, tokenErr := s.issue(user.ID, grant.ClientID, grant.ClientName, grant.Resource, grant.Scope,
		uuid.New(), now.Add(familyLifetime), grant.MFASatisfied, scope)
	if tokenErr == nil && strings.HasPrefix(grant.ClientID, registeredClientPrefix) {
		if err := s.repository.MarkClientUsed(grant.ClientID, now); err != nil {
			logger.GetLogger().Warn("failed to mark OAuth client used", "clientId", grant.ClientID, "error", err)
		}
	}
	return response, tokenErr
}

// Refresh implements grant_type=refresh_token with rotation. Presenting an
// already-rotated token revokes the whole family (stolen token defence).
func (s *OAuthService) Refresh(clientID, refreshToken, resource string) (*TokenResponse, *TokenError) {
	invalid := &TokenError{"invalid_grant", "the refresh token is invalid, expired or revoked"}
	if refreshToken == "" || clientID == "" {
		return nil, &TokenError{"invalid_request", "refresh_token and client_id are required"}
	}

	token, err := s.repository.GetRefreshTokenByHash(hashValue(refreshToken))
	if err != nil || token == nil || token.ClientID != clientID {
		return nil, invalid
	}
	now := time.Now().UTC()
	if token.RevokedAt != nil || !now.Before(token.ExpiresAt) {
		return nil, invalid
	}
	if resource != "" && !strings.EqualFold(strings.TrimRight(resource, "/"), token.Audience) {
		return nil, &TokenError{"invalid_target", "resource does not match the original grant"}
	}

	consumed, err := s.repository.MarkUsed(token.ID, now)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to rotate the refresh token"}
	}
	if !consumed {
		s.revokeFamily(token.FamilyID)
		return nil, invalid
	}

	user, err := s.userRepository.GetUserByID(token.UserID)
	if err != nil || user == nil || user.Status != users_enums.UserStatusActive {
		s.revokeFamily(token.FamilyID)
		return nil, &TokenError{"invalid_grant", "the account is not active"}
	}
	if token.CreatedAt.Before(user.PasswordCreationTime) {
		s.revokeFamily(token.FamilyID)
		return nil, invalid
	}
	if user.SSOSignInTooOld(now, access_tokens.SSOSignInMaxAge()) {
		s.revokeFamily(token.FamilyID)
		return nil, &TokenError{"invalid_grant", "sign in to Obzly through your identity provider again"}
	}

	return s.issue(user.ID, token.ClientID, token.ClientName, token.Audience, token.Scopes,
		token.FamilyID, token.FamilyExpiresAt, token.MFASatisfied,
		access_tokens.ParseScope(token.ScopeSites, token.ScopeProjects, token.Toolsets))
}

type RegisterRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type RegisterResponse struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
}

// Register implements RFC 7591 for public clients (no client secret). clientIP
// is the caller's, for the per-source cap.
func (s *OAuthService) Register(request *RegisterRequest, clientIP string) (*RegisterResponse, *TokenError) {
	if err := validateRedirectURIs(request.RedirectURIs); err != nil {
		return nil, &TokenError{"invalid_redirect_uri", err.Error()}
	}
	if method := request.TokenEndpointAuthMethod; method != "" && method != "none" {
		return nil, &TokenError{
			"invalid_client_metadata",
			"only public clients (token_endpoint_auth_method=none) are supported",
		}
	}

	if err := validateClientURI(request.ClientURI); err != nil {
		return nil, &TokenError{"invalid_client_metadata", err.Error()}
	}
	// Registration is open, so the clients nobody has used yet are capped, per
	// source and overall.
	since := time.Now().UTC().Add(-unusedClientLifetime)
	source := registrationSource(clientIP)
	fromSource, err := s.repository.CountUnusedClientsFromSince(source, since)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to register client"}
	}
	if fromSource >= maxUnusedClientsPerSource {
		return nil, &TokenError{
			"temporarily_unavailable",
			"too many unused clients registered from this address, retry later",
		}
	}
	pending, err := s.repository.CountUnusedClientsSince(since)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to register client"}
	}
	if pending >= maxUnusedClients {
		return nil, &TokenError{"temporarily_unavailable", "too many clients registered recently, retry later"}
	}

	suffix, err := randomToken(registeredIDBytes)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to register client"}
	}
	name := truncate(strings.TrimSpace(request.ClientName), maxClientNameChars)
	if name == "" {
		name = "Unnamed MCP client"
	}
	redirects, _ := json.Marshal(request.RedirectURIs)
	registered := &RegisteredClient{
		ClientID: registeredClientPrefix + suffix, ClientName: name, RedirectURIs: string(redirects),
		CreatedAt: time.Now().UTC(), RegisteredFrom: &source,
	}
	if request.ClientURI != "" {
		registered.ClientURI = &request.ClientURI
	}
	if err := s.repository.CreateClient(registered); err != nil {
		return nil, &TokenError{"server_error", "failed to register client"}
	}

	return &RegisterResponse{
		ClientID: registered.ClientID, ClientName: name, RedirectURIs: request.RedirectURIs,
		TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, ClientIDIssuedAt: registered.CreatedAt.Unix(),
	}, nil
}

// StartClientCleanup deletes registered clients never used within a day,
// hourly across replicas (leader-locked).
func (s *OAuthService) StartClientCleanup(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(clientCleanupEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err := leaderlock.RunAtMostEvery(ctx, s.valkey, "oauth-client-cleanup",
					clientCleanupEvery, 2*clientCleanupEvery, s.deleteUnusedClients)
				if err != nil {
					logger.GetLogger().Warn("OAuth client cleanup failed", "error", err)
				}
			}
		}
	}()
}

type ConnectedAppDTO struct {
	ID         uuid.UUID                       `json:"id"`
	ClientName string                          `json:"clientName"`
	ClientID   string                          `json:"clientId"`
	LastUsedAt time.Time                       `json:"lastUsedAt"`
	ExpiresAt  time.Time                       `json:"expiresAt"`
	Scopes     []string                        `json:"scopes"`
	Scope      access_tokens.TokenScope        `json:"scope"`
	Activity   *access_tokens.TokenActivityDTO `json:"activity,omitempty"`
}

func (s *OAuthService) ListConnectedApps(user *users_models.User) ([]ConnectedAppDTO, error) {
	tokens, err := s.repository.ListActiveByUser(user.ID, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	families := make([]uuid.UUID, 0, len(tokens))
	for _, t := range tokens {
		families = append(families, t.FamilyID)
	}
	activity, err := s.accessTokenService.Activity(user.ID, families)
	if err != nil {
		return nil, err
	}
	apps := make([]ConnectedAppDTO, 0, len(tokens))
	for _, t := range tokens {
		apps = append(apps, ConnectedAppDTO{
			ID: t.FamilyID, ClientName: t.ClientName, ClientID: t.ClientID,
			LastUsedAt: t.CreatedAt, ExpiresAt: t.FamilyExpiresAt, Scopes: strings.Fields(t.Scopes),
			Scope:    access_tokens.ParseScope(t.ScopeSites, t.ScopeProjects, t.Toolsets),
			Activity: activity[t.FamilyID],
		})
	}
	return apps, nil
}

var ErrAppNotFound = errors.New("connected app not found")

func (s *OAuthService) RevokeConnectedApp(user *users_models.User, familyID uuid.UUID) error {
	revoked, err := s.repository.RevokeUserFamily(user.ID, familyID, time.Now().UTC())
	if err != nil {
		return err
	}
	if !revoked {
		return ErrAppNotFound
	}
	_ = s.accessTokenService.RevokeFamily(familyID)
	s.auditLogService.WriteAuditLog(fmt.Sprintf("OAuth app access revoked: %s", familyID), &user.ID, nil)
	return nil
}

func (s *OAuthService) issue(
	userID uuid.UUID, clientID, clientName, audience, scopes string, familyID uuid.UUID, familyExpires time.Time,
	mfaSatisfied bool, grant access_tokens.TokenScope,
) (*TokenResponse, *TokenError) {
	now := time.Now().UTC()
	_ = s.repository.DeleteExpired(userID, now)

	accessToken, _, err := s.accessTokenService.IssueOAuth(
		userID, clientID, clientName, audience, scopes, familyID, accessTokenTTL, mfaSatisfied, grant,
	)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to issue access token"}
	}

	suffix, err := randomToken(32)
	if err != nil {
		return nil, &TokenError{"server_error", "failed to issue refresh token"}
	}
	refreshToken := refreshPrefix + suffix
	expires := now.Add(refreshTokenTTL)
	if familyExpires.Before(expires) {
		expires = familyExpires
	}
	refresh := &RefreshToken{
		ID: uuid.New(), FamilyID: familyID, UserID: userID, ClientID: clientID, ClientName: clientName,
		TokenHash: hashValue(refreshToken), Scopes: scopes, Audience: audience,
		FamilyExpiresAt: familyExpires, ExpiresAt: expires, CreatedAt: now, MFASatisfied: mfaSatisfied,
	}
	refresh.ScopeSites, refresh.ScopeProjects, refresh.Toolsets = grant.Columns()
	if err := s.repository.CreateRefreshToken(refresh); err != nil {
		return nil, &TokenError{"server_error", "failed to issue refresh token"}
	}

	return &TokenResponse{
		AccessToken: accessToken, TokenType: "Bearer", ExpiresIn: int(accessTokenTTL.Seconds()),
		RefreshToken: refreshToken, Scope: scopes,
	}, nil
}

func (s *OAuthService) revokeFamily(familyID uuid.UUID) {
	now := time.Now().UTC()
	_ = s.repository.RevokeFamily(familyID, now)
	_ = s.accessTokenService.RevokeFamily(familyID)
}

func (s *OAuthService) resolveClient(ctx context.Context, clientID string) (*client, error) {
	if isMetadataDocumentClientID(clientID) {
		if cached := s.metadataCache.Get(clientID); cached != nil {
			return cached, nil
		}
		c, err := fetchMetadataDocument(ctx, clientID)
		if err != nil {
			return nil, err
		}
		s.metadataCache.Set(clientID, c)
		return c, nil
	}

	registered, err := s.repository.GetClient(clientID)
	if err != nil {
		return nil, err
	}
	if registered == nil {
		return nil, errUnknownClient
	}
	var redirects []string
	_ = json.Unmarshal([]byte(registered.RedirectURIs), &redirects)
	c := &client{ID: registered.ClientID, Name: registered.ClientName, RedirectURIs: redirects}
	if registered.ClientURI != nil {
		c.URI = *registered.ClientURI
	}
	return c, nil
}

// normalizeScope is the requested scope: mcp:read (also for an empty scope),
// or "mcp:read mcp:write" when mcp:write is asked for - write always comes
// with read. Any other scope is refused.
func normalizeScope(scope string) (string, bool) {
	write := false
	for _, field := range strings.Fields(scope) {
		switch field {
		case readScope:
		case writeScope:
			write = true
		default:
			return "", false
		}
	}
	if write {
		return readScope + " " + writeScope, true
	}
	return readScope, true
}

func errorRedirect(request *AuthorizeRequest, issuer, code, description string) string {
	query := url.Values{"error": {code}, "error_description": {description}, "iss": {issuer}}
	if request.State != "" {
		query.Set("state", request.State)
	}
	return appendQuery(request.RedirectURI, query)
}

func appendQuery(rawURL string, query url.Values) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	existing := parsed.Query()
	for key, values := range query {
		existing[key] = values
	}
	parsed.RawQuery = existing.Encode()
	return parsed.String()
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomToken(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func hashValue(value string) string {
	return access_tokens.HashToken(value)
}

func (s *OAuthService) deleteUnusedClients(ctx context.Context) error {
	deleted, err := s.repository.DeleteUnusedClients(ctx, time.Now().UTC().Add(-unusedClientLifetime))
	if err == nil && deleted > 0 {
		logger.GetLogger().Info("Deleted unused OAuth clients", "count", deleted)
	}
	return err
}

// registrationSource is a hash of the caller's address: the IP, or its /64 for
// IPv6, where one host easily holds a whole /64.
func registrationSource(clientIP string) string {
	key := clientIP
	if ip := net.ParseIP(clientIP); ip != nil {
		if ip.To4() == nil {
			key = ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
		} else {
			key = ip.String()
		}
	}
	return hashValue("oauth-register:" + key)
}
