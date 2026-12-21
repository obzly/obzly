package users_services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"obzly/internal/cache"

	"github.com/valkey-io/valkey-go"
)

// ErrLoginRateLimited is returned when the account or the caller's IP has too
// many recent failed sign-ins.
var ErrLoginRateLimited = errors.New("too many failed sign-in attempts - please wait a while and try again")

const (
	// maxFailedLoginAttempts is per key (one email from one IP, a session's
	// password checks, a control-plane subject): loose for typos, tight for guessing.
	maxFailedLoginAttempts = 10
	// maxFailedLoginsPerIP stops one source spraying many accounts, with room for
	// an office behind one NAT.
	maxFailedLoginsPerIP = 50
	// emailSlowdownAfter failures for one email from anywhere delay its sign-ins
	// by emailSlowdownDelay instead of locking them: a lock there would let
	// anyone lock the owner out.
	emailSlowdownAfter = 50
	emailSlowdownDelay = 2 * time.Second
	loginLockoutWindow = 15 * time.Minute

	loginAttemptKeyPrefix = "login_attempts:"
)

type failureKey struct {
	name  string
	limit int
}

// signInKeys are the counters one password sign-in touches.
type signInKeys struct {
	pair  string
	ip    string
	email string
}

func signInFailureKeys(normalizedEmail, clientIP string) signInKeys {
	keys := signInKeys{email: "email:" + normalizedEmail}
	if clientIP != "" {
		keys.pair = "email-ip:" + normalizedEmail + "|" + clientIP
		keys.ip = "ip:" + clientIP
	} else {
		keys.pair = "email-ip:" + normalizedEmail + "|"
	}
	return keys
}

// locking are the counters that refuse a sign-in once over their limit.
func (k signInKeys) locking() []failureKey {
	keys := []failureKey{{name: k.pair, limit: maxFailedLoginAttempts}}
	if k.ip != "" {
		keys = append(keys, failureKey{name: k.ip, limit: maxFailedLoginsPerIP})
	}
	return keys
}

// ClearSignInLockouts clears the email-wide sign-in counter (an admin's
// "clear sign-in lockouts").
func ClearSignInLockouts(email string) error {
	return resetLoginFailures("email:" + strings.ToLower(strings.TrimSpace(email)))
}

// Atomic INCR plus conditional EXPIRE: separate calls could race into never setting a TTL.
const recordLoginFailureScript = `
local key = KEYS[1]
local max_attempts = tonumber(ARGV[1])
local ttl_seconds = tonumber(ARGV[2])

local count = redis.call('INCR', key)
if count == 1 then
    redis.call('EXPIRE', key, ttl_seconds)
end

if count >= max_attempts then
    return 1
end
return 0
`

// loginRateLimited is loginRateLimitedAt with maxFailedLoginAttempts.
func loginRateLimited(key string) (bool, error) {
	return loginRateLimitedAt(key, maxFailedLoginAttempts)
}

// recordLoginFailure is recordLoginFailureAt with maxFailedLoginAttempts.
func recordLoginFailure(key string) (lockedOut bool, err error) {
	return recordLoginFailureAt(key, maxFailedLoginAttempts)
}

// loginRateLimitedAt reports whether key has already hit limit failures in the
// current window, without itself counting as an attempt.
func loginRateLimitedAt(key string, limit int) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Get().Key(loginAttemptKeyPrefix+key).Build())
	if result.Error() != nil {
		if valkey.IsValkeyNil(result.Error()) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check login attempt count: %w", result.Error())
	}

	count, err := result.AsInt64()
	if err != nil {
		return false, fmt.Errorf("failed to parse login attempt count: %w", err)
	}
	return count >= int64(limit), nil
}

// recordLoginFailureAt increments key's failure counter and reports whether
// that increment just crossed limit.
func recordLoginFailureAt(key string, limit int) (lockedOut bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Eval().
		Script(recordLoginFailureScript).
		Numkeys(1).
		Key(loginAttemptKeyPrefix+key).
		Arg(fmt.Sprintf("%d", limit)).
		Arg(fmt.Sprintf("%d", int64(loginLockoutWindow.Seconds()))).
		Build())
	if result.Error() != nil {
		return false, fmt.Errorf("failed to record login failure: %w", result.Error())
	}

	locked, err := result.AsInt64()
	if err != nil {
		return false, fmt.Errorf("failed to parse login failure result: %w", err)
	}
	return locked == 1, nil
}

const (
	// Generous enough for an office behind one NAT, tight enough that one
	// source can't burn CPU on bcrypt or fan out IdP token calls.
	maxSignUpsPerIP       = 20
	signUpWindow          = 15 * time.Minute
	maxSSOCallbacksPerIP  = 120
	ssoCallbackWindow     = time.Minute
	requestCountKeyPrefix = "request_count:"
)

// countRequest counts one request against key and reports whether it is
// over limit within window. Same atomic script as recordLoginFailure.
func countRequest(key string, limit int, window time.Duration) (limited bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Eval().
		Script(recordLoginFailureScript).
		Numkeys(1).
		Key(requestCountKeyPrefix+key).
		Arg(fmt.Sprintf("%d", limit+1)).
		Arg(fmt.Sprintf("%d", int64(window.Seconds()))).
		Build())
	if result.Error() != nil {
		return false, fmt.Errorf("failed to count request: %w", result.Error())
	}

	over, err := result.AsInt64()
	if err != nil {
		return false, fmt.Errorf("failed to parse request count: %w", err)
	}
	return over == 1, nil
}

func resetLoginFailures(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Del().Key(loginAttemptKeyPrefix+key).Build())
	if result.Error() != nil {
		return fmt.Errorf("failed to reset login failure count: %w", result.Error())
	}
	return nil
}
