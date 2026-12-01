package access_tokens

import (
	"time"

	audit_logs "obzly/internal/features/audit_logs"

	"github.com/google/uuid"
)

type CreateAccessTokenRequestDTO struct {
	Name          string  `json:"name"          binding:"required,min=1,max=100"`
	ExpiresInDays int     `json:"expiresInDays" binding:"required,oneof=30 90 365"`
	MFACode       *string `json:"mfaCode"`
	// Write adds the mcp:write scope (MCP write tools). Needs a session that passed MFA.
	Write bool `json:"write"`
	// Sites and Projects limit the token (empty = all); Toolsets are added to
	// core (the write toolset comes with write).
	Sites    []string `json:"sites"`
	Projects []string `json:"projects"`
	Toolsets []string `json:"toolsets"`
}

// UpdateAccessTokenRequestDTO replaces a token's scope; write access stays as created.
type UpdateAccessTokenRequestDTO struct {
	Sites    []string `json:"sites"`
	Projects []string `json:"projects"`
	Toolsets []string `json:"toolsets"`
	MFACode  *string  `json:"mfaCode"`
}

// TokenActivityDTO sums a token's MCP calls over the last ActivityDays days.
type TokenActivityDTO struct {
	Calls      int64      `json:"calls"`
	Failed     int64      `json:"failed"`
	LastCallAt *time.Time `json:"lastCallAt"`
}

type TokenActivityResponseDTO struct {
	Calls []audit_logs.TokenCall `json:"calls"`
}

type AccessTokenDTO struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"tokenPrefix"`
	Scopes      []string   `json:"scopes"`
	ExpiresAt   time.Time  `json:"expiresAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt"`
	CreatedAt   time.Time  `json:"createdAt"`
	Scope       TokenScope `json:"scope"`
	// Activity: MCP calls in the last ActivityDays days (list only).
	Activity *TokenActivityDTO `json:"activity,omitempty"`
}

type CreateAccessTokenResponseDTO struct {
	// Token is the full value, returned only here.
	Token       string         `json:"token"`
	AccessToken AccessTokenDTO `json:"accessToken"`
}

type ListAccessTokensResponseDTO struct {
	AccessTokens []AccessTokenDTO `json:"accessTokens"`
	// WriteAvailable: new tokens can ask for write access (MCP_WRITE_ENABLED).
	WriteAvailable bool `json:"writeAvailable"`
	// Toolsets a token can be given; ActivityDays is the activity period.
	Toolsets     []ToolsetInfo `json:"toolsets"`
	ActivityDays int           `json:"activityDays"`
}

func toDTO(t *AccessToken) AccessTokenDTO {
	return AccessTokenDTO{
		ID:          t.ID,
		Name:        t.Name,
		TokenPrefix: t.TokenPrefix,
		Scopes:      splitScopes(t.Scopes),
		ExpiresAt:   t.ExpiresAt,
		LastUsedAt:  t.LastUsedAt,
		CreatedAt:   t.CreatedAt,
		Scope:       t.Scope(),
	}
}
