package users_services

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/cache"
)

// revokedTokenKeyPrefix namespaces the deny-list of individually revoked tokens
// (by jti). A password change ends every session; this ends one (SignOut).
const revokedTokenKeyPrefix = "revoked_token:"

const (
	// revocationCheckTimeout is short: every signed-in request waits on it.
	revocationCheckTimeout = time.Second
	// notRevokedFresh: a jti found not revoked isn't asked about again for this
	// long. A sign-out on another replica takes effect within it; on this replica
	// at once (locallyRevoked).
	notRevokedFresh = 5 * time.Second
	// notRevokedStale: while Valkey is unreachable a jti seen not revoked this
	// recently still passes, so a Valkey blip doesn't sign everyone out.
	notRevokedStale = time.Minute
	// revocationCacheMax bounds both maps; they are dropped whole when full.
	revocationCacheMax = 100_000
)

// checkTokenRevoked is isTokenRevoked, replaceable in tests.
var checkTokenRevoked = isTokenRevoked

var (
	notRevokedAt     sync.Map // jti -> time.Time of the last "not revoked" answer
	notRevokedCount  atomic.Int64
	locallyRevoked   sync.Map // jti -> time.Time the token expires
	locallyRevokedNo atomic.Int64
)

// revokeToken keeps jti for the token's remaining lifetime, so the deny-list
// expires on its own. ttl <= 0 is a no-op.
func revokeToken(jti string, ttl time.Duration) error {
	if jti == "" || ttl <= 0 {
		return nil
	}

	rememberLocallyRevoked(jti, time.Now().UTC().Add(ttl))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Set().Key(revokedTokenKeyPrefix+jti).Value("1").Ex(ttl).Build())
	if result.Error() != nil {
		return fmt.Errorf("failed to revoke token: %w", result.Error())
	}
	return nil
}

// isTokenRevoked reports whether jti is on the deny-list; an empty jti can't be.
// Answers are cached briefly, and the Valkey call goes through the shared
// breaker with a short timeout so an outage costs no request more than that.
func isTokenRevoked(jti string) (bool, error) {
	if jti == "" {
		return false, nil
	}
	now := time.Now().UTC()
	if expires, ok := locallyRevoked.Load(jti); ok {
		if at, _ := expires.(time.Time); now.Before(at) {
			return true, nil
		}
		locallyRevoked.Delete(jti)
	}
	var lastNotRevoked time.Time
	if value, ok := notRevokedAt.Load(jti); ok {
		lastNotRevoked, _ = value.(time.Time)
		if now.Sub(lastNotRevoked) < notRevokedFresh {
			return false, nil
		}
	}

	breaker := cache.GetBreaker()
	staleOK := !lastNotRevoked.IsZero() && now.Sub(lastNotRevoked) < notRevokedStale
	if !breaker.Available() {
		if staleOK {
			return false, nil
		}
		return false, fmt.Errorf("failed to check token revocation: %w", cache.ErrUnavailable)
	}

	ctx, cancel := context.WithTimeout(context.Background(), revocationCheckTimeout)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Exists().Key(revokedTokenKeyPrefix+jti).Build())
	if err := breaker.Observe(result.Error()); err != nil {
		if staleOK {
			return false, nil
		}
		return false, fmt.Errorf("failed to check token revocation: %w", err)
	}

	count, err := result.AsInt64()
	if err != nil {
		return false, fmt.Errorf("failed to parse token revocation check: %w", err)
	}
	if count > 0 {
		return true, nil
	}
	if notRevokedCount.Add(1) > revocationCacheMax {
		notRevokedAt.Clear()
		notRevokedCount.Store(0)
	}
	notRevokedAt.Store(jti, now)
	return false, nil
}

func rememberLocallyRevoked(jti string, expires time.Time) {
	notRevokedAt.Delete(jti)
	if locallyRevokedNo.Add(1) > revocationCacheMax {
		locallyRevoked.Clear()
		locallyRevokedNo.Store(0)
	}
	locallyRevoked.Store(jti, expires)
}
