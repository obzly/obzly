package users_services

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
)

// A bootstrap token printed to a log long ago no longer claims the instance.
func Test_SetRootAdminPassword_WithAnExpiredBootstrapToken_Refuses(t *testing.T) {
	admin := rootAdminWithoutPassword(t)
	setBootstrapToken(t, admin, hashBootstrapToken("expired-token"), time.Now().UTC().Add(-time.Minute))

	err := GetUserService().SetRootAdminPassword("adminpassword123", "expired-token")

	require.ErrorIs(t, err, errBootstrapTokenInvalid)
}

// Installs from before bootstrap tokens (no hash) can't be claimed without one;
// a restart gives them a token.
func Test_SetRootAdminPassword_WhenNoBootstrapTokenWasEverSet_RefusesUntilARestartIssuesOne(t *testing.T) {
	admin := rootAdminWithoutPassword(t)
	require.NoError(t, storage.GetDb().Model(&users_models.User{}).Where("id = ?", admin.ID).
		Updates(map[string]any{"bootstrap_token_hash": nil, "bootstrap_token_expires_at": nil}).Error)

	require.ErrorIs(t, GetUserService().SetRootAdminPassword("adminpassword123", ""), errBootstrapTokenInvalid)
	require.ErrorIs(t, GetUserService().SetRootAdminPassword("adminpassword123", "anything"), errBootstrapTokenInvalid)

	require.NoError(t, GetUserService().CreateInitialAdmin())
	reloaded, err := GetUserService().userRepository.GetRootAdmin()
	require.NoError(t, err)
	require.NotNil(t, reloaded.BootstrapTokenHash)
	require.NotNil(t, reloaded.BootstrapTokenExpiresAt)
	require.WithinDuration(t, time.Now().UTC().Add(bootstrapTokenTTL), *reloaded.BootstrapTokenExpiresAt, time.Minute)
}

// A restart renews only an expired token: a token still valid stays the one in the log.
func Test_CreateInitialAdmin_RenewsOnlyAnExpiredBootstrapToken(t *testing.T) {
	admin := rootAdminWithoutPassword(t)
	validUntil := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	setBootstrapToken(t, admin, hashBootstrapToken("current-token"), validUntil)

	require.NoError(t, GetUserService().CreateInitialAdmin())
	reloaded, err := GetUserService().userRepository.GetRootAdmin()
	require.NoError(t, err)
	require.Equal(t, hashBootstrapToken("current-token"), *reloaded.BootstrapTokenHash)

	setBootstrapToken(t, admin, hashBootstrapToken("current-token"), time.Now().UTC().Add(-time.Second))
	require.NoError(t, GetUserService().CreateInitialAdmin())
	reloaded, err = GetUserService().userRepository.GetRootAdmin()
	require.NoError(t, err)
	require.NotEqual(t, hashBootstrapToken("current-token"), *reloaded.BootstrapTokenHash)
	require.True(t, reloaded.BootstrapTokenExpiresAt.After(time.Now().UTC()))
}

func setBootstrapToken(t *testing.T, admin *users_models.User, hash string, expiresAt time.Time) {
	t.Helper()
	require.NoError(t, storage.GetDb().Model(&users_models.User{}).Where("id = ?", admin.ID).
		Updates(map[string]any{"bootstrap_token_hash": hash, "bootstrap_token_expires_at": expiresAt}).Error)
}
