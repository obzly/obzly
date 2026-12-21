package users_middleware

import (
	"errors"
	"net/http"

	mfa_services "obzly/internal/features/users/mfa/services"
	users_services "obzly/internal/features/users/services"

	"github.com/gin-gonic/gin"
)

// StepUpFrom is the step-up proof for a sensitive action: code is what the
// caller sent (mfaCode), the rest comes from the validated session.
func StepUpFrom(ctx *gin.Context, code *string) mfa_services.StepUp {
	origin := ctx.GetString(AuthOriginContextKey)
	return mfa_services.StepUp{
		Code:               code,
		SatisfiedElsewhere: SessionSatisfiesMFA(ctx),
		ControlPlane:       origin == users_services.AuthOriginControlPlane,
		Delegated:          origin == users_services.AuthOriginAccessToken,
		IssuedAt:           SessionIssuedAt(ctx),
	}
}

// WriteStepUpError answers a failed step-up check and reports whether err was
// one. mfaRequired and reauthRequired tell the UI to prompt for a code or to
// send the user to sign in again.
func WriteStepUpError(ctx *gin.Context, err error) bool {
	switch {
	case errors.Is(err, mfa_services.ErrStepUpCodeRequired):
		ctx.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "mfaRequired": true})
	case errors.Is(err, mfa_services.ErrStepUpCodeInvalid):
		ctx.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
	case errors.Is(err, mfa_services.ErrStepUpReauthRequired):
		ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "reauthRequired": true})
	case errors.Is(err, mfa_services.ErrStepUpNotAvailable):
		ctx.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
	case errors.Is(err, mfa_services.ErrTooManyAttempts):
		ctx.JSON(http.StatusTooManyRequests, gin.H{"error": err.Error()})
	default:
		return false
	}
	return true
}
