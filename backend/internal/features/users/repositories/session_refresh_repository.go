package users_repositories

import (
	"errors"
	"time"

	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SessionRefreshRepository stores browser sessions' refresh tokens.
type SessionRefreshRepository struct{}

func (r *SessionRefreshRepository) Create(token *users_models.SessionRefreshToken) error {
	return storage.GetDb().Create(token).Error
}

// GetByHash returns nil when no token has that hash.
func (r *SessionRefreshRepository) GetByHash(tokenHash string) (*users_models.SessionRefreshToken, error) {
	var token users_models.SessionRefreshToken
	err := storage.GetDb().Where("token_hash = ?", tokenHash).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &token, nil
}

// MarkUsed consumes the token; false means it was already used or revoked,
// so two refreshes can't both rotate it.
func (r *SessionRefreshRepository) MarkUsed(id uuid.UUID, now time.Time) (bool, error) {
	result := storage.GetDb().Model(&users_models.SessionRefreshToken{}).
		Where("id = ? AND used_at IS NULL AND revoked_at IS NULL", id).
		Update("used_at", now)
	return result.RowsAffected > 0, result.Error
}

// RevokeFamily ends a browser session: every token of the family stops working.
func (r *SessionRefreshRepository) RevokeFamily(familyID uuid.UUID, now time.Time) error {
	return storage.GetDb().Model(&users_models.SessionRefreshToken{}).
		Where("family_id = ? AND revoked_at IS NULL", familyID).
		Update("revoked_at", now).Error
}

// DeleteExpired removes tokens whose family expired before cutoff, in batches.
func (r *SessionRefreshRepository) DeleteExpired(cutoff time.Time, batch int) (int64, error) {
	result := storage.GetDb().Exec(`
		DELETE FROM session_refresh_tokens WHERE id IN (
			SELECT id FROM session_refresh_tokens WHERE family_expires_at < ? LIMIT ?
		)`, cutoff, batch)
	return result.RowsAffected, result.Error
}
