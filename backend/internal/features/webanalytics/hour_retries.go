package webanalytics

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

const retriesKeyPrefix = "webanalytics:retries:"

// retryWaits are how long an hour that failed to build waits before the
// next try, by how often it has failed.
var retryWaits = []time.Duration{15 * time.Minute, time.Hour, 6 * time.Hour}

// hourRetries remembers the hours that failed to build and when to try each
// again. Without it every pass read the same failing hours, and gave up
// before older ones. With a store it is shared through Valkey: the worker
// writes it, the settings (on an API replica) count it.
type hourRetries struct {
	mu        sync.Mutex
	byProject map[uuid.UUID]map[time.Time]hourRetry
	store     func() valkey.Client
}

type hourRetry struct {
	attempts int
	next     time.Time
}

func newHourRetries(store func() valkey.Client) *hourRetries {
	return &hourRetries{byProject: map[uuid.UUID]map[time.Time]hourRetry{}, store: store}
}

// load is the project's failed hours. Without an answer from the store it is
// what this process knows, so at worst an hour is tried too early.
func (r *hourRetries) load(projectID uuid.UUID) map[time.Time]hourRetry {
	if r.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), splitStoreTimeout)
		defer cancel()
		client := r.store()
		stored, err := client.Do(ctx, client.B().Hgetall().Key(retriesKeyPrefix+projectID.String()).Build()).AsStrMap()
		if err == nil {
			result := make(map[time.Time]hourRetry, len(stored))
			for field, value := range stored {
				var retry hourRetry
				var next int64
				hour, err := strconv.ParseInt(field, 10, 64)
				if _, scanErr := fmt.Sscanf(value, "%d %d", &retry.attempts, &next); err != nil || scanErr != nil {
					continue
				}
				retry.next = time.Unix(next, 0).UTC()
				result[time.Unix(hour, 0).UTC()] = retry
			}
			return result
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.byProject[projectID])
}

// failed records another failure of hour (previous: what load said of it).
func (r *hourRetries) failed(projectID uuid.UUID, hour time.Time, previous hourRetry, now time.Time) hourRetry {
	retry := hourRetry{attempts: previous.attempts + 1,
		next: now.Add(retryWaits[min(previous.attempts, len(retryWaits)-1)])}
	r.mu.Lock()
	hours := r.byProject[projectID]
	if hours == nil {
		hours = map[time.Time]hourRetry{}
		r.byProject[projectID] = hours
	}
	for known := range hours {
		if now.Sub(known) > backfillWindow+time.Hour {
			delete(hours, known)
		}
	}
	hours[hour] = retry
	r.mu.Unlock()
	if r.store == nil {
		return retry
	}
	ctx, cancel := context.WithTimeout(context.Background(), splitStoreTimeout)
	defer cancel()
	client := r.store()
	key := retriesKeyPrefix + projectID.String()
	client.DoMulti(ctx,
		client.B().Hset().Key(key).FieldValue().FieldValue(strconv.FormatInt(hour.Unix(), 10),
			fmt.Sprintf("%d %d", retry.attempts, retry.next.Unix())).Build(),
		client.B().Expire().Key(key).Seconds(int64((backfillWindow+time.Hour)/time.Second)).Build())
	return retry
}

// clear forgets an hour that has been built.
func (r *hourRetries) clear(projectID uuid.UUID, hour time.Time) {
	r.mu.Lock()
	delete(r.byProject[projectID], hour)
	r.mu.Unlock()
	if r.store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), splitStoreTimeout)
	defer cancel()
	client := r.store()
	_ = client.Do(ctx, client.B().Hdel().Key(retriesKeyPrefix+projectID.String()).
		Field(strconv.FormatInt(hour.Unix(), 10)).Build()).Error()
}

// waiting counts the project's failed hours still inside the backfill window.
func (r *hourRetries) waiting(projectID uuid.UUID, now time.Time) int {
	count := 0
	for hour := range r.load(projectID) {
		if !hour.Before(now.Truncate(time.Hour).Add(-backfillWindow)) {
			count++
		}
	}
	return count
}
