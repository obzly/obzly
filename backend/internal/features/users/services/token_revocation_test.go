package users_services

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"obzly/internal/cache"
)

// A sign-out takes effect at once on the replica that handled it, though the
// token's "not revoked" answer is cached.
func Test_IsTokenRevoked_AfterASignOutOnThisReplica_IsRevokedAtOnce(t *testing.T) {
	jti := uuid.NewString()
	revoked, err := isTokenRevoked(jti)
	require.NoError(t, err)
	require.False(t, revoked)

	require.NoError(t, revokeToken(jti, time.Minute))

	revoked, err = isTokenRevoked(jti)
	require.NoError(t, err)
	require.True(t, revoked)
}

// While Valkey is unreachable a token checked within the last minute still
// passes (no mass sign-out on a blip); one never checked can't be vouched for.
func Test_IsTokenRevoked_WhileValkeyIsUnreachable_TrustsOnlyARecentAnswer(t *testing.T) {
	seen, unseen := uuid.NewString(), uuid.NewString()
	_, err := isTokenRevoked(seen)
	require.NoError(t, err)
	// Past the fresh window, so the check would ask Valkey again.
	notRevokedAt.Store(seen, time.Now().UTC().Add(-notRevokedFresh-time.Second))

	restore := cache.GetBreaker().HoldOpen()
	t.Cleanup(restore)

	revoked, err := isTokenRevoked(seen)
	require.NoError(t, err)
	require.False(t, revoked)

	_, err = isTokenRevoked(unseen)
	require.ErrorIs(t, err, cache.ErrUnavailable)

	notRevokedAt.Store(seen, time.Now().UTC().Add(-notRevokedStale-time.Second))
	_, err = isTokenRevoked(seen)
	require.ErrorIs(t, err, cache.ErrUnavailable)
}
