package mfa_services

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"obzly/internal/cache"

	"github.com/stretchr/testify/require"
)

// Each lockout within a day lasts longer, so guessing stays at a few dozen
// codes a day; clearing the lockout also forgets the escalation.
func Test_RecordFailedAttempt_RepeatedLockoutsGrowLongerUntilCleared(t *testing.T) {
	userID := uuid.New()
	t.Cleanup(func() { _ = resetAttempts(userID) })

	lockOut := func() (int64, time.Duration) {
		t.Helper()
		for range maxFailedAttempts - 1 {
			level, _, err := recordFailedAttempt(userID)
			require.NoError(t, err)
			require.Zero(t, level)
		}
		level, window, err := recordFailedAttempt(userID)
		require.NoError(t, err)
		locked, err := isLockedOut(userID)
		require.NoError(t, err)
		require.True(t, locked)
		return level, window
	}
	// Ends the current lockout, keeping the level, like waiting it out.
	waitOut := func() {
		t.Helper()
		client := cache.GetCache()
		require.NoError(t, client.Do(t.Context(), client.B().Del().Key(attemptKey(userID)).Build()).Error())
	}

	level, window := lockOut()
	require.EqualValues(t, 1, level)
	require.Equal(t, challengeTokenTTL, window)
	waitOut()

	level, window = lockOut()
	require.EqualValues(t, 2, level)
	require.Equal(t, 30*time.Minute, window)
	waitOut()

	level, window = lockOut()
	require.EqualValues(t, 3, level)
	require.Equal(t, 2*time.Hour, window)

	require.NoError(t, resetAttempts(userID))
	locked, err := isLockedOut(userID)
	require.NoError(t, err)
	require.False(t, locked)
	level, window = lockOut()
	require.EqualValues(t, 1, level, "clearing forgets the escalation")
	require.Equal(t, challengeTokenTTL, window)
}
