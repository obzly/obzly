package rum_core_test

import (
	"fmt"
	"testing"

	rum_core "obzly/internal/features/rum/core"

	"github.com/stretchr/testify/assert"
)

func Test_Sampled_KeepsAboutThePercentAndAlwaysTheSameSessions(t *testing.T) {
	const sessions = 20_000
	kept := 0
	for i := range sessions {
		sid := fmt.Sprintf("%032x", i*7919)
		assert.True(t, rum_core.Sampled(sid, 100))
		if rum_core.Sampled(sid, 10) {
			kept++
			assert.True(t, rum_core.Sampled(sid, 50), "a session kept at 10% is kept at 50%")
		}
	}
	assert.InDelta(t, sessions/10, kept, sessions/100)
}

// The browser script must make the same choice: fnv1a32 of this id is
// 2261798325, so its bucket is 8325 of 10,000.
func Test_Sampled_KnownSession_MatchesTheScript(t *testing.T) {
	const sid = "0123456789abcdef0123456789abcdef"
	assert.False(t, rum_core.Sampled(sid, 83))
	assert.True(t, rum_core.Sampled(sid, 84))
}
