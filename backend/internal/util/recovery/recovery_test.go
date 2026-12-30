package recovery_test

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"obzly/internal/util/recovery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_Error_WhenWorkPanics_ReturnsAnErrorAndLogsTheStack(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	empty := []int{}

	err := recovery.Error(log, "savings", func() error { return errors.New("item " + string(rune(empty[len(empty)-1]))) })

	require.ErrorIs(t, err, recovery.ErrPanicked)
	require.ErrorContains(t, err, "index out of range [-1]")
	assert.Contains(t, out.String(), "task=savings")
	assert.Contains(t, out.String(), "recovery_test.go")

	failed := errors.New("no database")
	assert.Equal(t, failed, recovery.Error(log, "savings", func() error { return failed }))
	assert.NoError(t, recovery.Error(log, "savings", func() error { return nil }))
}

func Test_Log_WhenWorkPanicsWithAValue_LogsItsTypeOnly(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))

	func() {
		defer recovery.Log(log, "upload")
		panic("pat@example.com")
	}()

	assert.Contains(t, out.String(), "panic=string")
	assert.NotContains(t, out.String(), "pat@example.com")
}
