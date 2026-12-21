package sso_dto

import (
	"time"

	sso_models "obzly/internal/features/users/sso/models"

	"github.com/google/uuid"
)

// ConnectorResponseDTO never includes the client secret after creation;
// HasClientSecret tells the UI one is configured.
type ConnectorResponseDTO struct {
	ID                   uuid.UUID               `json:"id"`
	Name                 string                  `json:"name"`
	ProviderType         sso_models.ProviderType `json:"providerType"`
	IssuerURL            string                  `json:"issuerUrl"`
	ClientID             string                  `json:"clientId"`
	HasClientSecret      bool                    `json:"hasClientSecret"`
	Scopes               string                  `json:"scopes"`
	GroupsClaim          string                  `json:"groupsClaim"`
	RequireVerifiedEmail bool                    `json:"requireVerifiedEmail"`
	// MFATrust: off (always Obzly's MFA), amr (skip it when the ID token's amr
	// shows a second factor) or always (skip it for every sign-in through this connector).
	MFATrust sso_models.MFATrustMode `json:"mfaTrust" enums:"off,amr,always"`
	// TrustIdPMFA is deprecated: mfaTrust != "off".
	TrustIdPMFA bool      `json:"trustIdpMfa"`
	ButtonLabel string    `json:"buttonLabel"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

func ToConnectorResponseDTO(c *sso_models.Connector) *ConnectorResponseDTO {
	return &ConnectorResponseDTO{
		ID:                   c.ID,
		Name:                 c.Name,
		ProviderType:         c.ProviderType,
		IssuerURL:            c.IssuerURL,
		ClientID:             c.ClientID,
		HasClientSecret:      c.ClientSecretEncrypted != "",
		Scopes:               c.Scopes,
		GroupsClaim:          c.GroupsClaim,
		RequireVerifiedEmail: c.RequireVerifiedEmail,
		MFATrust:             c.MFATrust,
		TrustIdPMFA:          c.MFATrust != sso_models.MFATrustOff,
		ButtonLabel:          c.ButtonLabel,
		Enabled:              c.Enabled,
		CreatedAt:            c.CreatedAt,
		UpdatedAt:            c.UpdatedAt,
	}
}

type ListConnectorsResponseDTO struct {
	Connectors []*ConnectorResponseDTO `json:"connectors"`
}

// CreateConnectorRequestDTO requires ClientSecret; on update an empty one keeps
// the existing secret.
type CreateConnectorRequestDTO struct {
	Name         string                  `json:"name"         binding:"required,min=1,max=100"`
	ProviderType sso_models.ProviderType `json:"providerType" binding:"required"`
	IssuerURL    string                  `json:"issuerUrl"    binding:"required,url"`
	ClientID     string                  `json:"clientId"     binding:"required"`
	ClientSecret string                  `json:"clientSecret" binding:"required"`
	Scopes       string                  `json:"scopes"`
	GroupsClaim  string                  `json:"groupsClaim"  binding:"max=100"`
	// RequireVerifiedEmail defaults to true when omitted.
	RequireVerifiedEmail *bool `json:"requireVerifiedEmail"`
	// MFATrust defaults to "off" when omitted (and trustIdpMfa is omitted too).
	MFATrust *sso_models.MFATrustMode `json:"mfaTrust" enums:"off,amr,always"`
	// TrustIdPMFA is deprecated, read only when mfaTrust is omitted: true = "amr".
	TrustIdPMFA *bool  `json:"trustIdpMfa"`
	ButtonLabel string `json:"buttonLabel" binding:"required,min=1,max=100"`
	Enabled     bool   `json:"enabled"`
	// MFACode is the step-up code, required when the caller has MFA enabled.
	MFACode *string `json:"mfaCode,omitempty"`
}

type UpdateConnectorRequestDTO struct {
	Name         string                  `json:"name"         binding:"required,min=1,max=100"`
	ProviderType sso_models.ProviderType `json:"providerType" binding:"required"`
	IssuerURL    string                  `json:"issuerUrl"    binding:"required,url"`
	ClientID     string                  `json:"clientId"     binding:"required"`
	ClientSecret string                  `json:"clientSecret"`
	Scopes       string                  `json:"scopes"`
	GroupsClaim  string                  `json:"groupsClaim"  binding:"max=100"`
	// RequireVerifiedEmail keeps the current value when omitted.
	RequireVerifiedEmail *bool `json:"requireVerifiedEmail"`
	// MFATrust keeps the current value when omitted (and trustIdpMfa is omitted too).
	MFATrust *sso_models.MFATrustMode `json:"mfaTrust" enums:"off,amr,always"`
	// TrustIdPMFA is deprecated, read only when mfaTrust is omitted: false =
	// "off"; true = "amr", or keeps a current "always".
	TrustIdPMFA *bool  `json:"trustIdpMfa"`
	ButtonLabel string `json:"buttonLabel" binding:"required,min=1,max=100"`
	Enabled     bool   `json:"enabled"`
	// MFACode is the step-up code, required when the caller has MFA enabled.
	MFACode *string `json:"mfaCode,omitempty"`
}

// PublicConnectorDTO is what the unauthenticated login page gets; AuthorizeURL
// is complete, so the frontend needs no provider-specific URL building.
type PublicConnectorDTO struct {
	ID           uuid.UUID               `json:"id"`
	Name         string                  `json:"name"`
	ProviderType sso_models.ProviderType `json:"providerType"`
	ButtonLabel  string                  `json:"buttonLabel"`
	AuthorizeURL string                  `json:"authorizeUrl"`
	// CodeVerifier is the PKCE verifier for AuthorizeURL's code_challenge: the
	// browser keeps it and sends it back with the callback, so a code caught
	// on its way back can't be redeemed elsewhere.
	CodeVerifier string `json:"codeVerifier"`
}

type ListPublicConnectorsResponseDTO struct {
	Connectors []*PublicConnectorDTO `json:"connectors"`
}

type SSOCallbackRequestDTO struct {
	State       string `json:"state"       binding:"required"`
	Code        string `json:"code"        binding:"required"`
	RedirectUri string `json:"redirectUri" binding:"required"`
	// CodeVerifier is PublicConnectorDTO.CodeVerifier. Optional for a sign-in
	// started before PKCE; the provider refuses a code issued with a challenge
	// but redeemed without it.
	CodeVerifier string `json:"codeVerifier,omitempty"`
}

type GroupMappingResponseDTO struct {
	ID          uuid.UUID `json:"id"`
	ConnectorID uuid.UUID `json:"connectorId"`
	GroupName   string    `json:"groupName"`
	// ProjectID null = global Admin mapping.
	ProjectID *uuid.UUID `json:"projectId"`
	Role      string     `json:"role"`
	CreatedAt time.Time  `json:"createdAt"`
}

type ListGroupMappingsResponseDTO struct {
	Mappings []*GroupMappingResponseDTO `json:"mappings"`
}

type CreateGroupMappingRequestDTO struct {
	GroupName string `json:"groupName" binding:"required,min=1,max=255"`
	// ProjectID omitted/null with Role "ADMIN" = grant the global Admin role
	// (root admin only).
	ProjectID *uuid.UUID `json:"projectId"`
	Role      string     `json:"role"      binding:"required"`
}
