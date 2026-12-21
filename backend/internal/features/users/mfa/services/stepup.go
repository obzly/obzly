package mfa_services

import (
	"errors"
	"strings"
	"time"

	users_models "obzly/internal/features/users/models"
)

// StepUp is the proof a sensitive action needs from its caller: the code they
// typed and how their session was authenticated (users_middleware.StepUpFrom).
type StepUp struct {
	Code *string
	// SatisfiedElsewhere: an SSO provider or the control plane verified MFA for
	// this session.
	SatisfiedElsewhere bool
	// ControlPlane: a Site session exchanged from a control plane, which checks
	// step-up itself before proxying (control_plane_services.ProxyStepUpRequired).
	ControlPlane bool
	// Delegated: a session minted for one MCP call from an access token, with
	// nobody to prompt.
	Delegated bool
	IssuedAt  time.Time
}

// Shared by every sensitive action, so callers map them the same way.
var (
	ErrStepUpCodeRequired = errors.New("MFA code required to confirm this action")
	ErrStepUpCodeInvalid  = errors.New("invalid MFA code")
	// ErrStepUpReauthRequired: an IdP-MFA session with no local authenticator
	// proves itself only by being recent.
	ErrStepUpReauthRequired = errors.New(
		"sign out and sign in again to confirm this action (it needs a sign-in from the last 10 minutes)",
	)
	ErrStepUpNotAvailable = errors.New("this action needs a signed-in session, not an access token")
)

// RequireStepUp is the step-up check for sensitive actions: a stolen session
// alone must not be enough. Users with an authenticator type a code; sessions
// whose MFA an identity provider verified must be fresh; accounts with neither
// keep working as before.
func (s *Service) RequireStepUp(user *users_models.User, proof StepUp) error {
	switch {
	case proof.ControlPlane:
		return nil
	case proof.Delegated:
		return ErrStepUpNotAvailable
	case user.MFAEnabled:
		return s.verifyStepUpCode(user, proof.Code)
	case proof.SatisfiedElsewhere:
		if proof.IssuedAt.IsZero() || time.Now().UTC().Sub(proof.IssuedAt) > freshSignInWindow {
			return ErrStepUpReauthRequired
		}
		return nil
	default:
		return nil
	}
}

// IsStepUpError reports whether err came from RequireStepUp's checks.
func IsStepUpError(err error) bool {
	return errors.Is(err, ErrStepUpCodeRequired) || errors.Is(err, ErrStepUpCodeInvalid) ||
		errors.Is(err, ErrStepUpReauthRequired) || errors.Is(err, ErrStepUpNotAvailable) ||
		errors.Is(err, ErrTooManyAttempts)
}

func (s *Service) verifyStepUpCode(user *users_models.User, code *string) error {
	if code == nil || strings.TrimSpace(*code) == "" {
		return ErrStepUpCodeRequired
	}
	if err := s.VerifyCurrentUserCode(user, strings.TrimSpace(*code)); err != nil {
		if errors.Is(err, ErrTooManyAttempts) {
			return err
		}
		return ErrStepUpCodeInvalid
	}
	return nil
}
