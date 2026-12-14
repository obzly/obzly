package projects_controllers

import (
	"fmt"
	"os"
	"testing"

	users_testing "obzly/internal/features/users/testing"
)

// TestMain holds the settings for the whole run, since some of these tests stop members
// from creating projects.
func TestMain(m *testing.M) {
	release, err := users_testing.HoldSettings()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to acquire the settings lock:", err)
		os.Exit(1)
	}

	code := m.Run()
	release()
	os.Exit(code)
}
