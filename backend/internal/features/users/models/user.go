package users_models

import (
	users_enums "obzly/internal/features/users/enums"
	"time"

	"github.com/google/uuid"
)

type User struct {
	ID                   uuid.UUID              `json:"id"`
	Email                string                 `json:"email"`
	Name                 string                 `json:"name"`
	HashedPassword       *string                `json:"-"                gorm:"column:hashed_password"`
	PasswordCreationTime time.Time              `json:"-"                gorm:"column:password_creation_time"`
	Role                 users_enums.UserRole   `json:"role"`
	PlanID               *uuid.UUID             `json:"planId,omitempty" gorm:"column:plan_id"`
	Plan                 *UserPlan              `json:"plan"`
	Status               users_enums.UserStatus `json:"status"`
	GitHubOAuthID        *string                `json:"-"                gorm:"column:github_oauth_id"`
	GoogleOAuthID        *string                `json:"-"                gorm:"column:google_oauth_id"`
	CreatedAt            time.Time              `json:"createdAt"`
	// LastLoginAt: the last sign-in that issued a session (any method,
	// including a control-plane token exchange). LastActiveAt: the last
	// authenticated request, written at most every activityWriteInterval.
	LastLoginAt  *time.Time `json:"lastLoginAt,omitempty"  gorm:"column:last_login_at"`
	LastActiveAt *time.Time `json:"lastActiveAt,omitempty" gorm:"column:last_active_at"`
	// LastSSOLoginAt: the last sign-in through an SSO connector; see
	// SSOSignInTooOld.
	LastSSOLoginAt *time.Time `json:"-" gorm:"column:last_sso_login_at"`

	// MFASecretEncrypted is written when setup starts, before MFAEnabled.
	// MFALastUsedStep is the anti-replay guard (last consumed TOTP step).
	MFASecretEncrypted *string `json:"-"          gorm:"column:mfa_secret_encrypted"`
	MFAEnabled         bool    `json:"mfaEnabled" gorm:"column:mfa_enabled"`
	MFALastUsedStep    int64   `json:"-"          gorm:"column:mfa_last_used_step"`

	// IsRootAdmin marks the bootstrap admin by flag, not email, so ADMIN_EMAIL can
	// change its login without breaking root-only checks.
	IsRootAdmin bool `json:"-" gorm:"column:is_root_admin"`

	// SSOAdminConnectorID is set when the ADMIN role was granted by an SSO
	// group mapping; only such admins are demoted by a later sync.
	SSOAdminConnectorID *uuid.UUID `json:"-" gorm:"column:sso_admin_connector_id"`

	// CentralAdmin is true when ADMIN came from a control-plane assertion; only such
	// admins are demoted by a later exchange.
	CentralAdmin bool `json:"-" gorm:"column:central_admin"`

	// InviteTokenHash/InviteTokenExpiresAt gate SignUp for an INVITED user; cleared once used.
	InviteTokenHash      *string    `json:"-" gorm:"column:invite_token_hash"`
	InviteTokenExpiresAt *time.Time `json:"-" gorm:"column:invite_token_expires_at"`

	// BootstrapTokenHash gates the root admin's one-time set-password call; cleared once used.
	BootstrapTokenHash *string `json:"-" gorm:"column:bootstrap_token_hash"`
	// BootstrapTokenExpiresAt: nil on an install set up before tokens expired.
	BootstrapTokenExpiresAt *time.Time `json:"-" gorm:"column:bootstrap_token_expires_at"`

	// SCIMOrgID is the organization whose SCIM created the account - the
	// only one that may deactivate it.
	SCIMOrgID *uuid.UUID `json:"-" gorm:"column:scim_org_id"`

	// EmailVerified: someone other than the account vouched for the email (an
	// admin's invite, SCIM, a trusted SSO/OAuth sign-in, a control plane that
	// says so); false after sign-up or a self-service email change. A control
	// plane sends it to Sites, which match a local account by email only when true.
	EmailVerified bool `json:"-" gorm:"column:email_verified"`

	// DeactivatedBy is DeactivatedByAdmin or DeactivatedBySCIM while INACTIVE.
	DeactivatedBy *string `json:"-" gorm:"column:deactivated_by"`

	// UIPreferences is NULL until the user first saves a preference.
	UIPreferences *UIPreferences `json:"-" gorm:"column:ui_preferences;type:jsonb"`

	// SessionsValidAfter: sessions signed in before it are refused ("sign out
	// everywhere", an email change).
	SessionsValidAfter *time.Time `json:"-" gorm:"column:sessions_valid_after"`
}

const (
	DeactivatedByAdmin = "admin"
	DeactivatedBySCIM  = "scim"
)

func (User) TableName() string {
	return "users"
}

func (u *User) CanInviteUsers(settings *UsersSettings) bool {
	if u.Role == users_enums.UserRoleAdmin {
		return true
	}

	return u.Role == users_enums.UserRoleMember && settings.IsAllowMemberInvitations
}

func (u *User) CanManageUsers() bool {
	return u.Role == users_enums.UserRoleAdmin
}

func (u *User) CanUpdateSettings() bool {
	return u.Role == users_enums.UserRoleAdmin
}

func (u *User) CanCreateProjects(settings *UsersSettings) bool {
	if u.Role == users_enums.UserRoleAdmin {
		return true
	}
	return u.Role == users_enums.UserRoleMember && settings.IsMemberAllowedToCreateProjects
}

func (u *User) IsActiveUser() bool {
	return u.Status == users_enums.UserStatusActive
}

func (u *User) HasPassword() bool {
	return u.HashedPassword != nil && *u.HashedPassword != ""
}

// SessionSignedOut reports whether a session that signed in at signedInAt
// (whole seconds, as in a token) was ended by SessionsValidAfter.
func (u *User) SessionSignedOut(signedInAt time.Time) bool {
	if u.SessionsValidAfter == nil {
		return false
	}
	return signedInAt.Before(u.SessionsValidAfter.Truncate(time.Second))
}

func (u *User) HasMFASecret() bool {
	return u.MFASecretEncrypted != nil && *u.MFASecretEncrypted != ""
}

// SSOSignInTooOld reports whether an account that can sign in only through
// SSO last did so more than maxAge ago (0 turns the rule off). Its access
// tokens then stop working: removal at the identity provider must end them.
func (u *User) SSOSignInTooOld(now time.Time, maxAge time.Duration) bool {
	if maxAge <= 0 || u.LastSSOLoginAt == nil || u.HasPassword() || u.GitHubOAuthID != nil || u.GoogleOAuthID != nil {
		return false
	}
	return now.Sub(*u.LastSSOLoginAt) > maxAge
}
