package logs_queryjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// jobStore keeps job state in Valkey, so any api replica can answer a poll.
type jobStore struct {
	client valkey.Client
}

const (
	jobKeyPrefix     = "queryjob:"
	cancelKeySuffix  = ":cancel"
	activeKeyPrefix  = "queryjobs:active:"
	resultsKeyPrefix = "queryjobs:results:"
	dedupKeyPrefix   = "queryjobs:dedup:"
	seenKeySuffix    = ":seen"
	uploadKeySuffix  = ":upload"
	storeTimeout     = 2 * time.Second
)

var (
	errJobNotFound = errors.New("query not found or expired")
	// jobIDPattern: ids are base64url; anything else (a ":cancel" suffix,
	// a path) is not a job.
	jobIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	// admitScript: KEYS[1] the user's active jobs; ARGV now, stale-before
	// (ms), limit, job id, key TTL (s). 1 admitted, 0 at the limit.
	admitScript = valkey.NewLuaScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', '(' .. ARGV[2])
if not redis.call('ZSCORE', KEYS[1], ARGV[4]) and redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[3]) then
  return 0
end
redis.call('ZADD', KEYS[1], ARGV[1], ARGV[4])
redis.call('EXPIRE', KEYS[1], ARGV[5])
return 1`)
	// claimScript: KEYS[1] a dedup key; ARGV the new job id, TTL (ms). The
	// job already holding the key, or "" when it was free and is now ARGV[1]'s.
	claimScript = valkey.NewLuaScript(`
local existing = redis.call('GET', KEYS[1])
if existing then return existing end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return ''`)
	// swapScript: KEYS[1] a dedup key; ARGV the id it must hold, the new id
	// ("" deletes), TTL (ms). 1 when swapped.
	swapScript = valkey.NewLuaScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if ARGV[2] == '' then redis.call('DEL', KEYS[1]) else redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3]) end
return 1`)
)

func (s *jobStore) save(ctx context.Context, job *Job) error {
	encoded, err := json.Marshal(job)
	if err != nil {
		return err
	}
	ttl := time.Until(job.ExpiresAt)
	if ttl < time.Minute {
		ttl = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.client.Do(ctx, s.client.B().Set().Key(jobKeyPrefix+job.ID).Value(string(encoded)).
		Px(ttl).Build()).Error()
}

func (s *jobStore) load(ctx context.Context, id string) (*Job, error) {
	if !jobIDPattern.MatchString(id) {
		return nil, errJobNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	raw, err := s.client.Do(ctx, s.client.B().Get().Key(jobKeyPrefix+id).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return nil, errJobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read query state: %w", err)
	}
	var job Job
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		return nil, fmt.Errorf("failed to decode query state: %w", err)
	}
	return &job, nil
}

// requestCancel marks the job for its runner, which may be another replica.
func (s *jobStore) requestCancel(ctx context.Context, id string, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.client.Do(ctx, s.client.B().Set().Key(jobKeyPrefix+id+cancelKeySuffix).Value("1").
		Px(ttl).Build()).Error()
}

func (s *jobStore) cancelRequested(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	n, err := s.client.Do(ctx, s.client.B().Exists().Key(jobKeyPrefix+id+cancelKeySuffix).Build()).AsInt64()
	return err == nil && n > 0
}

// admit adds the job to its user's active (queued or running) jobs unless
// the user already has limit of them, in one atomic step so parallel starts
// on several replicas can't pass the limit together.
func (s *jobStore) admit(ctx context.Context, userID uuid.UUID, id string, limit int) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	now := time.Now().UTC()
	n, err := admitScript.Exec(ctx, s.client, []string{activeKeyPrefix + userID.String()}, []string{
		strconv.FormatInt(now.UnixMilli(), 10), strconv.FormatInt(now.Add(-staleAfter).UnixMilli(), 10),
		strconv.Itoa(limit), id, strconv.FormatInt(int64(time.Hour.Seconds()), 10),
	}).AsInt64()
	return n == 1, err
}

// touchActive refreshes the job's place among its user's active jobs (scored
// by its last heartbeat, so a replica that died stops counting after staleAfter).
func (s *jobStore) touchActive(ctx context.Context, userID uuid.UUID, id string) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	key := activeKeyPrefix + userID.String()
	now := time.Now().UTC()
	results := s.client.DoMulti(ctx,
		s.client.B().Zadd().Key(key).Xx().ScoreMember().ScoreMember(float64(now.UnixMilli()), id).Build(),
		s.client.B().Expire().Key(key).Seconds(int64(time.Hour.Seconds())).Build(),
	)
	for _, result := range results {
		if err := result.Error(); err != nil {
			return err
		}
	}
	return nil
}

func (s *jobStore) markStopped(ctx context.Context, userID uuid.UUID, id string) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	s.client.Do(ctx, s.client.B().Zrem().Key(activeKeyPrefix+userID.String()).Member(id).Build())
}

// addResult counts a kept result against its user's stored bytes until it expires.
func (s *jobStore) addResult(ctx context.Context, userID uuid.UUID, id string, size int64, expires time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	key := resultsKeyPrefix + userID.String()
	results := s.client.DoMulti(ctx,
		s.client.B().Zadd().Key(key).ScoreMember().ScoreMember(float64(expires.UnixMilli()),
			resultMember(id, size)).Build(),
		s.client.B().Pexpireat().Key(key).MillisecondsTimestamp(expires.Add(time.Minute).UnixMilli()).Gt().Build(),
	)
	for _, result := range results {
		if err := result.Error(); err != nil {
			return err
		}
	}
	return nil
}

func (s *jobStore) removeResult(ctx context.Context, userID uuid.UUID, id string, size int64) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	s.client.Do(ctx, s.client.B().Zrem().Key(resultsKeyPrefix+userID.String()).Member(resultMember(id, size)).Build())
}

// storedBytes is the size of the user's results that haven't expired.
func (s *jobStore) storedBytes(ctx context.Context, userID uuid.UUID) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	key := resultsKeyPrefix + userID.String()
	now := strconv.FormatInt(time.Now().UTC().UnixMilli(), 10)
	if err := s.client.Do(ctx, s.client.B().Zremrangebyscore().Key(key).Min("-inf").Max(now).Build()).
		Error(); err != nil {
		return 0, err
	}
	members, err := s.client.Do(ctx, s.client.B().Zrange().Key(key).Min("0").Max("-1").Build()).AsStrSlice()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, member := range members {
		size, _, _ := strings.Cut(member, ":")
		if n, err := strconv.ParseInt(size, 10, 64); err == nil {
			total += n
		}
	}
	return total, nil
}

// claimDedup makes id the job of a dedup key unless another job holds it,
// which it returns.
func (s *jobStore) claimDedup(ctx context.Context, key, id string, ttl time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return claimScript.Exec(ctx, s.client, []string{dedupKeyPrefix + key},
		[]string{id, strconv.FormatInt(max(ttl, time.Minute).Milliseconds(), 10)}).ToString()
}

// swapDedup replaces the dedup key's job held by its new one (none: deletes
// the key), unless another start changed it first.
func (s *jobStore) swapDedup(ctx context.Context, key, held, next string, ttl time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	n, err := swapScript.Exec(ctx, s.client, []string{dedupKeyPrefix + key},
		[]string{held, next, strconv.FormatInt(max(ttl, time.Minute).Milliseconds(), 10)}).AsInt64()
	return n == 1, err
}

// markSeen records that an answer about the job reached a caller.
func (s *jobStore) markSeen(ctx context.Context, id string, ttl time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	s.client.Do(ctx, s.client.B().Set().Key(jobKeyPrefix+id+seenKeySuffix).Value("1").
		Px(max(ttl, time.Minute)).Build())
}

// wasSeen: an error counts as seen, so a Valkey hiccup never stops a job.
func (s *jobStore) wasSeen(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	n, err := s.client.Do(ctx, s.client.B().Exists().Key(jobKeyPrefix+id+seenKeySuffix).Build()).AsInt64()
	return err != nil || n > 0
}

// setUploadState records how the upload of the job's result ended.
func (s *jobStore) setUploadState(ctx context.Context, id, state string, ttl time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return s.client.Do(ctx, s.client.B().Set().Key(jobKeyPrefix+id+uploadKeySuffix).Value(state).
		Px(max(ttl, time.Minute)).Build()).Error()
}

// uploadState is uploadDone or uploadFailed once the upload ended, else "".
func (s *jobStore) uploadState(ctx context.Context, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	state, err := s.client.Do(ctx, s.client.B().Get().Key(jobKeyPrefix+id+uploadKeySuffix).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read the result's upload state: %w", err)
	}
	return state, nil
}

// resultMember carries the result's size, so summing needs no other reads.
func resultMember(id string, size int64) string {
	return strconv.FormatInt(size, 10) + ":" + id
}
