package api_keys

import (
	"github.com/google/uuid"
)

type CreateApiKeyRequestDTO struct {
	Name string `json:"name" binding:"required,min=1,max=100"`
	// Scopes beyond ingest, which every key has: "cloud", "read" or none.
	Scopes []string `json:"scopes,omitempty"`
	// MFACode is the step-up code, required when the caller has MFA enabled.
	MFACode *string `json:"mfaCode,omitempty"`
}

type VerifyApiKeyRequestDTO struct {
	Token string `json:"token" binding:"required"`
}

type VerifyApiKeyResponseDTO struct {
	IsValid  bool      `json:"isValid"`
	ApiKeyID uuid.UUID `json:"apiKeyId,omitempty"`
	Scopes   []string  `json:"scopes,omitempty"`
}

type GetApiKeysResponseDTO struct {
	ApiKeys []*ApiKey `json:"apiKeys"`
}

type UpdateApiKeyRequestDTO struct {
	Name   *string       `json:"name,omitempty"   binding:"omitempty,min=1,max=100"`
	Status *ApiKeyStatus `json:"status,omitempty"`
	// Scopes replaces the key's scopes when set; ingest always stays.
	Scopes *[]string `json:"scopes,omitempty"`
	// MFACode is the step-up code for a status or scope change, required when
	// the caller has MFA enabled.
	MFACode *string `json:"mfaCode,omitempty"`
}

// DeleteApiKeyRequestDTO is the optional DELETE body; MFACode is required only
// when the user has MFA enabled.
type DeleteApiKeyRequestDTO struct {
	MFACode *string `json:"mfaCode,omitempty"`
}

type BulkDeleteApiKeysRequestDTO struct {
	ApiKeyIDs []uuid.UUID `json:"apiKeyIds"         binding:"required,min=1"`
	MFACode   *string     `json:"mfaCode,omitempty"`
}

type BulkDeleteApiKeysResponseDTO struct {
	DeletedCount int `json:"deletedCount"`
}

type ValidateTokenRequest struct {
	Token     string    `json:"token"`
	ProjectID uuid.UUID `json:"projectId"`
}

type ValidateTokenResponse struct {
	IsValid   bool      `json:"isValid"`
	ApiKeyID  uuid.UUID `json:"apiKeyId,omitempty"`
	ProjectID uuid.UUID `json:"projectId,omitempty"`
	Scopes    Scopes    `json:"scopes,omitempty"`
}

type CachedApiKey struct {
	ID        uuid.UUID    `json:"id"`
	ProjectID uuid.UUID    `json:"projectId"`
	Status    ApiKeyStatus `json:"status"`
	// Scopes is empty only on an entry cached before scopes existed.
	Scopes Scopes `json:"scopes,omitempty"`
}

func (r *ValidateTokenResponse) HasScope(scope string) bool {
	return r != nil && r.IsValid && r.Scopes.Has(scope)
}
