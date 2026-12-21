package mfa_services

import (
	"testing"
	"time"

	users_enums "obzly/internal/features/users/enums"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_RequireStepUp_WhenMFAEnabled_NeedsAValidCode(t *testing.T) {
	user := createTestUser(t, users_enums.UserRoleMember)
	setup, err := mfaService.Setup(user)
	require.NoError(t, err)
	reloaded, err := userRepository.GetUserByID(user.ID)
	require.NoError(t, err)
	require.NoError(t, mfaService.Enable(reloaded, codeFor(t, setup.Secret)))
	enabled, err := userRepository.GetUserByID(user.ID)
	require.NoError(t, err)

	assert.ErrorIs(t, mfaService.RequireStepUp(enabled, StepUp{}), ErrStepUpCodeRequired)
	wrong := "000000"
	assert.ErrorIs(t, mfaService.RequireStepUp(enabled, StepUp{Code: &wrong}), ErrStepUpCodeInvalid)
	// An IdP-MFA session doesn't stand in for the user's own authenticator.
	assert.ErrorIs(t,
		mfaService.RequireStepUp(enabled, StepUp{SatisfiedElsewhere: true, IssuedAt: time.Now().UTC()}),
		ErrStepUpCodeRequired)

	code := nextCodeFor(t, setup.Secret)
	assert.NoError(t, mfaService.RequireStepUp(enabled, StepUp{Code: &code}))
}

func Test_RequireStepUp_WhenIdPVerifiedMFAWithoutLocalAuthenticator_NeedsARecentSignIn(t *testing.T) {
	user := createTestUser(t, users_enums.UserRoleMember)
	now := time.Now().UTC()

	assert.NoError(t, mfaService.RequireStepUp(user,
		StepUp{SatisfiedElsewhere: true, IssuedAt: now.Add(-time.Minute)}))
	assert.ErrorIs(t, mfaService.RequireStepUp(user,
		StepUp{SatisfiedElsewhere: true, IssuedAt: now.Add(-freshSignInWindow - time.Minute)}),
		ErrStepUpReauthRequired)
	assert.ErrorIs(t, mfaService.RequireStepUp(user, StepUp{SatisfiedElsewhere: true}), ErrStepUpReauthRequired)
}

func Test_RequireStepUp_ForOtherSessions_FollowsWhereTheCheckHappens(t *testing.T) {
	user := createTestUser(t, users_enums.UserRoleMember)

	// No MFA anywhere: unchanged, nothing to check against.
	assert.NoError(t, mfaService.RequireStepUp(user, StepUp{}))
	// The control plane confirmed it before proxying.
	assert.NoError(t, mfaService.RequireStepUp(user, StepUp{ControlPlane: true, SatisfiedElsewhere: true}))
	// An access token's MCP session has nobody to ask.
	assert.ErrorIs(t, mfaService.RequireStepUp(user, StepUp{Delegated: true, SatisfiedElsewhere: true}),
		ErrStepUpNotAvailable)
}
