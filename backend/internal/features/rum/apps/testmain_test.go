package rum_apps

import (
	"os"
	"testing"

	logs_testsupport "obzly/internal/features/logs/testsupport"
	spans_testsupport "obzly/internal/features/spans/testsupport"
)

func TestMain(m *testing.M) {
	// Deleting a project deletes its stored data.
	logs_testsupport.SetupRepository()
	spans_testsupport.SetupRepository()
	os.Exit(m.Run())
}
