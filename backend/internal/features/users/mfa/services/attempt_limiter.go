package mfa_services

import (
	"context"
	"errors"
	"fmt"
	"time"

	"obzly/internal/cache"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// ErrTooManyAttempts replaces the verification error once an account reaches
// maxFailedAttempts within its lockout window.
var ErrTooManyAttempts = errors.New(
	"too many failed codes - wait and try again later, or ask an administrator to clear the lockout",
)

const (
	// maxFailedAttempts is tight on purpose: the goal is to make guessing infeasible.
	maxFailedAttempts = 5
	attemptKeyPrefix  = "mfa_attempts:user:"
	// lockoutLevelKeyPrefix counts lockouts within lockoutMemory, which lengthen
	// each next one.
	lockoutLevelKeyPrefix = "mfa_lockouts:user:"
	lockoutMemory         = 24 * time.Hour
)

// lockoutWindows by lockout level: the first matches challengeTokenTTL, then
// they grow, so guessing stays at a few dozen codes a day instead of 720.
var lockoutWindows = []time.Duration{challengeTokenTTL, 30 * time.Minute, 2 * time.Hour, 24 * time.Hour}

// recordFailureScript counts a failure; the one that reaches max_attempts
// raises the lockout level and stretches the attempt key to that level's
// window (ARGV[3..]). Returns the new level, or 0 when not locked.
const recordFailureScript = `
local attempts = KEYS[1]
local levels = KEYS[2]
local max_attempts = tonumber(ARGV[1])
local memory_seconds = tonumber(ARGV[2])

local count = redis.call('INCR', attempts)
if count == 1 then
    redis.call('EXPIRE', attempts, tonumber(ARGV[3]))
end
if count ~= max_attempts then
    return 0
end

local level = redis.call('INCR', levels)
redis.call('EXPIRE', levels, memory_seconds)
local index = math.min(level, #ARGV - 2)
redis.call('EXPIRE', attempts, tonumber(ARGV[index + 2]))
return level
`

// isLockedOut doesn't count as an attempt; it runs before any verification so a
// locked account can't be probed further.
func isLockedOut(userID uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Get().Key(attemptKey(userID)).Build())
	if result.Error() != nil {
		if valkey.IsValkeyNil(result.Error()) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check MFA attempt count: %w", result.Error())
	}

	count, err := result.AsInt64()
	if err != nil {
		return false, fmt.Errorf("failed to parse MFA attempt count: %w", err)
	}
	return count >= maxFailedAttempts, nil
}

// recordFailedAttempt increments userID's failure counter. The failure that
// starts a lockout returns its level (1 for the first within lockoutMemory)
// and how long it lasts; otherwise level is 0.
func recordFailedAttempt(userID uuid.UUID) (level int64, window time.Duration, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	args := []string{
		fmt.Sprintf("%d", maxFailedAttempts),
		fmt.Sprintf("%d", int64(lockoutMemory.Seconds())),
	}
	for _, window := range lockoutWindows {
		args = append(args, fmt.Sprintf("%d", int64(window.Seconds())))
	}

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Eval().
		Script(recordFailureScript).
		Numkeys(2).
		Key(attemptKey(userID), lockoutLevelKey(userID)).
		Arg(args...).
		Build())
	if result.Error() != nil {
		return 0, 0, fmt.Errorf("failed to record MFA attempt: %w", result.Error())
	}

	level, err = result.AsInt64()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to parse MFA attempt result: %w", err)
	}
	if level == 0 {
		return 0, 0, nil
	}
	return level, lockoutWindowFor(level), nil
}

// resetAttempts runs after a successful verification and when an admin clears
// the lockout: the counter and the escalation both go.
func resetAttempts(userID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := cache.GetCache()
	result := client.Do(ctx, client.B().Del().Key(attemptKey(userID), lockoutLevelKey(userID)).Build())
	if result.Error() != nil {
		return fmt.Errorf("failed to reset MFA attempt count: %w", result.Error())
	}
	return nil
}

func lockoutWindowFor(level int64) time.Duration {
	index := min(int(level), len(lockoutWindows)) - 1
	return lockoutWindows[max(index, 0)]
}

func attemptKey(userID uuid.UUID) string {
	return attemptKeyPrefix + userID.String()
}

func lockoutLevelKey(userID uuid.UUID) string {
	return lockoutLevelKeyPrefix + userID.String()
}
