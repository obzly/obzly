package users_repositories

import (
	"fmt"

	"github.com/golang-jwt/jwt/v5"
)

// SecretKeyRepository encrypts stored secrets, signs sessions and MACs
// states with the master key ring (master_keys.go).
type SecretKeyRepository struct{}

// Encrypt/Decrypt (AES-256-GCM) are for secrets that must be recovered in
// plaintext, like OIDC client secrets and TOTP seeds, which can't be hashed.
func (r *SecretKeyRepository) Encrypt(plaintext string) (string, error) {
	return defaultMasterKeys.encrypt(plaintext)
}

func (r *SecretKeyRepository) Decrypt(encoded string) (string, error) {
	return defaultMasterKeys.decrypt(encoded)
}

// SignJWT signs claims (HS256) with the active key for purpose.
func (r *SecretKeyRepository) SignJWT(purpose string, claims jwt.Claims) (string, error) {
	kid, key, err := r.JWTSigningKey(purpose)
	if err != nil {
		return "", fmt.Errorf("failed to get the signing key: %w", err)
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	return token.SignedString(key)
}

// JWTSigningKey is the active key for purpose and the kid that names it (""
// for the legacy key). Tests use it to sign tokens SignJWT wouldn't.
func (r *SecretKeyRepository) JWTSigningKey(purpose string) (string, []byte, error) {
	return defaultMasterKeys.jwtSigningKey(purpose)
}

// JWTKeyFunc verifies tokens signed by any key still in the ring, so
// sessions survive a rotation until that key is retired.
func (r *SecretKeyRepository) JWTKeyFunc(purpose string) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		return defaultMasterKeys.jwtVerifyingKey(purpose, token)
	}
}

// MACKey is the active key's HMAC key for purpose.
func (r *SecretKeyRepository) MACKey(purpose string) ([]byte, error) {
	keys, err := defaultMasterKeys.macKeys(purpose)
	if err != nil {
		return nil, err
	}
	return keys[0], nil
}

// MACKeys are every available key's HMAC key for purpose, active first, so
// a MAC made before a rotation still verifies.
func (r *SecretKeyRepository) MACKeys(purpose string) ([][]byte, error) {
	return defaultMasterKeys.macKeys(purpose)
}
