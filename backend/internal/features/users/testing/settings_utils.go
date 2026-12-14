package users_testing

import (
	"sync/atomic"

	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	test_utils "obzly/internal/util/testing"
)

const settingsLock = "users-settings"

// settingsHeld: this process holds settingsLock (HoldSettings), so its own changes
// don't wait for it.
var settingsHeld atomic.Bool

func EnableMemberInvitations() {
	updateUsersSetting("is_allow_member_invitations", true)
}

func DisableMemberInvitations() {
	updateUsersSetting("is_allow_member_invitations", false)
}

func EnableExternalRegistrations() {
	updateUsersSetting("is_allow_external_registrations", true)
}

func DisableExternalRegistrations() {
	updateUsersSetting("is_allow_external_registrations", false)
}

func EnableMemberProjectCreation() {
	updateUsersSetting("is_member_allowed_to_create_projects", true)
}

func DisableMemberProjectCreation() {
	updateUsersSetting("is_member_allowed_to_create_projects", false)
}

func ResetSettingsToDefaults() {
	changeSettings(func(settings *users_models.UsersSettings) {
		settings.IsAllowExternalRegistrations = true
		settings.IsAllowMemberInvitations = true
		settings.IsMemberAllowedToCreateProjects = true
		settings.DefaultThemeMode = users_models.DefaultThemeMode
		settings.DefaultLightTheme = users_models.DefaultLightTheme
		settings.DefaultDarkTheme = users_models.DefaultDarkTheme
		settings.IsUserThemeChoiceAllowed = true
	})
}

// HoldSettings keeps other test packages from changing the settings until release. For
// the TestMain of a package whose tests switch one off: the settings are one row in the
// one test database, and every helper that creates a project resets them.
func HoldSettings() (release func(), err error) {
	releaseLock, err := test_utils.AcquireExclusiveGlobal(settingsLock)
	if err != nil {
		return nil, err
	}
	settingsHeld.Store(true)
	return func() {
		settingsHeld.Store(false)
		releaseLock()
	}, nil
}

func updateUsersSetting(column string, value bool) {
	changeSettings(func(settings *users_models.UsersSettings) {
		switch column {
		case "is_allow_member_invitations":
			settings.IsAllowMemberInvitations = value
		case "is_allow_external_registrations":
			settings.IsAllowExternalRegistrations = value
		case "is_member_allowed_to_create_projects":
			settings.IsMemberAllowedToCreateProjects = value
		}
	})
}

// changeSettings waits for a package that holds the settings, but only when there is
// something to change: most callers reset settings that already are the defaults.
func changeSettings(change func(settings *users_models.UsersSettings)) {
	repository := &users_repositories.UsersSettingsRepository{}
	settings, err := repository.GetSettings()
	if err != nil {
		panic(err)
	}
	wanted := *settings
	change(&wanted)
	if wanted == *settings {
		return
	}

	update := func() error {
		current, err := repository.GetSettings()
		if err != nil {
			return err
		}
		change(current)
		return repository.UpdateSettings(current)
	}
	if settingsHeld.Load() {
		err = update()
	} else {
		err = test_utils.RunExclusiveGlobal(settingsLock, update)
	}
	if err != nil {
		panic(err)
	}
}
