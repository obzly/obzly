package users_models

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func Test_SSOSignInTooOld_OnlyForAccountsWithoutAnotherSignIn(t *testing.T) {
	now := time.Now().UTC()
	old := now.Add(-31 * 24 * time.Hour)
	recent := now.Add(-29 * 24 * time.Hour)
	maxAge := 30 * 24 * time.Hour
	password := "hash"
	githubID := "1234"

	assert.True(t, (&User{LastSSOLoginAt: &old}).SSOSignInTooOld(now, maxAge))
	assert.False(t, (&User{LastSSOLoginAt: &recent}).SSOSignInTooOld(now, maxAge))
	assert.False(t, (&User{LastSSOLoginAt: &old}).SSOSignInTooOld(now, 0), "0 is off")
	assert.False(t, (&User{}).SSOSignInTooOld(now, maxAge), "never signed in through SSO")
	assert.False(t, (&User{LastSSOLoginAt: &old, HashedPassword: &password}).SSOSignInTooOld(now, maxAge))
	assert.False(t, (&User{LastSSOLoginAt: &old, GitHubOAuthID: &githubID}).SSOSignInTooOld(now, maxAge))
}
