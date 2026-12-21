// Package readauth authenticates the root-mounted read APIs (Prometheus- and
// Jaeger-compatible), whose clients can't sign in: they send a session token,
// a personal access token, an MCP OAuth token, or a project API key that has
// the read scope. Other API keys only ingest and are refused.
package readauth

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"obzly/internal/authz"
	access_tokens "obzly/internal/features/access_tokens"
	api_keys "obzly/internal/features/api_keys"
	users_models "obzly/internal/features/users/models"
	users_services "obzly/internal/features/users/services"
	"obzly/internal/util/publicurl"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	ErrAPIKeyRefused = errors.New(`this API key can only send data: tick "Read metrics and traces" for a ` +
		`key under the project's API keys (the read scope), or send a personal access token, as ` +
		`Authorization: Bearer or the basic auth password`)
	ErrUnauthenticated = errors.New("send a personal access token or an API key with the read scope as " +
		"Authorization: Bearer (or as the basic auth password)")
	ErrInvalidToken = errors.New("invalid or expired token")
	ErrMFARequired  = errors.New("two-factor authentication is required for this account: turn it on in " +
		"your profile")
	ErrForbidden   = errors.New("no access to this project")
	ErrUnavailable = errors.New("the sign-in check is temporarily unavailable, try again shortly")
)

// apiKeyQueryParam: the key in the URL is still accepted (documented for
// Jaeger and Prometheus clients that can't set a header), but it is taken
// out of the request URL once read, so nothing logs it later.
const apiKeyQueryParam = "api_key"

// principalKey holds, on the gin context, who Authenticate let in.
const principalKey = "readauth.principal"

// Authenticate checks the reader of projectID's data: a user with at least
// read access to the project (returned), or a read-scoped API key of that
// project (nil user). PrincipalID then names the reader.
func Authenticate(ctx *gin.Context, projectID uuid.UUID) (*users_models.User, error) {
	token := bearerToken(ctx.Request)
	queryKey := takeQueryAPIKey(ctx.Request)
	if token == "" {
		if apiKey := firstNonEmpty(ctx.GetHeader("X-API-Key"), queryKey); apiKey != "" {
			return nil, authenticateAPIKey(ctx, apiKey, projectID)
		}
		return nil, ErrUnauthenticated
	}
	if strings.HasPrefix(token, api_keys.TokenPrefix) {
		return nil, authenticateAPIKey(ctx, token, projectID)
	}

	user, mfaSatisfied, projects, err := resolve(ctx.Request, token)
	if err != nil {
		return nil, err
	}
	// A token limited to some projects reads only those here too.
	if len(projects) > 0 && !slices.Contains(projects, projectID.String()) {
		return nil, ErrForbidden
	}
	// The rule RequireMFAIfEnforced applies to every signed-in route.
	if !mfaSatisfied && !user.MFAEnabled {
		return nil, ErrMFARequired
	}

	decision, err := authz.Authorize(ctx.Request.Context(), user, authz.ProjectRead, authz.Project(projectID))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if !decision.Allowed {
		return nil, ErrForbidden
	}
	ctx.Set(principalKey, user.ID)
	return user, nil
}

// PrincipalID is the user or API key Authenticate let in (uuid.Nil before).
func PrincipalID(ctx *gin.Context) uuid.UUID {
	id, _ := ctx.Value(principalKey).(uuid.UUID)
	return id
}

// Status is the HTTP status for an Authenticate error.
func Status(err error) int {
	switch {
	case errors.Is(err, ErrAPIKeyRefused), errors.Is(err, ErrUnauthenticated), errors.Is(err, ErrInvalidToken):
		return http.StatusUnauthorized
	case errors.Is(err, ErrMFARequired), errors.Is(err, ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, ErrUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// Message is the client-facing text for an Authenticate error: lookup
// failures stay in the log.
func Message(err error) string {
	for _, known := range []error{
		ErrAPIKeyRefused, ErrUnauthenticated, ErrInvalidToken, ErrMFARequired, ErrForbidden, ErrUnavailable,
	} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "failed to check the credentials"
}

func authenticateAPIKey(ctx *gin.Context, token string, projectID uuid.UUID) error {
	resolved, err := api_keys.GetApiKeyService().ResolveProjectFromApiKey(token)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if !resolved.IsValid {
		return ErrInvalidToken
	}
	if !resolved.HasScope(api_keys.ScopeRead) {
		return ErrAPIKeyRefused
	}
	if resolved.ProjectID != projectID {
		return ErrForbidden
	}
	ctx.Set(principalKey, resolved.ApiKeyID)
	return nil
}

// takeQueryAPIKey returns the api_key query value and removes it from the
// request URL.
func takeQueryAPIKey(request *http.Request) string {
	query := request.URL.Query()
	key := query.Get(apiKeyQueryParam)
	if !query.Has(apiKeyQueryParam) {
		return ""
	}
	query.Del(apiKeyQueryParam)
	request.URL.RawQuery = query.Encode()
	request.RequestURI = request.URL.RequestURI()
	return key
}

// bearerToken also takes a basic auth password: Grafana datasources offer
// basic auth where some can't set headers.
func bearerToken(request *http.Request) string {
	header := request.Header.Get("Authorization")
	if token, ok := strings.CutPrefix(header, "Bearer "); ok {
		return strings.TrimSpace(token)
	}
	if _, token, ok := request.BasicAuth(); ok {
		return token
	}
	return ""
}

// resolve returns the user, whether MFA is satisfied and, for an access
// token limited to some projects, those projects.
func resolve(request *http.Request, token string) (*users_models.User, bool, []string, error) {
	if strings.HasPrefix(token, access_tokens.TokenPrefix) || strings.HasPrefix(token, access_tokens.OAuthTokenPrefix) {
		user, accessToken, err := access_tokens.GetAccessTokenService().
			Authenticate(token, publicurl.MCPResource(request))
		if errors.Is(err, access_tokens.ErrInvalidToken) {
			return nil, false, nil, ErrInvalidToken
		}
		if err != nil {
			return nil, false, nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		if !slices.Contains(strings.Fields(accessToken.Scopes), access_tokens.ScopeMCPRead) {
			return nil, false, nil, ErrInvalidToken
		}
		return user, accessToken.MFASatisfied, accessToken.Scope().Projects, nil
	}

	user, claims, err := users_services.GetUserService().GetUserAndClaimsFromToken(token)
	if errors.Is(err, users_services.ErrAuthUnavailable) {
		return nil, false, nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if err != nil {
		return nil, false, nil, ErrInvalidToken
	}
	return user, users_services.ClaimsSatisfyMFA(claims), nil, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
