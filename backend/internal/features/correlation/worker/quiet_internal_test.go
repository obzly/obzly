package correlation_worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_QuietPeriod_WhenTheIntervalIsKnown_WaitsForTwoRunsWithinBounds(t *testing.T) {
	for interval, want := range map[string]time.Duration{
		"":                     15 * time.Minute,
		"often":                15 * time.Minute,
		"-60":                  15 * time.Minute,
		"0":                    15 * time.Minute,
		"60":                   15 * time.Minute,
		"300":                  15 * time.Minute,
		"600":                  25 * time.Minute,
		"1800":                 65 * time.Minute,
		"86400":                6 * time.Hour,
		"9223372036854775807":  6 * time.Hour,
		"99999999999999999999": 15 * time.Minute,
	} {
		require.Equal(t, want, quietPeriod(interval), "interval %q", interval)
	}
}

func Test_LateWindowStart_WhenTheProjectIsNewOrStale_ReadsNothingBeforeTheColdStart(t *testing.T) {
	now := time.Now().UTC()
	require.Equal(t, time.Time{}, lateWindowStart(time.Time{}, now), "never scanned: nothing")
	require.Equal(t, now.Add(-16*time.Minute), lateWindowStart(now.Add(-time.Minute), now))
	almostStale := now.Add(-maxColdStartLookback + time.Minute)
	require.Equal(t, now.Add(-maxColdStartLookback), lateWindowStart(almostStale, now))
	stale := now.Add(-48 * time.Hour)
	require.False(t, lateWindowStart(stale, now).Before(stale), "scanned as a cold start: nothing")
}
