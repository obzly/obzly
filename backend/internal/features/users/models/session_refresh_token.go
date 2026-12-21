package users_models

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// SessionRefreshToken is one browser session's refresh token. Each refresh
// replaces it with a new one in the same family; presenting a replaced one
// again ends the family (the token was copied).
type SessionRefreshToken struct {
	ID       uuid.UUID `gorm:"column:id;primaryKey"`
	FamilyID uuid.UUID `gorm:"column:family_id"`
	UserID   uuid.UUID `gorm:"column:user_id"`
	// TokenHash is the SHA-256 of the cookie value; the value itself is never stored.
	TokenHash string `gorm:"column:token_hash"`
	// SignedInAt is the family's sign-in; access tokens carry it as auth_time.
	SignedInAt time.Time `gorm:"column:signed_in_at"`
	// Claims are the sign-in's extra access-token claims (how MFA was satisfied).
	Claims          SessionClaims `gorm:"column:claims;type:jsonb"`
	FamilyExpiresAt time.Time     `gorm:"column:family_expires_at"`
	UsedAt          *time.Time    `gorm:"column:used_at"`
	RevokedAt       *time.Time    `gorm:"column:revoked_at"`
	CreatedAt       time.Time     `gorm:"column:created_at"`
}

func (SessionRefreshToken) TableName() string {
	return "session_refresh_tokens"
}

// SessionClaims is a JSON object column.
type SessionClaims map[string]any

func (c SessionClaims) Value() (driver.Value, error) {
	if c == nil {
		c = SessionClaims{}
	}
	encoded, err := json.Marshal(c)
	return string(encoded), err
}

func (c *SessionClaims) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*c = SessionClaims{}
		return nil
	case []byte:
		return json.Unmarshal(v, c)
	case string:
		return json.Unmarshal([]byte(v), c)
	}
	return fmt.Errorf("unexpected session claims type %T", value)
}
