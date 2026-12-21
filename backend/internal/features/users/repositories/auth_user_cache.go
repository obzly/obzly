package users_repositories

import (
	"sync"
	"sync/atomic"
	"time"

	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
)

// authUserCacheTTL bounds how long another replica can act on a stale account
// (a deactivation, role change or "sign out everywhere" made elsewhere). Writes
// through UserRepository drop the entry at once on the replica that made them.
var authUserCacheTTL = 5 * time.Second

// authUserCacheMax keeps memory bounded on a deployment with many users; the
// cache is dropped whole when it fills, which only costs reloads.
const authUserCacheMax = 50_000

type cachedAuthUser struct {
	user     users_models.User
	loadedAt time.Time
}

var (
	authUsers     sync.Map // uuid.UUID -> cachedAuthUser
	authUserCount atomic.Int64
	// authUserEpoch moves on every invalidation, so a read that raced a write
	// never stores what it read before the write.
	authUserEpoch atomic.Uint64
)

// GetUserByIDForAuth is GetUserByIDWithoutPlan for the per-request session
// check, served from a short in-process cache. It returns a copy the caller
// may change.
func (r *UserRepository) GetUserByIDForAuth(userID uuid.UUID) (*users_models.User, error) {
	now := time.Now().UTC()
	if value, ok := authUsers.Load(userID); ok {
		if entry, ok := value.(cachedAuthUser); ok && now.Sub(entry.loadedAt) < authUserCacheTTL {
			user := entry.user
			return &user, nil
		}
	}

	epoch := authUserEpoch.Load()
	user, err := r.GetUserByIDWithoutPlan(userID)
	if err != nil {
		return nil, err
	}
	if authUserCacheTTL > 0 && authUserEpoch.Load() == epoch {
		if authUserCount.Add(1) > authUserCacheMax {
			forgetAllCachedUsers()
		}
		authUsers.Store(userID, cachedAuthUser{user: *user, loadedAt: now})
	}
	copied := *user
	return &copied, nil
}

// ForgetCachedUser drops userID from the session check's cache, for a write
// made outside UserRepository (tests, raw SQL).
func ForgetCachedUser(userID uuid.UUID) {
	forgetCachedUser(userID)
}

// SetAuthUserCacheTTLForTests changes the cache's lifetime; 0 turns it off.
func SetAuthUserCacheTTLForTests(ttl time.Duration) (restore func()) {
	previous := authUserCacheTTL
	authUserCacheTTL = ttl
	forgetAllCachedUsers()
	return func() {
		authUserCacheTTL = previous
		forgetAllCachedUsers()
	}
}

func forgetCachedUser(userID uuid.UUID) {
	authUserEpoch.Add(1)
	authUsers.Delete(userID)
}

func forgetAllCachedUsers() {
	authUserEpoch.Add(1)
	authUsers.Clear()
	authUserCount.Store(0)
}
